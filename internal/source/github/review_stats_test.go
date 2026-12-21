package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/changes"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source/remote"
	"github.com/brettinternet/backlog/internal/stats"
)

func newTestGitHubForge(t *testing.T, handler http.HandlerFunc, cachePath string) (*Forge, *httptest.Server) {
	t.Helper()
	t.Setenv("BL_TEST_GH_TOKEN", "secret-gh-token")
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	transport := srv.Client().Transport
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		cp := r.Clone(r.Context())
		cp.URL.Host = u.Host
		return transport.RoundTrip(cp)
	})}
	secrets := &remote.Secrets{}
	secrets.Register("secret-gh-token")
	creds := &remote.Credentials{Secrets: secrets}
	f, err := NewForge(Options{
		ID:          "forge:test",
		Host:        "github.com",
		Repo:        "acme/app",
		Account:     project.AccountConfig{Host: "github.com", User: "bob", Env: "BL_TEST_GH_TOKEN"},
		HTTP:        client,
		Scheduler:   remote.NewScheduler(),
		Credentials: creds,
		Secrets:     secrets,
	}, cachePath)
	if err != nil {
		t.Fatal(err)
	}
	return f, srv
}

func TestForgeReviewStatsFakeGraphQLAndDemandOnly(t *testing.T) {
	now := time.Date(2026, 12, 21, 18, 0, 0, 0, time.UTC)
	w, err := stats.NewWindow(now, 28*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	var statsReqs atomic.Int32
	cachePath := filepath.Join(t.TempDir(), "forge.pulls.json")
	f, _ := newTestGitHubForge(t, func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			rw.Header().Set("X-OAuth-Scopes", "repo")
			fmt.Fprint(rw, `{"login":"bob"}`)
			return
		}
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(body.Query, "{viewer {login}}") {
			fmt.Fprint(rw, `{"data":{"viewer":{"login":"bob"}}}`)
			return
		}
		if strings.Contains(body.Query, "READY_FOR_REVIEW_EVENT") {
			statsReqs.Add(1)
			fmt.Fprint(rw, `{"data":{"repository":{"pullRequests":{
				"pageInfo":{"hasNextPage":false,"endCursor":""},
				"nodes":[
					{
						"number":10,"state":"MERGED","isDraft":false,
						"createdAt":"2026-12-10T00:00:00Z","updatedAt":"2026-12-13T00:00:00Z","mergedAt":"2026-12-13T00:00:00Z",
						"author":{"login":"bob","__typename":"User"},
						"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[
							{"author":{"login":"bob","__typename":"User"},"state":"COMMENTED","submittedAt":"2026-12-12T01:00:00Z","comments":{"totalCount":4}},
							{"author":{"login":"alice","__typename":"User"},"state":"APPROVED","submittedAt":"2026-12-12T06:00:00Z","comments":{"totalCount":2}},
							{"author":{"login":"carol","__typename":"User"},"state":"PENDING","submittedAt":null,"comments":{"totalCount":5}}
						]},
						"comments":{"pageInfo":{"hasNextPage":false},"nodes":[
							{"author":{"login":"bob","__typename":"User"},"createdAt":"2026-12-12T02:00:00Z"},
							{"author":{"login":"alice","__typename":"User"},"createdAt":"2026-12-12T07:00:00Z"}
						]},
						"reviewRequests":{"pageInfo":{"hasNextPage":false},"nodes":[]},
						"timelineItems":{"nodes":[{"createdAt":"2026-12-12T00:00:00Z"}]}
					},
					{
						"number":11,"state":"OPEN","isDraft":false,
						"createdAt":"2026-12-19T18:00:00Z","updatedAt":"2026-12-19T19:00:00Z",
						"author":{"login":"dana","__typename":"User"},
						"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[
							{"author":{"login":"review-bot","__typename":"Bot"},"state":"COMMENTED","submittedAt":"2026-12-19T18:05:00Z","comments":{"totalCount":3}}
						]},
						"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},
						"reviewRequests":{"pageInfo":{"hasNextPage":false},"nodes":[
							{"requestedReviewer":{"__typename":"User","login":"bob"}},
							{"requestedReviewer":{"__typename":"Team","slug":"core-team"}}
						]},
						"timelineItems":{"nodes":[]}
					}
				]
			}}}}`)
			return
		}
		// Ordinary pullRequests list query.
		fmt.Fprint(rw, `{"data":{"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[]}}}}`)
	}, cachePath)

	// Ordinary PullRequests refresh must issue ZERO stats requests (AC4).
	if _, err := f.PullRequests(context.Background()); err != nil {
		t.Fatalf("PullRequests: %v", err)
	}
	if got := statsReqs.Load(); got != 0 {
		t.Fatalf("ordinary PullRequests issued %d stats requests, want 0", got)
	}

	// Demand-gated ReviewStats read.
	data, err := f.ReviewStats(context.Background(), w.Since)
	if err != nil {
		t.Fatalf("ReviewStats: %v", err)
	}
	if got := statsReqs.Load(); got != 1 {
		t.Fatalf("ReviewStats issued %d requests, want 1", got)
	}

	panel := stats.ComputeReviews([]stats.ForgeInput{{
		Name:           f.Name(),
		Viewer:         data.Viewer,
		Stats:          data.Rows,
		StatsSupported: true,
	}}, w, now)
	if panel.Status != stats.StatusOK {
		t.Fatalf("status = %q reason = %q", panel.Status, panel.Reason)
	}
	fg := panel.Forges[0]
	// PR 10: ready Dec 12 00:00, merged Dec 13 00:00 -> 86400s.
	if fg.Merge == nil || fg.Merge.N != 1 || *fg.Merge.P50 != 86400 {
		t.Errorf("merge = %+v, want n=1 p50=86400", fg.Merge)
	}
	// PR 11: open non-draft with only bot review -> still unreviewed (48h = 172800s).
	if fg.Unreviewed == nil || fg.Unreviewed.Count != 1 || *fg.Unreviewed.Oldest != 172800 {
		t.Errorf("unreviewed = %+v, want count=1 oldest=172800", fg.Unreviewed)
	}
	// Reviewers: alice (1 rev, 1 app, 3 comments, 6h=21600s), review-bot (1 rev, bot, 3 comments, 5m=300s),
	// bob (0 rev, me, waiting=1 48h), core-team (0 rev, waiting=1 48h). carol (PENDING) absent.
	if len(fg.Reviewers) != 4 {
		t.Fatalf("reviewers = %+v, want 4", fg.Reviewers)
	}
	byLogin := map[string]stats.ReviewerStats{}
	for _, r := range fg.Reviewers {
		byLogin[r.Login] = r
	}
	if alice := byLogin["alice"]; alice.Reviewed != 1 || alice.Approved != 1 || alice.Comments != 3 || *alice.FirstReview != 21600 {
		t.Errorf("alice = %+v", alice)
	}
	if bot := byLogin["review-bot"]; !bot.Bot || bot.Reviewed != 1 || bot.Comments != 3 || *bot.FirstReview != 300 {
		t.Errorf("review-bot = %+v", bot)
	}
	if bob := byLogin["bob"]; !bob.Me || bob.Reviewed != 0 || bob.Comments != 0 || bob.Waiting == nil || bob.Waiting.Count != 1 {
		t.Errorf("bob = %+v", bob)
	}
	if team := byLogin["core-team"]; team.Waiting == nil || team.Waiting.Count != 1 {
		t.Errorf("core-team = %+v", team)
	}
	if _, hasCarol := byLogin["carol"]; hasCarol {
		t.Error("carol with PENDING review should be ignored")
	}
	// Authors: bob (opened=1, merged=1, merge=86400s, me=true), dana (opened=1, merged=0).
	if len(fg.Authors) != 2 {
		t.Fatalf("authors = %+v, want 2", fg.Authors)
	}
	if fg.Authors[0].Login != "bob" || !fg.Authors[0].Me || fg.Authors[0].Opened != 1 || fg.Authors[0].Merged != 1 || *fg.Authors[0].Merge != 86400 {
		t.Errorf("author[0] = %+v", fg.Authors[0])
	}
	if fg.Authors[1].Login != "dana" || fg.Authors[1].Opened != 1 || fg.Authors[1].Merged != 0 || fg.Authors[1].Merge != nil {
		t.Errorf("author[1] = %+v", fg.Authors[1])
	}
}

func TestForgeReviewStatsIncrementalResumeLowQuotaAndStale(t *testing.T) {
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	since := base.Add(-14 * 24 * time.Hour)

	var mu sync.Mutex
	mode := "low-quota" // low-quota -> resume -> incremental -> fail
	var queries []string

	cachePath := filepath.Join(t.TempDir(), "forge.pulls.json")
	f, _ := newTestGitHubForge(t, func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			rw.Header().Set("X-OAuth-Scopes", "repo")
			fmt.Fprint(rw, `{"login":"bob"}`)
			return
		}
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.Contains(body.Query, "{viewer {login}}") {
			fmt.Fprint(rw, `{"data":{"viewer":{"login":"bob"}}}`)
			return
		}
		after, _ := body.Variables["after"].(string)
		first, _ := body.Variables["first"].(float64)

		mu.Lock()
		curMode := mode
		queries = append(queries, fmt.Sprintf("%s:after=%s:first=%.0f", curMode, after, first))
		mu.Unlock()

		switch curMode {
		case "low-quota":
			// Return page 1 with low quota header -> must stop immediately and save resume cursor c1.
			rw.Header().Set("X-RateLimit-Limit", "5000")
			rw.Header().Set("X-RateLimit-Remaining", "400")
			fmt.Fprintf(rw, `{"data":{"repository":{"pullRequests":{
				"pageInfo":{"hasNextPage":true,"endCursor":"c1"},
				"nodes":[{"number":100,"state":"MERGED","createdAt":"%s","updatedAt":"%s","mergedAt":"%s","author":{"login":"alice","__typename":"User"},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewRequests":{"pageInfo":{"hasNextPage":false},"nodes":[]},"timelineItems":{"nodes":[]}}]
			}}}}`, base.Add(-2*time.Hour).Format(time.RFC3339), base.Format(time.RFC3339), base.Format(time.RFC3339))
		case "resume":
			// First call is head pass (after=="") stopping at prev.Cursor, second call resumes at after=="c1".
			if after == "" {
				// Simulate 502 at full page size to verify page-halving recovery!
				if first >= reviewStatsPage {
					rw.WriteHeader(502)
					return
				}
				fmt.Fprintf(rw, `{"data":{"repository":{"pullRequests":{
					"pageInfo":{"hasNextPage":true,"endCursor":"c1"},
					"nodes":[{"number":100,"state":"MERGED","createdAt":"%s","updatedAt":"%s","mergedAt":"%s","author":{"login":"alice","__typename":"User"},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewRequests":{"pageInfo":{"hasNextPage":false},"nodes":[]},"timelineItems":{"nodes":[]}},
					         {"number":99,"state":"MERGED","createdAt":"%s","updatedAt":"%s","mergedAt":"%s","author":{"login":"alice","__typename":"User"},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewRequests":{"pageInfo":{"hasNextPage":false},"nodes":[]},"timelineItems":{"nodes":[]}}]
				}}}}`,
					base.Add(-2*time.Hour).Format(time.RFC3339), base.Format(time.RFC3339), base.Format(time.RFC3339),
					base.Add(-26*time.Hour).Format(time.RFC3339), base.Add(-24*time.Hour).Format(time.RFC3339), base.Add(-24*time.Hour).Format(time.RFC3339))
				return
			}
			if after == "c1" {
				fmt.Fprintf(rw, `{"data":{"repository":{"pullRequests":{
					"pageInfo":{"hasNextPage":false,"endCursor":""},
					"nodes":[{"number":98,"state":"MERGED","createdAt":"%s","updatedAt":"%s","mergedAt":"%s","author":{"login":"dana","__typename":"User"},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewRequests":{"pageInfo":{"hasNextPage":false},"nodes":[]},"timelineItems":{"nodes":[]}}]
				}}}}`, base.Add(-50*time.Hour).Format(time.RFC3339), base.Add(-48*time.Hour).Format(time.RFC3339), base.Add(-48*time.Hour).Format(time.RFC3339))
				return
			}
		case "incremental":
			// Only PR 101 is newer than prev.Cursor; PR 100 stops the scan.
			fmt.Fprintf(rw, `{"data":{"repository":{"pullRequests":{
				"pageInfo":{"hasNextPage":true,"endCursor":"c_unused"},
				"nodes":[
					{"number":101,"state":"OPEN","createdAt":"%s","updatedAt":"%s","author":{"login":"bob","__typename":"User"},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewRequests":{"pageInfo":{"hasNextPage":false},"nodes":[]},"timelineItems":{"nodes":[]}},
					{"number":99,"state":"MERGED","createdAt":"%s","updatedAt":"%s","mergedAt":"%s","author":{"login":"alice","__typename":"User"},"reviews":{"pageInfo":{"hasNextPage":false},"nodes":[]},"comments":{"pageInfo":{"hasNextPage":false},"nodes":[]},"reviewRequests":{"pageInfo":{"hasNextPage":false},"nodes":[]},"timelineItems":{"nodes":[]}}
				]
			}}}}`,
				base.Add(time.Hour).Format(time.RFC3339), base.Add(time.Hour).Format(time.RFC3339),
				base.Add(-26*time.Hour).Format(time.RFC3339), base.Add(-24*time.Hour).Format(time.RFC3339), base.Add(-24*time.Hour).Format(time.RFC3339))
		case "fail":
			rw.WriteHeader(500)
		}
	}, cachePath)

	// 1. Low-quota stop -> partial with resume cursor saved.
	d1, err := f.ReviewStats(context.Background(), since)
	var partial *changes.PartialReviewStats
	if !errors.As(err, &partial) || !partial.LowQuota {
		t.Fatalf("step 1 err = %v, want PartialReviewStats{LowQuota:true}", err)
	}
	if d1.Progress.Resume != "c1" || len(d1.Rows) != 1 {
		t.Fatalf("step 1 data = %+v", d1)
	}

	// 2. Resume after interrupted backfill (with 502 page-halving on head pass).
	mu.Lock()
	mode = "resume"
	mu.Unlock()
	d2, err := f.ReviewStats(context.Background(), since)
	if err != nil {
		t.Fatalf("step 2 resume err = %v", err)
	}
	if d2.Progress.Resume != "" || len(d2.Rows) != 2 || d2.Rows[98].Author != "dana" {
		t.Fatalf("step 2 data = %+v, want resumed PR 98 and cleared Resume", d2)
	}

	// 3. Incremental refresh reads only newer PR 101 and stops at PR 99 (< Cursor).
	mu.Lock()
	mode = "incremental"
	mu.Unlock()
	d3, err := f.ReviewStats(context.Background(), since)
	if err != nil {
		t.Fatalf("step 3 incremental err = %v", err)
	}
	if len(d3.Rows) != 3 || d3.Rows[101].Author != "bob" {
		t.Fatalf("step 3 data = %+v, want 3 rows including PR 101", d3)
	}

	// 4. Failed refresh keeps cached rows and returns error -> panel renders stale.
	mu.Lock()
	mode = "fail"
	mu.Unlock()
	d4, err := f.ReviewStats(context.Background(), since)
	if err == nil {
		t.Fatal("step 4 expected error on 500")
	}
	if len(d4.Rows) != 3 {
		t.Fatalf("step 4 cached rows = %d, want 3 preserved", len(d4.Rows))
	}
}

func TestReviewStatsSingleFlightHelper(t *testing.T) {
	pullsPath := os.Getenv("BL_TEST_SINGLEFLIGHT_CACHE")
	if pullsPath == "" {
		return
	}
	marker := os.Getenv("BL_TEST_SINGLEFLIGHT_MARKER")
	since := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	_, err := changes.RefreshReviewStats(context.Background(), pullsPath, "acme/app", "bob", since, 0, nil,
		func(prev changes.ReviewStatsProgress, target time.Time) ([]changes.ReviewStatsRow, changes.ReviewStatsProgress, bool, error) {
			if marker != "" {
				_ = os.WriteFile(marker, []byte("fetched"), 0o600)
			}
			time.Sleep(150 * time.Millisecond)
			now := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
			return []changes.ReviewStatsRow{{Number: 1, State: changes.StateOpen, Created: now, Updated: now}},
				changes.ReviewStatsProgress{Cursor: now, CoveredSince: target}, false, nil
		})
	if err != nil {
		t.Fatal(err)
	}
}

func TestReviewStatsSingleFlightAcrossProcesses(t *testing.T) {
	dir := t.TempDir()
	pullsPath := filepath.Join(dir, "forge.pulls.json")
	marker1 := filepath.Join(dir, "m1")
	marker2 := filepath.Join(dir, "m2")

	runHelper := func(marker string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestReviewStatsSingleFlightHelper$")
		cmd.Env = append(os.Environ(),
			"BL_TEST_SINGLEFLIGHT_CACHE="+pullsPath,
			"BL_TEST_SINGLEFLIGHT_MARKER="+marker,
		)
		return cmd
	}

	c1 := runHelper(marker1)
	if err := c1.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait until process 1 has entered fetch (holding the file lock), then start process 2.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(marker1); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = c1.Process.Kill()
			t.Fatal("process 1 did not enter fetch in time")
		}
		time.Sleep(10 * time.Millisecond)
	}

	c2 := runHelper(marker2)
	if err := c2.Start(); err != nil {
		t.Fatal(err)
	}
	if err := c1.Wait(); err != nil {
		t.Fatalf("process 1 failed: %v", err)
	}
	if err := c2.Wait(); err != nil {
		t.Fatalf("process 2 failed: %v", err)
	}
	if _, err := os.Stat(marker2); err == nil {
		t.Fatal("process 2 issued a second fetch instead of coalescing on process 1's lock")
	}
}
