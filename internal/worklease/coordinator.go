package worklease

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
)

type Coordinator struct {
	Config project.Config
	Now    func() time.Time

	profile struct {
		sync.Mutex
		known, builtin bool
		name           string
	}
	support struct {
		sync.Mutex
		ok bool
	}
}

func New(cfg project.Config) *Coordinator                    { return &Coordinator{Config: cfg, Now: time.Now} }
func (c *Coordinator) Resource(i model.Item) (string, error) { return resource(c.Config, i) }

type envelope struct {
	SchemaVersion int  `json:"schemaVersion"`
	OK            bool `json:"ok"`
	Error         struct {
		Reason, Message string
		Details         struct {
			Holder      *wireClaim `json:"holder"`
			CommitState string     `json:"commitState"`
		}
	} `json:"error"`
	Claim  *wireClaim  `json:"claim"`
	Claims []wireClaim `json:"claims"`
	Epochs []struct {
		ClaimID    string     `json:"claimId"`
		SessionID  string     `json:"sessionId"`
		AgentID    string     `json:"agentId"`
		Status     string     `json:"status"`
		EndReason  string     `json:"endReason"`
		AcquiredAt time.Time  `json:"acquiredAt"`
		EndedAt    *time.Time `json:"endedAt"`
	} `json:"epochs"`
	wireClaim
	Receipt struct {
		Result struct {
			ExpiresAt time.Time `json:"expiresAt"`
		}
	} `json:"receipt"`
	HandlePath                                     string `json:"handlePath"`
	SelectorType                                   string `json:"selectorType"`
	SelectorProvenance                             string `json:"selectorProvenance"`
	SelectorSession                                string `json:"selectorSession"`
	SelectedAuthorityID                            string `json:"selectedAuthorityId"`
	AuthorityID                                    string `json:"authorityId"`
	AuthorityMatchesSelection                      bool
	RecordedState, PendingKind, PendingOperationID string
	PendingRequestPresent, RecoveryRequestPresent  bool
	Run                                            wireRun   `json:"run"`
	Runs                                           []wireRun `json:"runs"`
	Profile                                        *struct {
		Name    string `json:"name"`
		Builtin bool   `json:"builtin"`
	} `json:"profile"`
}
type wireRun struct {
	ID, State, Health string
	EndedAt           *time.Time
	Claim             *struct {
		wireClaim
		State string
	}
}
type wireClaim struct {
	ClaimID     string    `json:"claimId"`
	Resources   []string  `json:"resources"`
	SessionID   string    `json:"sessionId"`
	AgentID     string    `json:"agentId"`
	WorkKey     string    `json:"workKey"`
	ExpiresAt   time.Time `json:"expiresAt"`
	Active      bool      `json:"active"`
	AuthorityID string    `json:"authorityId"`
}

func visibleResources(resources []string) bool {
	if len(resources) == 0 {
		return false
	}
	for _, r := range resources {
		if r == "" || strings.Contains(r, "[REDACTED]") {
			return false
		}
	}
	return true
}
func (w wireClaim) info() *model.ClaimInfo {
	return &model.ClaimInfo{ID: w.ClaimID, Resources: w.Resources, Session: w.SessionID, Agent: w.AgentID, Item: w.WorkKey, ExpiresAt: w.ExpiresAt}
}

// boundedOutput refuses unbounded/untrusted provider frames.
type boundedOutput struct{ bytes.Buffer }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 4<<20 {
		return 0, fmt.Errorf("worklease output exceeds 4 MiB")
	}
	return b.Buffer.Write(p)
}
func (c *Coordinator) runCLI(ctx context.Context, timeout time.Duration, caller model.CallerContext, args ...string) ([]byte, error) {
	if message := c.Unsupported(); message != "" {
		return nil, errors.New(message)
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	argv := append([]string{"--json"}, args...)
	// runs/list/profile/history/watch have no selector flag; all contextual commands select explicitly.
	if len(args) > 0 && !slices.Contains([]string{"runs", "list", "profile", "history", "watch"}, args[0]) {
		argv = append(argv, "--session", caller.Session)
	}
	cmd := exec.CommandContext(ctx, "worklease", argv...)
	cmd.Dir = c.Config.Discovery.ControlRoot
	for _, e := range os.Environ() {
		key, _, _ := strings.Cut(e, "=")
		if slices.Contains([]string{"WORKLEASE_SESSION_ID", "WORKLEASE_HANDLE", "WORKLEASE_RUN_ID"}, key) {
			continue
		}
		cmd.Env = append(cmd.Env, e)
	}
	var out boundedOutput
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("worklease execution canceled: %w", ctx.Err())
	}
	return out.Bytes(), runErr
}
func (c *Coordinator) call(ctx context.Context, caller model.CallerContext, args ...string) (envelope, error) {
	data, runErr := c.runCLI(ctx, 15*time.Second, caller, args...)
	if data == nil && runErr != nil {
		return envelope{}, runErr
	}
	v, decodeErr := decodeEnvelope(data)
	if decodeErr != nil {
		if runErr != nil {
			return v, fmt.Errorf("worklease execution failed: %w", runErr)
		}
		return v, decodeErr
	}
	if runErr != nil && v.OK {
		return v, fmt.Errorf("worklease returned contradictory outcome")
	}
	return v, nil
}
func decodeEnvelope(data []byte) (envelope, error) {
	var v envelope
	if len(data) > 4<<20 {
		return v, fmt.Errorf("worklease output exceeds 4 MiB")
	}
	if err := json.Unmarshal(data, &v); err != nil || v.SchemaVersion != 2 {
		return v, fmt.Errorf("worklease unavailable or invalid schema-v2 response")
	}
	return v, nil
}
func failure(v envelope, err error) model.ClaimResult {
	r := model.ClaimResult{Outcome: "unavailable", Reason: "unavailable", Message: "Worklease unavailable"}
	if err != nil {
		return r
	}
	r.Message = v.Error.Message
	switch v.Error.Reason {
	case "already-claimed":
		r.Outcome = "contended"
		r.Reason = "contention"
		if v.Error.Details.Holder != nil {
			r.Claim = v.Error.Details.Holder.info()
			r.Message += " (holder " + r.Claim.Agent + ")"
		}
	case "handle-in-use":
		r.Reason = "claim-held"
	default:
		if v.Error.Details.CommitState == "unknown" || v.Error.Details.CommitState == "committed" {
			r.Outcome = "uncertain"
		}
	}
	return r
}

func mutationFailure(v envelope, err error) model.ClaimResult {
	if err != nil {
		return model.ClaimResult{Outcome: model.ClaimUncertain, Reason: "unavailable", Message: "Worklease mutation outcome unknown; retain this session and inspect its recovery state before retrying"}
	}
	return failure(v, nil)
}

type recoveryRef struct {
	owner                           *Coordinator
	session, path, claim, operation string
	resources                       []string
}

func (*recoveryRef) CoordinationRecovery() {}
func (c *Coordinator) InspectSession(ctx context.Context, caller model.CallerContext) model.SessionState {
	v, err := c.call(ctx, caller, "handle", "inspect")
	unresolved := func(message string) model.SessionState {
		return model.SessionState{State: "unresolved", Message: message}
	}
	if err != nil {
		return unresolved(err.Error())
	}
	if !v.OK {
		if v.Error.Reason == "handle-malformed" && v.Error.Message == "handle is missing" {
			return model.SessionState{State: "absent"}
		}
		return unresolved(v.Error.Message)
	}
	if v.SelectorType != "contextual" || v.SelectorProvenance != "resolved" || v.SelectorSession != caller.Session || !v.AuthorityMatchesSelection || v.AuthorityID == "" || v.AuthorityID != v.SelectedAuthorityID || v.RecoveryRequestPresent {
		return unresolved("unresolved or foreign handle; inspect with worklease handle inspect before recovery")
	}
	if (v.PendingRequestPresent || v.RecordedState == "pending") && !visibleResources(v.Resources) {
		return unresolved("Worklease redacted pending resource identity; exact recovery requires Worklease")
	}
	if v.PendingRequestPresent || v.RecordedState == "pending" {
		if v.PendingKind != "acquire" || v.PendingOperationID == "" || v.HandlePath == "" || v.ClaimID == "" || len(v.Resources) == 0 {
			return unresolved("pending lifecycle requires exact manual recovery")
		}
		return model.SessionState{State: "pending", Claim: v.wireClaim.info(), Recovery: &recoveryRef{c, caller.Session, v.HandlePath, v.ClaimID, v.PendingOperationID, slices.Clone(v.Resources)}}
	}
	if !visibleResources(v.Resources) {
		return unresolved("Worklease redacted resource identity; cannot prove membership; retain the handle and recover with Worklease")
	}
	if v.RecordedState != "ready" || v.ClaimID == "" {
		return unresolved("unrecognized handle state")
	}
	status, statusErr := c.call(ctx, caller, "status")
	if statusErr != nil || !status.OK || status.Claim == nil || status.Claim.ClaimID != v.ClaimID || status.Claim.AuthorityID != v.AuthorityID || status.Claim.SessionID != caller.Session || !slices.Equal(status.Claim.Resources, v.Resources) {
		return unresolved("cannot verify recorded claim at authority")
	}
	if !status.Claim.Active {
		if status.Claim.ExpiresAt.After(c.Now()) {
			return unresolved("inactive retained handle; explicit Worklease recovery required")
		}
		// The authority ended this claim by expiry, so its ready handle holds
		// nothing. Archiving is offline and refuses pending or recovery state.
		if message := c.supervised(ctx, caller, status.Claim); message != "" {
			return unresolved(message)
		}
		archived, archiveErr := c.call(ctx, caller, "handle", "archive")
		if archiveErr != nil || !archived.OK || archived.ClaimID != v.ClaimID {
			return unresolved("inactive retained handle; explicit Worklease recovery required")
		}
		return model.SessionState{State: "absent"}
	}
	verified, verifyErr := c.call(ctx, caller, "verify")
	if verifyErr != nil || !verified.OK || verified.Claim == nil || verified.Claim.ClaimID != v.ClaimID || verified.Claim.AuthorityID != v.AuthorityID || verified.Claim.SessionID != caller.Session || !slices.Equal(verified.Claim.Resources, status.Claim.Resources) {
		return unresolved("claim ownership verification failed")
	}
	if message := c.supervised(ctx, caller, status.Claim); message != "" {
		return unresolved(message)
	}
	return model.SessionState{State: "held", Claim: status.Claim.info()}
}

// supervised explains why a supervisor may own claim, or returns "". A session
// by itself cannot downgrade a supervisor-owned claim to a caller-managed one.
// Correlate public run identity, never naming prefixes.
func (c *Coordinator) supervised(ctx context.Context, caller model.CallerContext, claim *wireClaim) string {
	runs, runsErr := c.call(ctx, caller, "runs", "--all")
	if runsErr != nil || !runs.OK {
		return "cannot determine whether a supervisor owns this claim"
	}
	for _, run := range runs.Runs {
		if run.Claim != nil && (run.Claim.State == "held" || run.Claim.State == "kept") && run.Claim.ClaimID == claim.ClaimID && run.Claim.AuthorityID == claim.AuthorityID && run.Claim.SessionID == claim.SessionID && slices.Equal(run.Claim.Resources, claim.Resources) {
			return "supervisor owns this claim; provide the explicit run context before changing it"
		}
	}
	return ""
}
func (c *Coordinator) ResumeAcquire(ctx context.Context, caller model.CallerContext, opaque model.RecoveryRef) model.ClaimResult {
	ref, ok := opaque.(*recoveryRef)
	if !ok || ref.owner != c || ref.session != caller.Session || caller.Run != "" {
		return model.ClaimResult{Outcome: "unavailable", Reason: "unavailable", Message: "invalid recovery reference"}
	}
	state := c.InspectSession(ctx, caller)
	current, ok := state.Recovery.(*recoveryRef)
	if !ok || state.State != "pending" || current.path != ref.path || current.claim != ref.claim || current.operation != ref.operation || !slices.Equal(current.resources, ref.resources) {
		return model.ClaimResult{Outcome: "uncertain", Reason: "unavailable", Message: "pending request changed; no fresh acquire attempted"}
	}
	// v1.9.3 remote acquire with ONLY --handle replays retained bytes/options.
	// Local Worklease rejects this form: do not reconstruct its private inputs.
	v, err := c.call(ctx, caller, "acquire", "--handle", ref.path)
	if err != nil || !v.OK {
		return mutationFailure(v, err)
	}
	if v.ClaimID != ref.claim || !slices.Equal(v.Resources, ref.resources) {
		return model.ClaimResult{Outcome: "uncertain", Reason: "unavailable", Message: "replay identity mismatch"}
	}
	return model.ClaimResult{Outcome: "acquired", Claim: v.wireClaim.info(), ExpiresAt: v.ExpiresAt}
}
func (c *Coordinator) Acquire(ctx context.Context, caller model.CallerContext, item model.Item) model.ClaimResult {
	key, err := c.Resource(item)
	if err != nil {
		return failure(envelope{}, err)
	}
	if refused := c.refuseHostLocal(ctx, item); refused != nil {
		return *refused
	}
	args := []string{"acquire", "--resource", key, "--wait", "0s", "--work-key", workKey(c.Config.Project.ID, item.Ref.ID, key)}
	// The agent kind names the holder for Worklease readers; without a usable
	// one Worklease records its default, the login user.
	if agent := caller.Agent; agent != "" && len(agent) <= 128 && printable(agent) == agent {
		args = append(args, "--agent="+agent)
	}
	v, err := c.call(ctx, caller, args...)
	if err != nil || !v.OK {
		return mutationFailure(v, err)
	}
	if !visibleResources(v.Resources) {
		return model.ClaimResult{Outcome: "uncertain", Reason: "unavailable", Message: "claim may be acquired but Worklease redacted its resource identity; claim retained; inspect the same session with Worklease before recovery"}
	}
	if v.ClaimID == "" || !slices.Equal(v.Resources, []string{key}) {
		return model.ClaimResult{Outcome: "uncertain", Reason: "unavailable", Message: "invalid acquire grant"}
	}
	return model.ClaimResult{Outcome: "acquired", Resource: key, Claim: v.wireClaim.info(), ExpiresAt: v.ExpiresAt}
}

// workKey labels a claim for people with the project ID and the item's
// display ID. bl never matches claims on it. It keeps Worklease's public-text
// limits and drops what a remote authority would redact, cutting the project
// ID first; the resource key stands in if nothing printable remains.
func workKey(projectID, itemID, resource string) string {
	truncate := func(s string, n int) string {
		for len(s) > max(n, 0) {
			_, size := utf8.DecodeLastRuneInString(s)
			s = s[:len(s)-size]
		}
		return s
	}
	label := truncate(printable(itemID), 1024)
	if label == "" {
		return resource
	}
	if prefix := strings.TrimSpace(truncate(printable(projectID), 1023-len(label))); prefix != "" {
		label = prefix + " " + label
	}
	return label
}

// printable drops what Worklease's public-text checks or a remote authority
// would refuse or redact.
func printable(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029' {
			return -1
		}
		return r
	}, strings.ToValidUTF8(s, "")))
}

// refuseHostLocal stops a host-local project key from reaching a remote
// authority, where other hosts derive different keys and never contend.
func (c *Coordinator) refuseHostLocal(ctx context.Context, item model.Item) *model.ClaimResult {
	if !projectScoped(c.Config, item) {
		return nil
	}
	if message := c.HostLocalConflict(ctx); message != "" {
		return &model.ClaimResult{Outcome: model.ClaimUnavailable, Reason: "unavailable", Message: message}
	}
	return nil
}

// HostLocalConflict explains why acquiring must fail, or returns "" when it
// may proceed. Only host-local project IDs ask Worklease for the selected
// profile, once per process; an unreadable answer counts as remote.
func (c *Coordinator) HostLocalConflict(ctx context.Context) string {
	if !c.Config.HostLocal {
		return ""
	}
	c.profile.Lock()
	defer c.profile.Unlock()
	if !c.profile.known {
		v, err := c.call(ctx, model.CallerContext{}, "profile", "show")
		if err != nil || !v.OK || v.Profile == nil {
			return "cannot determine whether the selected Worklease authority is remote, and project ID " + c.Config.Project.ID + " is host-local; set project.id or an origin remote"
		}
		c.profile.known, c.profile.name, c.profile.builtin = true, v.Profile.Name, v.Profile.Builtin
	}
	if c.profile.builtin {
		return ""
	}
	return "project ID " + c.Config.Project.ID + " is host-local, so claims through remote Worklease profile " + c.profile.name + " would not contend with other hosts; set project.id or an origin remote"
}

func (c *Coordinator) Release(ctx context.Context, caller model.CallerContext, item model.Item, expectedClaimID string) model.ClaimResult {
	if expectedClaimID == "" {
		return model.ClaimResult{Outcome: "unavailable", Reason: "unavailable", Message: "verified claim identity required; no release attempted"}
	}
	v, err := c.call(ctx, caller, "release", "--reason", "done", "--if-claim-id", expectedClaimID)
	if err != nil || !v.OK {
		return mutationFailure(v, err)
	}
	return model.ClaimResult{Outcome: "released"}
}

func (c *Coordinator) Transfer(ctx context.Context, caller model.CallerContext, item model.Item, expectedClaimID, toSession, toAgent string) model.ClaimResult {
	if expectedClaimID == "" {
		return model.ClaimResult{Outcome: model.ClaimUnavailable, Reason: "unavailable", Message: "verified claim identity required; no transfer attempted"}
	}
	key, err := c.Resource(item)
	if err != nil {
		return failure(envelope{}, err)
	}
	if refused := c.refuseHostLocal(ctx, item); refused != nil {
		return *refused
	}
	inspected, err := c.call(ctx, caller, "handle", "inspect")
	if err != nil || !inspected.OK ||
		inspected.SelectorType != "contextual" ||
		inspected.SelectorProvenance != "resolved" ||
		inspected.SelectorSession != caller.Session ||
		!inspected.AuthorityMatchesSelection ||
		inspected.AuthorityID == "" ||
		inspected.AuthorityID != inspected.SelectedAuthorityID ||
		inspected.RecordedState != "ready" ||
		inspected.PendingRequestPresent ||
		inspected.RecoveryRequestPresent ||
		inspected.HandlePath == "" ||
		inspected.ClaimID != expectedClaimID ||
		!slices.Equal(inspected.Resources, []string{key}) {
		return model.ClaimResult{Outcome: model.ClaimUncertain, Reason: "unavailable", Resource: key, Message: "predecessor handle changed or is unverifiable; no transfer attempted"}
	}
	successorPath, ok := resolveSuccessorHandlePath(ctx, c.Config.Discovery.ControlRoot, inspected.HandlePath, caller.Session, toSession, inspected.AuthorityID)
	if !ok {
		return model.ClaimResult{Outcome: model.ClaimUnavailable, Reason: "unavailable", Resource: key, Message: "cannot verify Worklease contextual handle path; transfer requires a compatible Worklease version"}
	}
	agent := strings.TrimSpace(toAgent)
	if agent == "" {
		agent = strings.TrimSpace(inspected.AgentID)
	}
	if agent == "" {
		agent = strings.TrimSpace(caller.Agent)
	}
	if agent == "" || len(agent) > 128 || printable(agent) != agent {
		return model.ClaimResult{Outcome: model.ClaimUnavailable, Reason: "rejected", Resource: key, Message: "invalid or missing destination agent"}
	}
	label := workKey(c.Config.Project.ID, item.Ref.ID, key)
	res, err := c.call(ctx, caller, "transfer", "--successor-handle", successorPath, "--to-session", toSession, "--to-agent="+agent, "--to-work-key", label)
	if err != nil || !res.OK {
		return mutationFailure(res, err)
	}
	if res.ClaimID == "" || res.SessionID != toSession || res.ExpiresAt.IsZero() {
		return model.ClaimResult{Outcome: model.ClaimUncertain, Reason: "unavailable", Resource: key, Message: "invalid transfer grant"}
	}
	claim := res.wireClaim.info()
	claim.Resources = []string{key}
	claim.Item = label
	return model.ClaimResult{Outcome: model.ClaimTransferred, Resource: key, Claim: claim, ExpiresAt: res.ExpiresAt}
}

// contextualHandlePath mirrors Worklease's authority-scoped contextual handle
// naming under handlesDir so a transferred claim is found from any worktree or
// MCP running at the control root.
func contextualHandlePath(handlesDir, root, session, authorityID string) string {
	encoded, _ := json.Marshal([]string{root, session, authorityID})
	sum := sha256.Sum256(encoded)
	return filepath.Join(handlesDir, "ctx-"+hex.EncodeToString(sum[:])+".json")
}

// resolveSuccessorHandlePath derives the destination contextual handle path
// only after proving the predecessor handle path matches the same root and
// authority formula. Any mismatch fails closed.
func resolveSuccessorHandlePath(ctx context.Context, controlRoot, predecessorPath, srcSession, dstSession, authorityID string) (string, bool) {
	cleanPred := filepath.Clean(predecessorPath)
	handlesDir := filepath.Dir(cleanPred)
	candidates := []string{}
	add := func(p string) {
		if p != "" && !slices.Contains(candidates, p) {
			candidates = append(candidates, p)
		}
	}
	if abs, err := filepath.Abs(controlRoot); err == nil {
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			if absResolved, err := filepath.Abs(resolved); err == nil {
				add(absResolved)
			}
		}
		add(abs)
	}
	for _, root := range candidates {
		if contextualHandlePath(handlesDir, root, srcSession, authorityID) == cleanPred {
			return contextualHandlePath(handlesDir, root, dstSession, authorityID), true
		}
	}
	// Fallback when controlRoot is a subdirectory inside a Git worktree.
	if top := gitTopLevel(ctx, controlRoot); top != "" {
		if contextualHandlePath(handlesDir, top, srcSession, authorityID) == cleanPred {
			return contextualHandlePath(handlesDir, top, dstSession, authorityID), true
		}
	}
	return "", false
}

func gitTopLevel(ctx context.Context, dir string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel")
	cmd.Dir = dir
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	top := strings.TrimSpace(string(out))
	if top == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(top); err == nil {
		if abs, err := filepath.Abs(resolved); err == nil {
			return abs
		}
	}
	abs, _ := filepath.Abs(top)
	return abs
}
func (c *Coordinator) Heartbeat(ctx context.Context, caller model.CallerContext) model.ClaimResult {
	v, err := c.call(ctx, caller, "heartbeat")
	if err != nil || !v.OK {
		return mutationFailure(v, err)
	}
	if v.Receipt.Result.ExpiresAt.IsZero() {
		return model.ClaimResult{Outcome: "uncertain", Reason: "unavailable", Message: "heartbeat expiry missing"}
	}
	return model.ClaimResult{Outcome: "renewed", ExpiresAt: v.Receipt.Result.ExpiresAt}
}
func (c *Coordinator) List(ctx context.Context) ([]model.ClaimInfo, error) {
	v, err := c.call(ctx, model.CallerContext{}, "list")
	if err != nil {
		return nil, err
	}
	if !v.OK {
		return nil, fmt.Errorf("worklease list unavailable")
	}
	claims := make([]model.ClaimInfo, 0, len(v.Claims))
	for _, w := range v.Claims {
		if !visibleResources(w.Resources) {
			return nil, fmt.Errorf("worklease redacted resource identities; claim overlay is unknown")
		}
		claims = append(claims, *w.info())
	}
	return claims, nil
}

// Unsupported is non-empty when the installed Worklease cannot claim here.
// Only Windows probes, since support began at MinimumVersion there; elsewhere
// an old or missing Worklease fails per call. Only success is cached, so a
// slow first spawn or a later install doesn't need a restart.
func (c *Coordinator) Unsupported() string {
	if runtime.GOOS != "windows" {
		return ""
	}
	c.support.Lock()
	defer c.support.Unlock()
	if !c.support.ok {
		_, err := Probe(context.Background(), c.Config.Discovery.ControlRoot)
		c.support.ok = err == nil
	}
	if !c.support.ok {
		return "claims on Windows need Worklease " + MinimumVersion + " or later"
	}
	return ""
}

// History reads the resource's retained epochs. An open epoch takes its lease
// expiry from the active claim list when that list is readable.
func (c *Coordinator) History(ctx context.Context, resource string) ([]model.ClaimEpoch, error) {
	v, err := c.call(ctx, model.CallerContext{}, "history", "--resource", resource, "--limit", "1000")
	if err != nil {
		return nil, err
	}
	if !v.OK {
		return nil, fmt.Errorf("worklease history unavailable: %s", v.Error.Message)
	}
	epochs := make([]model.ClaimEpoch, 0, len(v.Epochs))
	open := false
	for _, w := range v.Epochs {
		e := model.ClaimEpoch{ID: w.ClaimID, Session: w.SessionID, Agent: w.AgentID, AcquiredAt: w.AcquiredAt, EndReason: w.EndReason}
		if w.EndedAt != nil {
			e.EndedAt = *w.EndedAt
		} else {
			open = true
		}
		epochs = append(epochs, e)
	}
	if open {
		if list, err := c.call(ctx, model.CallerContext{}, "list"); err == nil && list.OK {
			for n := range epochs {
				for _, w := range list.Claims {
					if epochs[n].EndedAt.IsZero() && w.ClaimID == epochs[n].ID {
						epochs[n].ExpiresAt = w.ExpiresAt
					}
				}
			}
		}
	}
	slices.SortStableFunc(epochs, func(a, b model.ClaimEpoch) int { return a.AcquiredAt.Compare(b.AcquiredAt) })
	return epochs, nil
}
func (c *Coordinator) VerifyRun(ctx context.Context, caller model.CallerContext, resource string) model.ClaimResult {
	mismatch := model.ClaimResult{Outcome: "unavailable", Reason: "run-mismatch", Message: "run does not verify a live held claim for this session and resource"}
	if caller.Session == "" || caller.Run == "" {
		return mismatch
	}
	v, err := c.call(ctx, caller, "runs", "show", caller.Run, "--lines", "0")
	if err != nil || !v.OK || v.Run.ID != caller.Run || v.Run.State != "running" || !slices.Contains([]string{"running", "idle"}, v.Run.Health) || v.Run.EndedAt != nil || v.Run.Claim == nil {
		return mismatch
	}
	claim := v.Run.Claim
	if !visibleResources(claim.Resources) {
		return mismatch
	}
	if claim.State != "held" || claim.SessionID != caller.Session || claim.ClaimID == "" || claim.AuthorityID == "" || !claim.ExpiresAt.After(c.Now()) || len(claim.Resources) != 1 || resource != "" && !slices.Contains(claim.Resources, resource) {
		return mismatch
	}
	// Verify against the selected authority, not just the convenience run record.
	status, statusErr := c.call(ctx, caller, "status", "--claim-id", claim.ClaimID)
	if statusErr != nil || !status.OK || status.Claim == nil || !status.Claim.Active || status.Claim.AuthorityID != claim.AuthorityID || status.Claim.SessionID != caller.Session || !slices.Equal(status.Claim.Resources, claim.Resources) {
		return mismatch
	}
	return model.ClaimResult{Outcome: "run-managed", Claim: status.Claim.info(), ExpiresAt: status.Claim.ExpiresAt}
}

type watchEnvelope struct {
	SchemaVersion int  `json:"schemaVersion"`
	OK            bool `json:"ok"`
	Error         struct {
		Reason, Message string
	} `json:"error"`
	Changed   bool `json:"changed"`
	Free      bool `json:"free"`
	TimedOut  bool `json:"timedOut"`
	Resources []struct {
		Resource string `json:"resource"`
		State    string `json:"state"`
	} `json:"resources"`
}

// WatchClaims blocks until any watched resource changes (or becomes free when
// watching a single resource), timeout elapses, or ctx is canceled.
func (c *Coordinator) WatchClaims(ctx context.Context, resources []string, timeout time.Duration) error {
	if len(resources) == 0 {
		return nil
	}
	if timeout <= 0 || timeout > time.Hour {
		timeout = time.Hour
	}
	args := make([]string, 0, 5+2*len(resources))
	args = append(args, "watch")
	for _, r := range resources {
		args = append(args, "--resource", r)
	}
	until := "change"
	if len(resources) == 1 {
		until = "free"
	}
	args = append(args, "--until", until, "--timeout", timeout.String())
	data, runErr := c.runCLI(ctx, timeout+5*time.Second, model.CallerContext{}, args...)
	if data == nil && runErr != nil {
		return runErr
	}
	if len(data) > 4<<20 {
		return fmt.Errorf("worklease output exceeds 4 MiB")
	}
	var v watchEnvelope
	if err := json.Unmarshal(data, &v); err != nil || v.SchemaVersion != 2 {
		if runErr != nil {
			return fmt.Errorf("worklease execution failed: %w", runErr)
		}
		return fmt.Errorf("worklease unavailable or invalid schema-v2 watch response")
	}
	if runErr != nil && v.OK {
		return fmt.Errorf("worklease returned contradictory outcome")
	}
	if !v.OK {
		return fmt.Errorf("worklease watch unavailable: %s", v.Error.Message)
	}
	return nil
}
