// Package remote supplies the shared cache, credential and HTTP boundaries for
// remote adapters. Provider adapters still own their wire format and versions.
package remote

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/brettinternet/backlog/internal/oauth"
	"github.com/brettinternet/backlog/internal/proctree"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source"
)

// Secrets holds credentials only in memory. Share one instance across the
// client's adapters so old credentials remain redacted after a refresh.
type Secrets struct {
	mu       sync.RWMutex
	values   []string
	variants []string
	replacer *strings.Replacer
}

func (*Secrets) String() string   { return "[REDACTED]" }
func (*Secrets) GoString() string { return "[REDACTED]" }

// ProcessSecrets is shared by configured remote sources and explicit OAuth
// lifecycle commands so rotated tokens remain redacted for the process lifetime.
var ProcessSecrets = &Secrets{}

func redactionVariants(value string) []string {
	var variants []string
	addVariant := func(v string) {
		if v == "" || slices.Contains(variants, v) {
			return
		}
		variants = append(variants, v)
	}
	addVariant(value)

	var noHTML bytes.Buffer
	enc := json.NewEncoder(&noHTML)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err == nil {
		raw := bytes.TrimSuffix(noHTML.Bytes(), []byte("\n"))
		if len(raw) >= 2 {
			addVariant(string(raw[1 : len(raw)-1]))
		}
	}

	if encoded, err := json.Marshal(value); err == nil && len(encoded) >= 2 {
		addVariant(string(encoded[1 : len(encoded)-1]))
	}

	addVariant(url.QueryEscape(value))
	return variants
}

func (s *Secrets) add(value string) {
	if s == nil || value == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.Contains(s.values, value) {
		return
	}
	s.values = append(s.values, value)

	next := make([]string, len(s.variants), len(s.variants)+4)
	copy(next, s.variants)
	for _, v := range redactionVariants(value) {
		if !slices.Contains(next, v) {
			next = append(next, v)
		}
	}
	slices.SortFunc(next, func(a, b string) int {
		if len(a) != len(b) {
			return cmp.Compare(len(b), len(a))
		}
		return cmp.Compare(a, b)
	})
	pairs := make([]string, 0, len(next)*2)
	for _, v := range next {
		pairs = append(pairs, v, "[REDACTED]")
	}
	s.variants = next
	s.replacer = strings.NewReplacer(pairs...)
}

func (s *Secrets) Redact(text string) string {
	if s == nil || text == "" {
		return text
	}
	s.mu.RLock()
	replacer := s.replacer
	s.mu.RUnlock()
	if replacer == nil {
		return text
	}
	return replacer.Replace(text)
}

// RedactCut redacts text that was cut short, also dropping a trailing
// fragment that may begin a secret the cut split.
func (s *Secrets) RedactCut(text string) string {
	if s == nil || text == "" {
		return text
	}
	s.mu.RLock()
	replacer := s.replacer
	variants := s.variants
	s.mu.RUnlock()
	if replacer == nil {
		return text
	}
	text = replacer.Replace(text)
	end := len(text)
	for _, v := range variants {
		for n := min(len(v)-1, len(text)); n > 0; n-- {
			if strings.HasSuffix(text, v[:n]) {
				end = min(end, len(text)-n)
				break
			}
		}
	}
	return text[:end]
}

// Credential deliberately has no exported token field or JSON representation.
// Only Client can attach it to a request. Formatting never reveals the value.
// Register adds a credential to the process-wide redaction set before it can
// be reflected by a verifier or provider response.
func (s *Secrets) Register(value string) { s.add(value) }

type Credential struct {
	token  string
	oauth  bool
	scopes []string
	source *Credentials
}

// HasScope preserves helper behavior; OAuth permissions come only from the
// actual token response stored by the shared manager.
func (c Credential) HasScope(scope string) bool {
	if !c.oauth {
		return true
	}
	for _, granted := range c.scopes {
		if granted == scope {
			return true
		}
	}
	return false
}

func (Credential) String() string   { return "[REDACTED]" }
func (Credential) GoString() string { return "[REDACTED]" }

const (
	defaultReadCacheTTL  = 5 * time.Minute
	maxCachedCredentials = 256
)

type cachedCredential struct {
	credential Credential
	expiresAt  time.Time
}

// Credentials is the bounded helper/principal-verification path ported from
// Worklease v1.9.3 internal/queue/credential_helper.go, without its journals.
// Share it across adapters: identical helper commands cannot refresh in parallel.
type Credentials struct {
	Secrets *Secrets
	OAuth   *oauth.Manager
	// ReadTTL bounds in-memory caching of verified read credentials for
	// helper/environment accounts. Zero uses defaultReadCacheTTL (5 minutes).
	ReadTTL time.Duration
	now     func() time.Time // nil uses time.Now
	mu      sync.Mutex
	locks   map[[32]byte]chan struct{}
	cache   map[[32]byte]cachedCredential
}

func (h *Credentials) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func (h *Credentials) readTTL() time.Duration {
	if h.ReadTTL > 0 {
		return h.ReadTTL
	}
	return defaultReadCacheTTL
}

func readCacheKey(account project.AccountConfig, scope string) [32]byte {
	raw, _ := json.Marshal(struct {
		Provider, Name, Host, User, Email, Env, Scope string
		Credential                                    []string
	}{
		Provider:   account.Provider,
		Name:       account.Name,
		Host:       account.Host,
		User:       account.User,
		Email:      account.Email,
		Env:        account.Env,
		Scope:      scope,
		Credential: account.Credential,
	})
	return sha256.Sum256(raw)
}

func (h *Credentials) cached(key [32]byte) (Credential, bool) {
	now := h.clock()
	h.mu.Lock()
	defer h.mu.Unlock()
	entry, ok := h.cache[key]
	if !ok {
		return Credential{}, false
	}
	if !now.Before(entry.expiresAt) {
		delete(h.cache, key)
		return Credential{}, false
	}
	return entry.credential, true
}

func (h *Credentials) storeCached(key [32]byte, cred Credential) {
	now := h.clock()
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cache == nil {
		h.cache = make(map[[32]byte]cachedCredential)
	}
	if _, exists := h.cache[key]; !exists && len(h.cache) >= maxCachedCredentials {
		for k, entry := range h.cache {
			if !now.Before(entry.expiresAt) {
				delete(h.cache, k)
			}
		}
		if len(h.cache) >= maxCachedCredentials {
			clear(h.cache)
		}
	}
	h.cache[key] = cachedCredential{credential: cred, expiresAt: now.Add(h.readTTL())}
}

func (h *Credentials) invalidateToken(token string) {
	if h == nil || token == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, entry := range h.cache {
		if entry.credential.token == token {
			delete(h.cache, k)
		}
	}
}

// Resolve uses only an explicitly selected user account, never ambient provider
// credentials. The provider must verify the supplied token's principal. Resolve
// again immediately before writes. Neither helper nor verifier errors escape.
func (h *Credentials) Resolve(ctx context.Context, account project.AccountConfig, verify func(context.Context, Credential) (string, error)) (Credential, error) {
	return h.resolve(ctx, account, "", false, verify)
}

// ResolveRead caches verified helper/environment credentials in memory per
// account and verifier scope for a bounded TTL, evicting immediately on 401.
// OAuth accounts always resolve through the OAuth manager without read caching.
func (h *Credentials) ResolveRead(ctx context.Context, account project.AccountConfig, scope string, verify func(context.Context, Credential) (string, error)) (Credential, error) {
	return h.resolve(ctx, account, scope, true, verify)
}

func (h *Credentials) resolve(ctx context.Context, account project.AccountConfig, scope string, useCache bool, verify func(context.Context, Credential) (string, error)) (Credential, error) {
	// Messages are fixed, so they cross the source boundary to name the cause.
	fail := func(message string) (Credential, error) {
		return Credential{}, source.Refuse("unavailable", "credentials: "+message)
	}
	if h.Secrets == nil || account.User == "" || verify == nil {
		return fail("expected user, secret store and verifier required")
	}
	if account.OAuth {
		if len(account.Credential) != 0 || account.Env != "" || h.OAuth == nil || account.Provider == "" {
			return Credential{}, oauth.Failure(oauth.CodeProviderUnavailable, time.Time{})
		}
		tokens, err := h.OAuth.Resolve(ctx, oauth.Account{Provider: account.Provider, Name: account.Name, Host: account.Host, User: account.User, OptIn: account.OAuth}, func(ctx context.Context, tokens oauth.Tokens) (string, error) {
			h.Secrets.add(tokens.AccessToken)
			credential := Credential{token: tokens.AccessToken, oauth: true, scopes: tokens.GrantedScopes}
			principal, verifyErr := verify(ctx, credential)
			if verifyErr != nil {
				var limited ScheduleDiagnostic
				if errors.As(verifyErr, &limited) {
					return "", oauth.Failure(oauth.CodeRateLimited, limited.RetryAt)
				}
			}
			return principal, verifyErr
		})
		if err != nil {
			return Credential{}, err
		}
		return Credential{token: tokens.AccessToken, oauth: true, scopes: tokens.GrantedScopes}, nil
	}
	if (len(account.Credential) == 0) == (account.Env == "") {
		return fail("one helper or environment variable required")
	}
	var cacheKey [32]byte
	if useCache {
		cacheKey = readCacheKey(account, scope)
		if cred, ok := h.cached(cacheKey); ok {
			h.Secrets.add(cred.token)
			return cred, nil
		}
	}
	key := sha256.Sum256([]byte(strings.Join(account.Credential, "\x00") + "\x00" + account.Env))
	h.mu.Lock()
	if h.locks == nil {
		h.locks = make(map[[32]byte]chan struct{})
	}
	lock := h.locks[key]
	if lock == nil {
		lock = make(chan struct{}, 1)
		h.locks[key] = lock
	}
	h.mu.Unlock()
	select {
	case lock <- struct{}{}:
	case <-ctx.Done():
		return fail("canceled waiting for refresh")
	}
	defer func() { <-lock }()
	if useCache {
		if cred, ok := h.cached(cacheKey); ok {
			h.Secrets.add(cred.token)
			return cred, nil
		}
	}
	bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	token := os.Getenv(account.Env)
	if len(account.Credential) > 0 {
		if account.Credential[0] == "" {
			return fail("helper executable required")
		}
		cmd := exec.CommandContext(bounded, account.Credential[0], account.Credential[1:]...)
		cmd.Env = helperEnvironment()
		cmd.WaitDelay = time.Second
		output, stderr := &boundedOutput{cancel: cancel}, &boundedOutput{cancel: cancel}
		cmd.Stdout, cmd.Stderr = output, stderr
		tree, err := proctree.Start(cmd)
		defer tree.Kill()
		if err != nil {
			return fail("helper could not start")
		}
		err = cmd.Wait()
		// The exit code is the one helper detail safe to report: a locked
		// keychain and a missing secret fail differently, never with output.
		var exit *exec.ExitError
		switch {
		case output.exceeded || stderr.exceeded:
			return fail("helper output exceeded 4KiB")
		case ctx.Err() != nil:
			return fail("canceled waiting for helper")
		case bounded.Err() != nil:
			return fail("helper timed out after 15s")
		case errors.As(err, &exit) && exit.ExitCode() >= 0:
			return fail(fmt.Sprintf("helper exited %d", exit.ExitCode()))
		case err != nil:
			return fail("helper failed")
		}
		token = strings.TrimSpace(output.buffer.String())
	}
	if len(token) == 0 || len(token) > 4096 || strings.ContainsAny(token, "\r\n\x00") {
		return fail("expected one non-empty token line, at most 4KiB")
	}
	h.Secrets.add(token) // before the verifier can reflect it in any response
	cred := Credential{token: token, source: h}
	principal, err := verify(bounded, cred)
	if err != nil {
		var diagnostic ScheduleDiagnostic
		if errors.As(err, &diagnostic) {
			return Credential{}, diagnostic
		}
		if errors.Is(err, errUnauthorized) {
			h.invalidateToken(token)
			return fail("the provider rejected the token; renew it")
		}
		return fail("cannot verify authenticated principal")
	}
	if principal != account.User {
		return fail("authenticated principal differs from configured user")
	}
	if useCache {
		h.storeCached(cacheKey, cred)
	}
	return cred, nil
}
func helperEnvironment() []string {
	var env []string
	for _, key := range []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "TMPDIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

type boundedOutput struct {
	buffer   bytes.Buffer
	exceeded bool
	cancel   context.CancelFunc
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	n := len(p)
	if b.buffer.Len()+n > 4096 {
		b.exceeded = true
		b.cancel()
		p = p[:max(0, 4096-b.buffer.Len())]
	}
	_, _ = b.buffer.Write(p)
	return n, nil
}
