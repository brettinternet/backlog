package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/testkit"
)

func helper(t *testing.T, script string) []string {
	testkit.Unix(t, "a shell-script credential helper")
	t.Helper()
	path := filepath.Join(t.TempDir(), "credential-helper")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	return []string{path}
}

// Catches subprocess credential inheritance, helper stderr/verifier leakage,
// principal substitution, oversized helper output and unsafe token formatting.
func TestCredentialsBoundedPrivateAndVerified(t *testing.T) {
	testkit.Isolate(t)
	const canary = "canary-private-credential-49bc"
	t.Setenv("GH_TOKEN", canary)
	t.Setenv("WORKLEASE_SESSION_ID", canary)
	secrets := &Secrets{}
	resolver := &Credentials{Secrets: secrets}
	account := project.AccountConfig{User: "alice", Credential: helper(t, "[ -z \"$GH_TOKEN$WORKLEASE_SESSION_ID\" ] || exit 2\nprintf 'canary-private-credential-49bc\\n'\n")}
	verify := func(_ context.Context, credential Credential) (string, error) {
		if credential.token != canary {
			t.Fatal("wrong helper token")
		}
		return "alice", nil
	}
	credential, err := resolver.Resolve(context.Background(), account, verify)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprintf("%v %#v", credential, credential), canary) {
		t.Fatal("credential formatting leaked")
	}
	if secrets.Redact("prefix "+canary) != "prefix [REDACTED]" {
		t.Fatal("credential not registered for redaction")
	}
	if fmt.Sprintf("%v %#v", secrets, secrets) != "[REDACTED] [REDACTED]" {
		t.Fatal("secret registry formatting leaked")
	}
	secrets.Register("")
	if secrets.Redact("plain text") != "plain text" {
		t.Fatal("empty secret corrupted redaction")
	}
	badVerify := func(context.Context, Credential) (string, error) { return "", fmt.Errorf("error %s", canary) }
	if _, err = resolver.Resolve(context.Background(), account, badVerify); err == nil || strings.Contains(err.Error(), canary) {
		t.Fatalf("unsafe verifier error: %v", err)
	}
	account.User = "mallory"
	if _, err = resolver.Resolve(context.Background(), account, verify); err == nil {
		t.Fatal("wrong principal accepted")
	}
	account.User = "alice"
	for _, script := range []string{"printf 'canary-private-credential-49bc' >&2; exit 2\n", "printf '%4097s' x\n", "printf '%4097s' x >&2; printf 'token'\n"} {
		account.Credential = helper(t, script)
		if _, err = resolver.Resolve(context.Background(), account, verify); err == nil || strings.Contains(err.Error(), canary) {
			t.Fatalf("unsafe helper failure: %v", err)
		}
	}
	// A locked keychain exits nonzero; the code tells it apart from a timeout.
	account.Credential = helper(t, "exit 36\n")
	if _, err = resolver.Resolve(context.Background(), account, verify); err == nil || err.Error() != "unavailable: credentials: helper exited 36" {
		t.Fatalf("helper exit status lost: %v", err)
	}
	account.Credential = nil
	account.Env = "GH_TOKEN"
	if _, err = resolver.Resolve(context.Background(), account, verify); err != nil {
		t.Fatal(err)
	}
}

// Catches an expired helper token surfacing as a generic source failure,
// indistinguishable from an outage, instead of asking for renewal.
func TestRejectedTokenNamesRenewal(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	parsed, _ := url.Parse(server.URL)
	secrets := &Secrets{}
	client := Client{Host: parsed.Host, Account: "alice", HTTP: server.Client(), Scheduler: NewScheduler(), Secrets: secrets}
	account := project.AccountConfig{User: "alice", Credential: helper(t, "printf 'expired-token\\n'\n")}
	_, err := (&Credentials{Secrets: secrets}).Resolve(context.Background(), account, func(ctx context.Context, c Credential) (string, error) {
		req, _ := http.NewRequest(http.MethodPost, server.URL, nil)
		_, err := client.Do(ctx, req, c)
		return "", err
	})
	err = (&Source{secrets: secrets}).safeError(err)
	if err == nil || err.Error() != "unavailable: credentials: the provider rejected the token; renew it" {
		t.Fatalf("rejected token: %v", err)
	}
}

// Catches JSON HTML-escaping mismatches (literal &, <, > alongside escaped
// quotes/backslashes), URL-encoded secret reflections, truncated trailing
// prefixes in RedactCut, and concurrent Register/Redact data races.
func TestSecretsRedactEscapingAndCut(t *testing.T) {
	const secret = `tok"a\b&c<d>e`

	var noHTMLBuf bytes.Buffer
	enc := json.NewEncoder(&noHTMLBuf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(secret); err != nil {
		t.Fatal(err)
	}
	noHTMLRaw := bytes.TrimSuffix(noHTMLBuf.Bytes(), []byte("\n"))
	jsonNoHTML := string(noHTMLRaw[1 : len(noHTMLRaw)-1])

	htmlRaw, err := json.Marshal(secret)
	if err != nil {
		t.Fatal(err)
	}
	jsonHTML := string(htmlRaw[1 : len(htmlRaw)-1])
	urlEscaped := url.QueryEscape(secret)

	secrets := &Secrets{}
	secrets.Register(secret)

	forms := []struct {
		name string
		form string
		cut  string
	}{
		{name: "raw", form: secret, cut: `tok"a\b&`},
		{name: "json-no-html", form: jsonNoHTML, cut: `tok\"a\\b&c<`},
		{name: "json-html", form: jsonHTML, cut: `tok\"a\\b\u002`},
		{name: "url", form: urlEscaped, cut: `tok%22a%5Cb%26c%3`},
	}

	for _, tc := range forms {
		t.Run("Redact/"+tc.name, func(t *testing.T) {
			got := secrets.Redact("before " + tc.form + " after")
			if got != "before [REDACTED] after" {
				t.Fatalf("Redact(%s) = %q, want %q", tc.name, got, "before [REDACTED] after")
			}
		})
		t.Run("RedactCut/full/"+tc.name, func(t *testing.T) {
			got := secrets.RedactCut("before " + tc.form + " after")
			if got != "before [REDACTED] after" {
				t.Fatalf("RedactCut(full %s) = %q, want %q", tc.name, got, "before [REDACTED] after")
			}
		})
		t.Run("RedactCut/split/"+tc.name, func(t *testing.T) {
			got := secrets.RedactCut("before " + tc.cut)
			if got != "before " {
				t.Fatalf("RedactCut(split %s) = %q, want %q", tc.name, got, "before ")
			}
		})
	}

	// Full secret followed by a split trailing prefix in another encoding.
	combined := secrets.RedactCut("first " + jsonNoHTML + " second " + urlEscaped[:10])
	if combined != "first [REDACTED] second " {
		t.Fatalf("RedactCut(combined) = %q, want %q", combined, "first [REDACTED] second ")
	}

	// Longest variant matches first so shorter prefixes or unescaped forms do not
	// leave trailing escape characters behind.
	ordered := &Secrets{}
	ordered.Register("short")
	ordered.Register("short-extended")
	ordered.Register(`end\`)
	if got := ordered.Redact(`short-extended and end\\`); got != "[REDACTED] and [REDACTED]" {
		t.Fatalf("longest-first redaction = %q", got)
	}

	// Nil and empty registries are safe no-ops.
	var nilSecrets *Secrets
	if nilSecrets.Redact("x") != "x" || nilSecrets.RedactCut("x") != "x" {
		t.Fatal("nil Secrets mutated input")
	}
	empty := &Secrets{}
	if empty.Redact("x") != "x" || empty.RedactCut("x") != "x" {
		t.Fatal("empty Secrets mutated input")
	}

	// Concurrent Register, Redact, and RedactCut must be race-free.
	concurrent := &Secrets{}
	concurrent.Register(secret)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := range 50 {
				if j%10 == 0 {
					concurrent.Register(fmt.Sprintf("rot-%d-%d&<\"\\", i, j))
				}
				if got := concurrent.Redact("hdr " + jsonNoHTML); got != "hdr [REDACTED]" {
					t.Errorf("concurrent Redact = %q", got)
				}
				if got := concurrent.RedactCut("hdr " + urlEscaped[:8]); got != "hdr " {
					t.Errorf("concurrent RedactCut = %q", got)
				}
			}
		}(i)
	}
	wg.Wait()
}

// Catches read-cache misses spawning helpers on every read, concurrent cold
// reads racing instead of coalescing, stale tokens surviving a 401 or TTL
// expiry, and writes (Resolve) reusing a cached credential instead of
// verifying fresh per D17.
func TestCredentialsReadCacheTTLInvalidationAndFreshWrites(t *testing.T) {
	testkit.Isolate(t)
	now := time.Date(2026, 12, 5, 18, 0, 0, 0, time.UTC)
	var clock atomic.Int64
	clock.Store(now.Unix())

	var reject atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reject.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, "ok")
	}))
	defer server.Close()
	parsed, _ := url.Parse(server.URL)

	secrets := &Secrets{}
	resolver := &Credentials{
		Secrets: secrets,
		ReadTTL: 5 * time.Minute,
		now:     func() time.Time { return time.Unix(clock.Load(), 0) },
	}
	client := Client{Host: parsed.Host, Account: "alice", HTTP: server.Client(), Scheduler: NewScheduler(), Secrets: secrets}

	counterFile := filepath.Join(t.TempDir(), "count")
	account := project.AccountConfig{
		Host: "github.com",
		User: "alice",
		Credential: helper(t, fmt.Sprintf(
			"printf 'x' >> %q\nprintf 'cached-token-1\\n'\n", counterFile,
		)),
	}
	var verifies atomic.Int32
	verify := func(_ context.Context, _ Credential) (string, error) {
		verifies.Add(1)
		return "alice", nil
	}
	helperRuns := func() int {
		data, err := os.ReadFile(counterFile)
		if err != nil {
			return 0
		}
		return len(data)
	}

	const primaryScope = "github\x00github.com"
	const otherScope = "github\x00ghe.internal"

	// Concurrent cold reads serialize on Credentials.locks and coalesce onto one helper/verify call.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := resolver.ResolveRead(context.Background(), account, primaryScope, verify)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ResolveRead: %v", err)
		}
	}
	if runs, v := helperRuns(), verifies.Load(); runs != 1 || v != 1 {
		t.Fatalf("cold concurrent reads ran helper=%d verify=%d, want 1/1", runs, v)
	}

	// Subsequent read within TTL hits the cache without running helper or verifier.
	cred, err := resolver.ResolveRead(context.Background(), account, primaryScope, verify)
	if err != nil {
		t.Fatal(err)
	}
	if runs, v := helperRuns(), verifies.Load(); runs != 1 || v != 1 {
		t.Fatalf("warm read ran helper=%d verify=%d, want 1/1", runs, v)
	}

	// Distinct verifier scope does not reuse the cached entry.
	if _, err := resolver.ResolveRead(context.Background(), account, otherScope, verify); err != nil {
		t.Fatal(err)
	}
	if runs, v := helperRuns(), verifies.Load(); runs != 2 || v != 2 {
		t.Fatalf("distinct scope ran helper=%d verify=%d, want 2/2", runs, v)
	}

	// Write path (Resolve) must always resolve and verify fresh per D17.
	if _, err := resolver.Resolve(context.Background(), account, verify); err != nil {
		t.Fatal(err)
	}
	if runs, v := helperRuns(), verifies.Load(); runs != 3 || v != 3 {
		t.Fatalf("fresh Resolve ran helper=%d verify=%d, want 3/3", runs, v)
	}

	// A 401 from Client.Do evicts the cached credential immediately across scopes sharing the token.
	reject.Store(true)
	req, _ := http.NewRequest(http.MethodGet, server.URL, nil)
	if _, err := client.Do(context.Background(), req, cred); err == nil {
		t.Fatal("expected 401 refusal")
	}
	reject.Store(false)
	if _, err := resolver.ResolveRead(context.Background(), account, primaryScope, verify); err != nil {
		t.Fatal(err)
	}
	if runs, v := helperRuns(), verifies.Load(); runs != 4 || v != 4 {
		t.Fatalf("post-401 read did not re-resolve: helper=%d verify=%d, want 4/4", runs, v)
	}

	// Advancing past ReadTTL expires the cached entry.
	clock.Store(now.Add(5 * time.Minute).Unix())
	if _, err := resolver.ResolveRead(context.Background(), account, primaryScope, verify); err != nil {
		t.Fatal(err)
	}
	if runs, v := helperRuns(), verifies.Load(); runs != 5 || v != 5 {
		t.Fatalf("expired read did not re-resolve: helper=%d verify=%d, want 5/5", runs, v)
	}
}
