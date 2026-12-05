package cli

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/worklease"
	urfave "github.com/urfave/cli/v3"
)

type doctorCheck struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message"`
	Fix     string `json:"fix"`
}
type doctorData struct {
	Checks []doctorCheck `json:"checks"`
	// Forges are the forges check's per-forge facts.
	Forges []forgeReport `json:"forges,omitempty"`
}

func diagnosticCommands(directory *string, out io.Writer) []*urfave.Command {
	return []*urfave.Command{
		{Name: "trust", Usage: "Trust this project's hooks, actions, and adapters", Category: categoryProject, Flags: []urfave.Flag{&urfave.BoolFlag{Name: "show", Usage: "Show what trust covers without granting it"}}, Action: func(_ context.Context, cmd *urfave.Command) error {
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			if cfg.Discovery.ControlRoot == "" {
				return &Error{Reason: "unavailable", Message: "trust requires a project control root"}
			}
			digest, err := cfg.TrustDigest()
			if err != nil {
				return err
			}
			if !cmd.Bool("show") {
				if err = cfg.GrantTrust(); err != nil {
					return &Error{Reason: "rejected", Message: err.Error()}
				}
			}
			data := struct {
				Root    string                 `json:"root"`
				Digest  string                 `json:"digest"`
				Granted bool                   `json:"granted"`
				Entries []project.Privileged   `json:"entries"`
				Hooks   []project.HookConfig   `json:"hooks,omitempty"`
				Actions []project.ActionConfig `json:"actions,omitempty"`
				Sources []project.SourceConfig `json:"sources,omitempty"`
				Forges  []project.ForgeConfig  `json:"forges,omitempty"`
			}{cfg.Discovery.ControlRoot, digest, !cmd.Bool("show"), cfg.Privileged, cfg.Hooks, cfg.Actions, cfg.Sources, cfg.Changes.Forges}
			if data.Granted {
				for i := range data.Entries {
					data.Entries[i].Trusted = true
				}
			}
			if cmd.Bool("json") {
				return success(out, "trust", data)
			}
			verb := "Privileged config"
			if data.Granted {
				verb = "Trusted privileged config"
			}
			if err := writeLine(out, fmt.Sprintf("%s: %s\nSHA-256: %s", verb, data.Root, digest)); err != nil {
				return err
			}
			// Show the actual argv, conditions, cwd and source declarations before consent.
			if cmd.Bool("show") {
				b, err := json.MarshalIndent(data, "", "  ")
				if err != nil {
					return err
				}
				return writeLine(out, string(b))
			}
			return nil
		}},
		{Name: "doctor", Usage: "Diagnose configuration, trust, hooks, cache, coordination, sources, accounts, and forges", Category: categoryProject, Flags: []urfave.Flag{&urfave.BoolFlag{Name: "online", Usage: "Also probe network sources (installed adapters only)"}}, Action: func(ctx context.Context, cmd *urfave.Command) error {
			cfg, configErr := loadConfig(cmd, *directory)
			checks := []doctorCheck{{"config", "pass", "Configuration is valid", "No action needed"}}
			var forgeReports []forgeReport
			if configErr != nil {
				checks[0] = doctorCheck{"config", "fail", configErr.Error(), "Correct the reported configuration key or YAML syntax"}
				for _, name := range []string{"trust", "hooks", "control-root", "local-config", "cache", "worklease", "claims", "sources", "accounts", "forges"} {
					checks = append(checks, doctorCheck{name, "skip", "Configuration could not be loaded", "Fix configuration and rerun bl doctor"})
				}
			} else {
				if len(cfg.Ignored) > 0 {
					messages := make([]string, len(cfg.Ignored))
					for n, ignored := range cfg.Ignored {
						messages[n] = fmt.Sprintf("%s: line %d: key %s is ignored in %s config", ignored.Origin.File, ignored.Origin.Line, ignored.Key, ignored.Origin.Layer)
					}
					checks[0] = doctorCheck{"config", "warn", strings.Join(messages, "; "), "Move " + cfg.Ignored[0].Key + " to your user config (" + cfg.Paths.ConfigFile + ")"}
				}
				checks = append(checks, trustCheck(cfg), hooksCheck(cfg), branchCheck(ctx, cfg), localConfigCheck(ctx, cfg), cacheCheck(ctx, cfg), workleaseCheck(ctx, cfg), claimsCheck(ctx, cfg), sourceCheck(cfg, cmd.Bool("online")), accountsCheck(cfg))
				forges, reports := forgesCheck(ctx, cfg)
				checks, forgeReports = append(checks, forges), reports
			}
			data := doctorData{Checks: checks, Forges: forgeReports}
			failed := false
			for _, c := range checks {
				failed = failed || c.Status == "fail"
			}
			if !cmd.Bool("json") {
				if err := writeDoctor(out, checks); err != nil {
					return err
				}
			}
			if failed {
				e := &Error{Reason: "rejected", Message: "doctor found failing checks"}
				if cmd.Bool("json") {
					e.Data = data
				}
				return e
			}
			if cmd.Bool("json") {
				return success(out, "doctor", data)
			}
			return nil
		}},
	}
}

func trustCheck(cfg project.Config) doctorCheck {
	c := doctorCheck{"trust", "pass", "All effective privileged declarations are trusted", "No action needed"}
	if keys := cfg.Untrusted(); len(keys) != 0 {
		c.Status = "fail"
		c.Message = "Untrusted: " + strings.Join(keys, ", ")
		c.Fix = "Review and trust with `bl trust --show && bl trust`"
	}
	return c
}

func hooksCheck(cfg project.Config) doctorCheck {
	c := doctorCheck{"hooks", "pass", "Trusted hooks and actions resolve", "No action needed"}
	if len(cfg.Hooks)+len(cfg.Actions) == 0 {
		c.Status, c.Message = "skip", "No hooks or actions"
		return c
	}
	var messages, fixes []string
	for _, d := range hooks.Diagnose(cfg) {
		if d.Inert {
			if c.Status == "pass" {
				c.Status = "warn"
			}
		} else {
			c.Status = "fail"
		}
		messages = append(messages, d.Message)
		if !slices.Contains(fixes, d.Fix) {
			fixes = append(fixes, d.Fix)
		}
	}
	if len(messages) > 0 {
		c.Message, c.Fix = strings.Join(messages, "; "), strings.Join(fixes, "; ")
	}
	return c
}

func branchCheck(ctx context.Context, cfg project.Config) doctorCheck {
	c := doctorCheck{"control-root", "pass", "Control checkout is on the default branch", "No action needed"}
	if cfg.Discovery.CommonDir == "" {
		c.Status = "skip"
		c.Message = "No Git control checkout"
		c.Fix = "Run inside a Git repository"
		return c
	}
	// Only fixed, local Git metadata queries: never fetch, run hooks, or contact a remote.
	git := func(args ...string) (string, error) {
		runCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		command := exec.CommandContext(runCtx, "git", append([]string{"-C", cfg.Discovery.ControlRoot}, args...)...)
		b, err := command.Output()
		return strings.TrimSpace(string(b)), err
	}
	branch, err := git("symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		c.Status = "warn"
		c.Message = "Control checkout has a detached or unreadable HEAD"
		c.Fix = "Check out the repository's default branch in the control root"
		return c
	}
	defaultRef, _ := git("symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
	expected := strings.TrimPrefix(defaultRef, "refs/remotes/origin/")
	if expected == "" {
		expected, _ = git("config", "--get", "init.defaultBranch")
	}
	if expected == "" {
		for _, candidate := range []string{"main", "master"} {
			if _, e := git("show-ref", "--verify", "--quiet", "refs/heads/"+candidate); e == nil {
				expected = candidate
				break
			}
		}
	}
	if expected == "" {
		c.Status = "warn"
		c.Message = "Default branch is unknown (control checkout: " + branch + ")"
		c.Fix = "Set the local origin/HEAD symbolic ref to the repository's default branch"
	} else if branch != expected {
		c.Status = "warn"
		c.Message = "Control checkout is on " + branch + ", not " + expected
		c.Fix = "Check out " + expected + " in " + cfg.Discovery.ControlRoot
	}
	return c
}

// Check both index and ignore rules: a tracked file can also match an ignore rule.
func localConfigCheck(ctx context.Context, cfg project.Config) doctorCheck {
	c := doctorCheck{"local-config", "pass", "backlog.local.yaml is untracked and ignored", "No action needed"}
	if _, err := os.Lstat(project.LocalFile(cfg.Discovery.ControlRoot)); errors.Is(err, os.ErrNotExist) {
		c.Status, c.Message = "skip", "No backlog.local.yaml"
		return c
	}
	git := func(args ...string) error {
		runCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		return exec.CommandContext(runCtx, "git", append([]string{"-C", cfg.Discovery.ControlRoot}, args...)...).Run()
	}
	tracked := git("ls-files", "--error-unmatch", "--", "backlog.local.yaml") == nil
	ignored := git("check-ignore", "--quiet", "--no-index", "--", "backlog.local.yaml") == nil
	if tracked || !ignored {
		c.Status = "warn"
		c.Message = "backlog.local.yaml is tracked or not ignored"
		c.Fix = "Keep backlog.local.yaml untracked and add /backlog.local.yaml to .gitignore; bl never edits ignore rules"
	}
	return c
}

func cacheCheck(ctx context.Context, cfg project.Config) doctorCheck {
	c := doctorCheck{"cache", "pass", "Configured native caches are healthy or not yet created", "No action needed"}
	for _, s := range cfg.Sources {
		if s.Type != "native" {
			continue
		}
		path := s.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(cfg.Discovery.ControlRoot, path)
		}
		store := cache.New(cfg.Paths.CacheDir, cfg.Project.ID, s.ID, path)
		if _, err := os.Stat(store.Path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			c.Status = "fail"
			c.Message = err.Error()
			c.Fix = "Make the cache readable or move it aside, then rerun bl doctor"
			return c
		}
		// Read-only mode avoids schema creation, migrations or automatic repair.
		dsn := (&url.URL{Scheme: "file", Path: store.Path, RawQuery: "mode=ro"}).String()
		db, err := sql.Open("sqlite", dsn)
		if err == nil {
			probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			var result string
			err = db.QueryRowContext(probeCtx, "PRAGMA quick_check").Scan(&result)
			cancel()
			_ = db.Close()
			if err == nil && result != "ok" {
				err = errors.New(result)
			}
		}
		if err != nil {
			c.Status = "fail"
			c.Message = s.ID + ": " + err.Error()
			c.Fix = "Move the disposable cache aside and rerun a read to rebuild it"
			return c
		}
	}
	return c
}

func workleaseCheck(ctx context.Context, cfg project.Config) doctorCheck {
	c := doctorCheck{"worklease", "pass", "Worklease supports schema v2 and is at least " + worklease.MinimumVersion, "No action needed"}
	if _, err := exec.LookPath("worklease"); err != nil {
		c.Status = "warn"
		if cfg.Coordination.Enabled() {
			c.Status = "fail"
		}
		c.Message = "Worklease is not installed"
		c.Fix = "Install Worklease >= " + worklease.MinimumVersion + " and add it to PATH"
		return c
	}
	version, err := worklease.Probe(ctx, cfg.Discovery.ControlRoot)
	if err != nil {
		c.Status = "fail"
		c.Message = "Worklease version probe failed or is incompatible"
		c.Fix = "Install Worklease >= " + worklease.MinimumVersion + " with schema v2 support"
		return c
	}
	c.Message = "Worklease " + version + " (schema v2)"
	if cfg.Coordination.Enabled() {
		if conflict := worklease.New(cfg).HostLocalConflict(ctx); conflict != "" {
			c.Status, c.Message, c.Fix = "fail", conflict, "Set project.id in backlog.yaml, or select a local Worklease profile"
		}
	}
	return c
}

// Lapsed claims are reported, never reclaimed: an item that keeps killing its
// agent would otherwise loop and starve the queue.
func claimsCheck(ctx context.Context, cfg project.Config) doctorCheck {
	c := doctorCheck{"claims", "pass", "Every active item has a live claim", "No action needed"}
	if !cfg.Coordination.Enabled() {
		c.Status, c.Message, c.Fix = "skip", "Coordination is not configured", "No action needed"
		return c
	}
	// Doctor stays offline: only file sources, and claims are read once below.
	local := cfg
	local.Sources, local.Coordination = nil, project.CoordinationConfig{}
	for _, s := range cfg.Sources {
		if s.Type == "native" || s.Type == "backlog-md" {
			local.Sources = append(local.Sources, s)
		}
	}
	if len(local.Sources) == 0 {
		c.Status, c.Message = "skip", "No local sources"
		return c
	}
	reads, err := engine.LoadReads(ctx, local, false)
	if err != nil {
		c.Status, c.Message, c.Fix = "skip", "Items could not be read: "+err.Error(), "Run bl check, then rerun bl doctor"
		return c
	}
	var active []model.Item
	for _, item := range reads.Query.Items {
		if item.Category == model.Active {
			active = append(active, item)
		}
	}
	// Items load before claims: an active transition acquires before it writes.
	states, _, err := engine.ClaimStates(ctx, active, time.Now())
	if err != nil {
		c.Status, c.Message, c.Fix = "skip", "Claim list unavailable: "+err.Error(), "Rerun bl doctor once Worklease is reachable"
		return c
	}
	var unclaimed []string
	for _, item := range active {
		if states[item.Ref] == engine.ClaimNone {
			unclaimed = append(unclaimed, item.Ref.ID)
		}
	}
	if len(unclaimed) > 0 {
		c.Status = "warn"
		c.Message = "Active without a live claim: " + strings.Join(unclaimed, ", ")
		c.Fix = "Resume each with bl claim ID, or move it to todo, done, or canceled"
	}
	return c
}

// accountsCheck reports, offline, whether each provider source's account can
// authenticate. It shares bl auth status's evaluation and never runs helpers.
func accountsCheck(cfg project.Config) doctorCheck {
	manager := oauthManager(cfg)
	ready := 0
	for i, s := range cfg.Sources {
		// An untrusted source is inert; the trust check reports it.
		if s.Type != "github" && s.Type != "linear" && s.Type != "jira" && s.Type != "github-pulls" || cfg.RequireTrusted(fmt.Sprintf("sources[%d]", i)) != nil {
			continue
		}
		account, err := cfg.SourceAccount(s)
		if s.Type == "github-pulls" {
			account, err = cfg.ForgeAccount(s.PullsForge())
		}
		if err != nil {
			return doctorCheck{"accounts", "fail", "Source " + s.ID + ": " + err.Error(), "Add the source's account to " + cfg.Paths.ConfigFile + "; see `bl auth status` or `bl doctor`"}
		}
		provider := account.Provider
		if provider == "" {
			provider = s.Type
		}
		status := accountStatusFor(manager, provider, account, cfg.Paths.ConfigFile)
		if !status.Ready {
			return doctorCheck{"accounts", "fail", "Source " + s.ID + " account " + status.Account + ": " + status.State, status.Fix}
		}
		ready++
	}
	if ready == 0 {
		return doctorCheck{"accounts", "skip", "No trusted provider sources", "No action needed"}
	}
	return doctorCheck{"accounts", "pass", "Provider source accounts are ready; reads verify them", "No action needed"}
}

func sourceCheck(cfg project.Config, online bool) doctorCheck {
	c := doctorCheck{"sources", "pass", "Sources are configured; no network checks requested", "No action needed"}
	if len(cfg.Sources) == 0 {
		c.Status = "fail"
		c.Message = "No sources configured"
		c.Fix = "Add a source to backlog.yaml with `bl source add` or run `bl init`"
		return c
	}
	for i, s := range cfg.Sources {
		if err := cfg.RequireTrusted(fmt.Sprintf("sources[%d]", i)); err != nil {
			c.Status = "fail"
			c.Message = err.Error()
			c.Fix = "Review and trust with `bl trust --show && bl trust`"
			return c
		}
		if s.Type == "jira" {
			c.Message = "Jira Cloud configured; reads verify credentials and visible JQL scope"
			continue
		}
		if s.Type == "linear" {
			c.Message = "Linear configured; reads verify credentials, organization and team bindings"
			continue
		}
		if s.Type == "github" {
			c.Message = "GitHub configured; reads verify credentials, repository and project bindings"
			continue
		}
		if s.Type == "github-pulls" {
			c.Message = "GitHub pull requests configured; reads verify credentials and repository"
			continue
		}
		if s.Type == "external" {
			if len(s.Run) == 0 || s.Run[0] == "" {
				c.Status, c.Message, c.Fix = "fail", "External source requires executable argv", "Configure sources.run"
				return c
			}
			c.Message = "External adapters configured; use bl adapter check EXEC for explicit execution"
			continue
		}
		if s.Type != "native" && s.Type != "backlog-md" {
			c.Status = "fail"
			c.Message = "Source " + s.ID + " (" + s.Type + ") is not available in this build"
			c.Fix = "Use a build with this adapter or configure a native source"
			return c
		}
		path := s.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(cfg.Discovery.ControlRoot, path)
		}
		info, err := os.Stat(path)
		if err != nil || !info.IsDir() || s.Path == "" || s.Prefix == "" {
			c.Status = "fail"
			c.Message = "Source " + s.ID + " requires an existing directory and a prefix"
			c.Fix = "Correct sources.path and sources.prefix in backlog.yaml or run `bl init`"
			return c
		}
	}
	if online && c.Message == "Sources are configured; no network checks requested" {
		c.Message = "File sources are local; no network probes needed"
	}
	return c
}

type forgeReport struct {
	Type       string           `json:"type"`
	Host       string           `json:"host"`
	Repo       string           `json:"repo"`
	Account    string           `json:"account"`
	Explicit   bool             `json:"explicit"`
	Status     string           `json:"status"`
	Unreadable []string         `json:"unreadable,omitempty"`
	Error      string           `json:"error,omitempty"`
	Sync       changes.PullSync `json:"sync"`
}

// forgeProbeTimeout bounds each forge's one-page read.
const forgeProbeTimeout = 15 * time.Second

// configChanges is changes config with the forges it resolved to; Reason
// and Fix say why none did, in the doctor forges check's words.
type configChanges struct {
	Git    bool          `json:"git"`
	Forges []configForge `json:"forges"`
	Reason string        `json:"reason,omitempty"`
	Fix    string        `json:"fix,omitempty"`
}

// configForge is one resolved forge; Error says why it can't be read.
type configForge struct {
	Type     string `json:"type"`
	Host     string `json:"host"`
	Repo     string `json:"repo"`
	Account  string `json:"account,omitempty"`
	Implicit bool   `json:"implicit"`
	Error    string `json:"error,omitempty"`
}

func effectiveChanges(cfg project.Config) configChanges {
	resolved, gap := engine.ResolveForges(cfg)
	out := configChanges{Git: cfg.Changes.Git, Forges: []configForge{}}
	for _, f := range resolved {
		forge := configForge{Type: f.Type, Host: f.Host, Repo: f.Repo, Account: f.Account, Implicit: !f.Explicit}
		if f.Err != nil {
			forge.Error = f.Err.Error()
		}
		out.Forges = append(out.Forges, forge)
	}
	if len(resolved) == 0 {
		var status string
		status, out.Reason, out.Fix = noForge(cfg, gap)
		if status == "skip" {
			out.Fix = ""
		}
	}
	return out
}

// noForge says why cfg resolved no forge from gap, ResolveForges' second
// result, as a doctor status, message, and fix; bl config show says the same.
func noForge(cfg project.Config, gap *engine.ForgeGap) (status, message, fix string) {
	if gap == nil {
		return "skip", "No changes.forges and no GitHub or GitLab origin", "No action needed"
	}
	label := map[string]string{"github": "GitHub", "gitlab": "GitLab"}[gap.Type]
	origin := gap.Host + "/" + gap.Repo
	if len(gap.Accounts) == 0 {
		account := "{name: personal, host: " + gap.Host + ", user: YOUR_LOGIN"
		login := ", then run bl auth login " + gap.Type + " personal"
		switch {
		case gap.Type == "gitlab":
			account += ", env: GITLAB_TOKEN"
			login = ""
		case gap.Host == "github.com":
			account += ", oauth: true"
		}
		return "warn",
			"Origin " + origin + " has no forge: no " + label + " account for " + gap.Host + ", so linked pull requests never appear",
			"Add a " + label + " account for " + gap.Host + " to user config (" + cfg.Paths.ConfigFile + "): accounts: {" + gap.Type + ": [" + account + "}]}" + login
	}
	return "warn",
		"Origin " + origin + " has no forge: " + label + " accounts " + strings.Join(gap.Accounts, ", ") + " all match " + gap.Host,
		"Pick one in backlog.yaml, then run bl trust: changes: {forges: [{type: " + gap.Type + ", host: " + gap.Host + ", repo: " + gap.Repo + ", account: " + gap.Accounts[0] + "}]}"
}

// forgesCheck reports how linked changes' forges resolved and whether each
// can read one page of pull requests with checks and closing references.
func forgesCheck(ctx context.Context, cfg project.Config) (doctorCheck, []forgeReport) {
	resolved, gap := engine.ResolveForges(cfg)
	if len(resolved) == 0 {
		status, message, fix := noForge(cfg, gap)
		return doctorCheck{"forges", status, message, fix}, nil
	}
	c := doctorCheck{"forges", "pass", "", "No action needed"}
	var reports []forgeReport
	var messages, fixes []string
	for _, f := range resolved {
		r := forgeReport{Type: f.Type, Host: f.Host, Repo: f.Repo, Account: f.Account, Explicit: f.Explicit, Status: "ok", Sync: changes.ReadPullSync(f.Cache, f.Repo)}
		fix := ""
		if f.Err != nil {
			r.Status, r.Error = "fail", f.Err.Error()
			fix = "Correct changes.forges or add its account to user config"
			if f.Untrusted {
				fix = "Review bl trust --show, then run bl trust"
			}
		} else if prober, ok := f.Forge.(interface {
			Probe(context.Context) ([]string, error)
		}); ok {
			probeCtx, cancel := context.WithTimeout(ctx, forgeProbeTimeout)
			unreadable, err := prober.Probe(probeCtx)
			cancel()
			switch {
			case err != nil:
				r.Status, r.Error, r.Unreadable = "fail", err.Error(), []string{"pull requests"}
				fix = "Grant the account read access to " + f.Repo + "'s pull requests, or check bl auth status"
			case len(unreadable) > 0:
				r.Status, r.Unreadable = "warn", unreadable
				fix = "Grant the account read access to " + f.Repo + "'s " + strings.Join(unreadable, " and ")
			}
		}
		origin := "implicit"
		if f.Explicit {
			origin = "explicit"
		}
		message := fmt.Sprintf("%s %s on %s, account %s, %s: %s", f.Type, f.Repo, f.Host, cmp.Or(f.Account, "none"), origin, r.Status)
		switch {
		case r.Error != "" && len(r.Unreadable) > 0:
			message += " (can't read pull requests: " + r.Error + ")"
		case r.Error != "":
			message += " (" + r.Error + ")"
		case len(r.Unreadable) > 0:
			message += " (can't read " + strings.Join(r.Unreadable, ", ") + ")"
		}
		message += fmt.Sprintf("; %d pull requests kept", r.Sync.Kept)
		if !r.Sync.Refreshed.IsZero() {
			message += ", refreshed " + r.Sync.Refreshed.UTC().Format(time.RFC3339)
		} else {
			message += ", never refreshed"
		}
		if r.Sync.Reading {
			message += ", still reading older ones"
		}
		messages = append(messages, message)
		if fix != "" && !slices.Contains(fixes, fix) {
			fixes = append(fixes, fix)
		}
		if r.Status == "fail" || r.Status == "warn" && c.Status == "pass" {
			c.Status = r.Status
		}
		reports = append(reports, r)
	}
	c.Message = strings.Join(messages, "; ")
	if len(fixes) > 0 {
		c.Fix = strings.Join(fixes, "; ")
	}
	return c, reports
}
