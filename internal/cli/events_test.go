package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/brettinternet/backlog/internal/cli"
	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/hooks"
	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
)

func readEvents(t *testing.T, root string) []hooks.Event {
	t.Helper()
	code, out, stderr := writeRun(root, "", "events")
	if code != 0 || stderr != "" {
		t.Fatalf("events: %d %s %s", code, out, stderr)
	}
	var response struct {
		Data struct {
			Events []hooks.Event `json:"events"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &response); err != nil {
		t.Fatal(err)
	}
	return response.Data.Events
}
func eventConfig(t *testing.T, root string) project.Config {
	t.Helper()
	paths, err := project.UserPaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := project.Resolve(paths, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
func eventItem(t *testing.T, root, id, fields string) {
	t.Helper()
	put(t, filepath.Join(root, "items", id+".md"), fmt.Sprintf("---\nid: %s\ntitle: Item %s\nstatus: todo\ncreated: 2026-10-21T00:00:00Z\nupdated: 2026-10-21T00:00:00Z\n%s---\n", id, id, fields))
}

// Catches missing reverse-graph readiness events (including a container), and
// events incorrectly emitted by a claim-only refresh or unchanged load.
func TestEventReadiness(t *testing.T) {
	root := writeFixture(t)
	eventItem(t, root, "BL-1", "")
	eventItem(t, root, "BL-2", "blocked_by: [BL-1]\n")
	eventItem(t, root, "BL-3", "blocked_by: [BL-2]\n")
	eventItem(t, root, "BL-4", "")
	eventItem(t, root, "BL-5", "parent: BL-4\n")
	cfg := eventConfig(t, root)
	readEvents(t, root)
	writeOK(t, root, "", "done", "1")
	events := readEvents(t, root)
	ready := map[string]hooks.Change{}
	for _, e := range events {
		if e.Type == "item.readiness" {
			ready[e.Ref] = e.Changes["readiness"]
		}
	}
	if len(ready) != 2 || ready["tasks:BL-2"].From != "blocked" || ready["tasks:BL-2"].To != "ready" || ready["tasks:BL-1"].To != "ineligible" {
		t.Fatalf("wrong transitions: %+v", ready)
	}
	before := len(events)
	store, err := engine.OpenProjectStore(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	store.Refresh()
	store.Close()
	if got := len(readEvents(t, root)); got != before {
		t.Fatalf("unchanged refresh appended %d events", got-before)
	}
	writeOK(t, root, "", "done", "5")
	ready = map[string]hooks.Change{}
	for _, e := range readEvents(t, root)[before:] {
		if e.Type == "item.readiness" {
			ready[e.Ref] = e.Changes["readiness"]
		}
	}
	if ready["tasks:BL-4"].From != "ineligible" || ready["tasks:BL-4"].To != "ready" {
		t.Fatalf("container readiness omitted: %+v", ready)
	}
	eventItem(t, root, "BL-6", "blocked_by: [BL-12]\n")
	eventItem(t, root, "BL-7", "parent: BL-4\n")
	eventItem(t, root, "BL-8", "")
	before = len(readEvents(t, root))
	writeOK(t, root, "", "done", "12")
	writeOK(t, root, "", "set", "7", "parent=8")
	ready = map[string]hooks.Change{}
	for _, e := range readEvents(t, root)[before:] {
		if e.Type == "item.readiness" {
			ready[e.Ref] = e.Changes["readiness"]
		}
	}
	if ready["tasks:BL-6"].To != "ready" || ready["tasks:BL-4"].To != "ready" || ready["tasks:BL-8"].To != "ineligible" {
		t.Fatalf("padded blocker or moved-child transition omitted: %+v", ready)
	}
}

// Catches depth-resetting automation subprocesses and a malformed depth
// causing a durable write before event validation refuses the command.
func TestEventCause(t *testing.T) {
	root := writeFixture(t)
	path := filepath.Join(root, "items/BL-012.md")
	before := get(t, path)
	t.Setenv("BL_EVENT_ID", "01K8JHW1J00000000000000000")
	t.Setenv("BL_EVENT_ORIGIN", "hook")
	t.Setenv("BL_HOOK_DEPTH", "-2")
	code, output, _ := writeRun(root, "", "note", "12", "Causal note")
	if code != 5 || get(t, path) != before {
		t.Fatalf("invalid depth wrote an item: %d %s", code, output)
	}
	t.Setenv("BL_HOOK_DEPTH", "2")
	writeOK(t, root, "", "note", "12", "Causal note")
	events := readEvents(t, root)
	if len(events) != 1 || events[0].Origin != "hook" || events[0].Depth != 3 || events[0].Cause == nil || *events[0].Cause != "01K8JHW1J00000000000000000" {
		t.Fatalf("lost causal context: %+v", events)
	}
}

// Catches false deletion events and valid mutations being refused merely
// because an unrelated file cannot currently be parsed.
func TestEventPartialCoverage(t *testing.T) {
	root := writeFixture(t)
	eventItem(t, root, "BL-1", "")
	readEvents(t, root)
	put(t, filepath.Join(root, "items/BL-1.md"), "---\nid: [broken\n")
	writeOK(t, root, "", "note", "12", "A valid note")
	cfg := eventConfig(t, root)
	events, err := hooks.New(cfg.Paths.StateDir, cfg.Project.ID).Read(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Type != "item.updated" || events[0].Ref != "tasks:BL-012" {
		t.Fatalf("partial coverage changed unrelated items: %+v", events)
	}
	eventItem(t, root, "BL-1", "")
	if got := readEvents(t, root); len(got) != 1 {
		t.Fatalf("duplicate after coverage recovered: %+v", got)
	}
}

// Catches a copy of backlog.yaml in another directory sharing the project's
// event log and recording every difference between the two directories as
// item deletions and creations, and a run in the other root swallowing a
// change made in this root since its last run.
func TestEventForeignRootRebaselines(t *testing.T) {
	root := writeFixture(t)
	config := "project: {id: shared}\n" + get(t, filepath.Join(root, "backlog.yaml"))
	put(t, filepath.Join(root, "backlog.yaml"), config)
	readEvents(t, root)
	eventItem(t, root, "BL-020", "")
	copied := t.TempDir()
	for _, dir := range []string{".git", "items"} {
		if err := os.MkdirAll(filepath.Join(copied, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put(t, filepath.Join(copied, ".git/config"), "[core]\n bare = false\n")
	put(t, filepath.Join(copied, "backlog.yaml"), config)
	readEvents(t, copied)
	readEvents(t, root)
	writeOK(t, root, "", "note", "12", "After the copy")
	events := readEvents(t, root)
	if len(events) != 2 || events[0].Type != "item.created" || events[0].Ref != "tasks:BL-020" || events[1].Type != "item.updated" || events[1].Ref != "tasks:BL-012" {
		t.Fatalf("foreign root emitted transitions: %+v", events)
	}
}

// Catches independent observers consuming the cached transition before its
// events have been appended. Two engine stores are the TUI observation path.
func TestEventThreeObservers(t *testing.T) {
	measure := os.Getenv("BL_BENCH_EVENTS") == "1"
	root := writeFixture(t)
	eventItem(t, root, "BL-1", "")
	eventItem(t, root, "BL-2", "blocked_by: [BL-1]\n")
	readEvents(t, root)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	type child struct {
		cmd    *exec.Cmd
		in     io.WriteCloser
		out    *bufio.Reader
		stderr bytes.Buffer
	}
	children := make([]*child, 3)
	for n := range children {
		c := &child{}
		c.cmd = exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEventObserverProcess$")
		mode := "store"
		if n == 2 {
			mode = "follow"
		}
		c.cmd.Env = append(os.Environ(), "BL_EVENT_TEST_ROOT="+root, "BL_EVENT_TEST_MODE="+mode)
		var err error
		c.in, err = c.cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := c.cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		c.out = bufio.NewReader(stdout)
		c.cmd.Stderr = &c.stderr
		if err = c.cmd.Start(); err != nil {
			t.Fatal(err)
		}
		children[n] = c
		t.Cleanup(func() {
			c.in.Close()
			if c.cmd.ProcessState == nil {
				c.cmd.Process.Kill()
				c.cmd.Wait()
			}
		})
		for {
			line, err := c.out.ReadString('\n')
			if err != nil {
				t.Fatalf("observer startup: %v %s", err, c.stderr.String())
			}
			if strings.TrimSpace(line) == "ready" {
				break
			}
		}
	}
	started := time.Now()
	path := filepath.Join(root, "items/BL-1.md")
	text := get(t, path)
	put(t, path, strings.Replace(text, "status: todo", "status: done", 1))
	for _, c := range children {
		if _, err := c.in.Write([]byte("x")); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range children {
		if err := c.cmd.Wait(); err != nil {
			t.Fatalf("observer: %v %s", err, c.stderr.String())
		}
	}
	if measure {
		t.Logf("three-observer external edit delivered within %s", time.Since(started))
	}
	events := readEvents(t, root)
	counts := map[string]int{}
	for _, e := range events {
		counts[e.Type+" "+e.Ref]++
		if e.Origin != "sync" {
			t.Fatalf("external edit origin: %s", e.Origin)
		}
	}
	if len(events) != 3 || counts["item.updated tasks:BL-1"] != 1 || counts["item.readiness tasks:BL-1"] != 1 || counts["item.readiness tasks:BL-2"] != 1 {
		t.Fatalf("duplicate or missing events: %+v", events)
	}
}
func TestEventObserverProcess(t *testing.T) {
	root := os.Getenv("BL_EVENT_TEST_ROOT")
	if root == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cfg := eventConfig(t, root)
	if os.Getenv("BL_EVENT_TEST_MODE") == "store" {
		store, err := engine.OpenProjectStore(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		snapshots, unsubscribe := store.Subscribe()
		defer unsubscribe()
		for {
			select {
			case s := <-snapshots:
				if s.Len() == 3 {
					goto loaded
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	loaded:
		fmt.Println("ready")
		if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		store.Refresh()
		for {
			select {
			case s := <-snapshots:
				if item, _, ok := s.Get(model.Ref{Source: "tasks", ID: "BL-1"}); ok && item.Status == "done" {
					return
				}
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		}
	} else {
		reader, writer := io.Pipe()
		done := make(chan int, 1)
		go func() {
			done <- cli.Run(ctx, []string{"bl", "-C", root, "events", "--follow", "--json"}, cli.BuildInfo{}, strings.NewReader(""), writer, os.Stderr)
			writer.Close()
		}()
		fmt.Println("ready")
		if _, err := io.ReadFull(os.Stdin, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		scanner := bufio.NewScanner(reader)
		for scanner.Scan() {
			if strings.Contains(scanner.Text(), "item.readiness") {
				cancel()
				reader.Close()
				if code := <-done; code != 0 {
					t.Fatalf("follow exit %d", code)
				}
				return
			}
		}
		t.Fatalf("follower ended: %v", scanner.Err())
	}
}

// Catches broken duration/timestamp/date parsing, wrong exit codes for invalid
// --since values, and duplicated or missed events in bl events --follow --since.
func TestEventsSinceAndFollow(t *testing.T) {
	root := writeFixture(t)
	readEvents(t, root) // establish baseline
	cfg := eventConfig(t, root)
	log := hooks.New(cfg.Paths.StateDir, cfg.Project.ID)
	if err := os.MkdirAll(log.Dir, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	oldTime := now.Add(-48 * time.Hour)
	midTime := now.Add(-2 * time.Hour)
	recentTime := now.Add(-5 * time.Minute)
	fixtures := []hooks.Event{
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000001", Type: "item.updated", Time: oldTime, Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-012", Origin: "cli", Versions: []string{"old"}},
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000002", Type: "item.updated", Time: midTime, Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-012", Origin: "cli", Versions: []string{"mid"}},
		{SchemaVersion: 1, ID: "01K8JHW1J00000000000000003", Type: "item.updated", Time: recentTime, Project: cfg.Project.ID, Source: "tasks", Ref: "tasks:BL-012", Origin: "cli", Versions: []string{"recent"}},
	}
	var buf bytes.Buffer
	for _, e := range fixtures {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(log.Dir, "current.jsonl"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	readSince := func(since string) []hooks.Event {
		t.Helper()
		code, out, stderr := writeRun(root, "", "events", "--since", since)
		if code != 0 || stderr != "" {
			t.Fatalf("events --since %q: %d %s %s", since, code, out, stderr)
		}
		var response struct {
			Data struct {
				Events []hooks.Event `json:"events"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(out), &response); err != nil {
			t.Fatal(err)
		}
		return response.Data.Events
	}

	if got := readSince("30m"); len(got) != 1 || got[0].ID != fixtures[2].ID {
		t.Fatalf("--since 30m = %+v, want [recent]", got)
	}
	if got := readSince("12h"); len(got) != 2 || got[0].ID != fixtures[1].ID || got[1].ID != fixtures[2].ID {
		t.Fatalf("--since 12h = %+v, want [mid, recent]", got)
	}
	if got := readSince("7d"); len(got) != 3 {
		t.Fatalf("--since 7d = %d events, want 3", len(got))
	}
	if got := readSince("2w"); len(got) != 3 {
		t.Fatalf("--since 2w = %d events, want 3", len(got))
	}
	if got := readSince(midTime.Format(time.RFC3339)); len(got) != 2 || got[0].ID != fixtures[1].ID || got[1].ID != fixtures[2].ID {
		t.Fatalf("--since RFC3339 = %+v, want [mid, recent]", got)
	}
	today := time.Now().Format(time.DateOnly)
	todayStart, _ := time.ParseInLocation(time.DateOnly, today, time.Local)
	wantToday := 0
	for _, e := range fixtures {
		if !e.Time.Before(todayStart) {
			wantToday++
		}
	}
	if got := readSince(today); len(got) != wantToday {
		t.Fatalf("--since %s = %d events, want %d", today, len(got), wantToday)
	}

	// Exclusive cursor ID and unknown cursor still work as before.
	if got := readSince(fixtures[1].ID); len(got) != 1 || got[0].ID != fixtures[2].ID {
		t.Fatalf("--since cursor = %+v, want [recent]", got)
	}
	if code, out, _ := writeRun(root, "", "events", "--since", "01ZZZZZZZZZZZZZZZZZZZZZZZZ"); code != 3 || !strings.Contains(out, `"reason":"not-found"`) {
		t.Fatalf("--since unknown = %d %s, want exit 3 not-found", code, out)
	}

	// Malformed or non-positive durations/dates refuse with usage (exit 2).
	for _, invalid := range []string{"0h", "-1h", "2026-02-30", "2026-12-05T25:00:00Z"} {
		code, out, _ := writeRun(root, "", "events", "--since", invalid)
		if code != 2 || !strings.Contains(out, `"reason":"usage"`) {
			t.Fatalf("--since %q = %d %s, want exit 2 usage", invalid, code, out)
		}
	}

	// --follow --since emits matching historical events once and streams newly
	// appended events without duplicates or missed events.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reader, writer := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- cli.Run(ctx, []string{"bl", "-C", root, "events", "--follow", "--json", "--since", "12h"}, cli.BuildInfo{}, strings.NewReader(""), writer, io.Discard)
		writer.Close()
	}()
	scanner := bufio.NewScanner(reader)
	readOne := func() hooks.Event {
		t.Helper()
		if !scanner.Scan() {
			t.Fatalf("follow ended early: %v", scanner.Err())
		}
		var env struct {
			Data struct {
				Event hooks.Event `json:"event"`
			} `json:"data"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &env); err != nil {
			t.Fatalf("unmarshal follow line %q: %v", scanner.Text(), err)
		}
		return env.Data.Event
	}

	// First two events are the historical matches (mid, recent) in log order.
	first := readOne()
	second := readOne()
	if first.ID != fixtures[1].ID || second.ID != fixtures[2].ID {
		t.Fatalf("historical follow = [%s, %s], want [%s, %s]", first.ID, second.ID, fixtures[1].ID, fixtures[2].ID)
	}

	// Append a new live mutation while follower is running.
	writeOK(t, root, "", "note", "12", "Live follow note")
	third := readOne()
	if third.ID <= second.ID || third.Type != "item.updated" || third.Ref != "tasks:BL-012" {
		t.Fatalf("live follow event = %+v, want new item.updated after %s", third, second.ID)
	}

	// Append a second live mutation to confirm cursor advanced past third without duplicates.
	writeOK(t, root, "", "note", "12", "Second live follow note")
	fourth := readOne()
	if fourth.ID <= third.ID || fourth.Type != "item.updated" {
		t.Fatalf("second live follow event = %+v, want new item.updated after %s", fourth, third.ID)
	}

	cancel()
	reader.Close()
	if code := <-done; code != 0 {
		t.Fatalf("follow exit = %d, want 0", code)
	}

	// Replacing evidence on an already checked entry appends one event matching
	// changed:criteria carrying the entry before and after, and following from
	// the last event ID repeats and loses nothing.
	decodeCriteria := func(raw any) []model.Criterion {
		t.Helper()
		b, err := json.Marshal(raw)
		if err != nil {
			t.Fatal(err)
		}
		var list []model.Criterion
		if err := json.Unmarshal(b, &list); err != nil {
			t.Fatal(err)
		}
		return list
	}
	assertEvidenceChange := func(ev hooks.Event, wantFrom, wantTo string) {
		t.Helper()
		ch, ok := ev.Changes["criteria"]
		if !ok {
			t.Fatalf("event %s missing changes.criteria: %+v", ev.ID, ev.Changes)
		}
		from := decodeCriteria(ch.From)
		to := decodeCriteria(ch.To)
		if len(from) < 2 || len(to) < 2 || !from[1].Checked || !to[1].Checked || from[1].Evidence != wantFrom || to[1].Evidence != wantTo {
			t.Fatalf("criteria change = from:%+v to:%+v, want entry 2 checked %q -> %q", from, to, wantFrom, wantTo)
		}
	}

	cursor := fourth.ID
	writeOK(t, root, "", "ac", "12", "check", "2", "--evidence", "new proof")
	code, out, stderr := writeRun(root, "", "events", "--since", cursor, "changed:criteria")
	if code != 0 || stderr != "" {
		t.Fatalf("events changed:criteria: %d %s %s", code, out, stderr)
	}
	var critResp struct {
		Data struct {
			Events []hooks.Event `json:"events"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &critResp); err != nil {
		t.Fatal(err)
	}
	if len(critResp.Data.Events) != 1 {
		t.Fatalf("replacing evidence appended %d changed:criteria events, want 1: %+v", len(critResp.Data.Events), critResp.Data.Events)
	}
	assertEvidenceChange(critResp.Data.Events[0], "old proof", "new proof")

	followFrom := func(sinceID string) (context.CancelFunc, func() hooks.Event, func()) {
		t.Helper()
		fctx, fcancel := context.WithTimeout(context.Background(), 10*time.Second)
		r, w := io.Pipe()
		fdone := make(chan int, 1)
		go func() {
			fdone <- cli.Run(fctx, []string{"bl", "-C", root, "events", "--follow", "--json", "--since", sinceID, "changed:criteria,dod,status"}, cli.BuildInfo{}, strings.NewReader(""), w, io.Discard)
			w.Close()
		}()
		sc := bufio.NewScanner(r)
		next := func() hooks.Event {
			t.Helper()
			if !sc.Scan() {
				t.Fatalf("follow(%s) ended early: %v", sinceID, sc.Err())
			}
			var env struct {
				Data struct {
					Event hooks.Event `json:"event"`
				} `json:"data"`
			}
			if err := json.Unmarshal(sc.Bytes(), &env); err != nil {
				t.Fatalf("unmarshal follow line %q: %v", sc.Text(), err)
			}
			return env.Data.Event
		}
		stop := func() {
			fcancel()
			r.Close()
			if code := <-fdone; code != 0 {
				t.Fatalf("follow(%s) exit = %d, want 0", sinceID, code)
			}
		}
		return fcancel, next, stop
	}

	_, nextWatch, stopWatch := followFrom(cursor)
	ev1 := nextWatch()
	if ev1.ID != critResp.Data.Events[0].ID {
		t.Fatalf("follow ev1 = %s, want %s", ev1.ID, critResp.Data.Events[0].ID)
	}
	assertEvidenceChange(ev1, "old proof", "new proof")

	writeOK(t, root, "", "ac", "12", "check", "2", "--evidence", "verified proof")
	ev2 := nextWatch()
	if ev2.ID <= ev1.ID {
		t.Fatalf("follow ev2 = %s, want > %s", ev2.ID, ev1.ID)
	}
	assertEvidenceChange(ev2, "new proof", "verified proof")
	stopWatch()

	// Resume from the last event ID: neither ev1 nor ev2 repeats, and the next
	// matching event is delivered without loss.
	_, nextResumed, stopResumed := followFrom(ev2.ID)
	writeOK(t, root, "", "done", "12")
	ev3 := nextResumed()
	if ev3.ID <= ev2.ID || ev3.Type != "item.updated" {
		t.Fatalf("resumed follow ev3 = %+v, want item.updated after %s", ev3, ev2.ID)
	}
	if statusChange, ok := ev3.Changes["status"]; !ok || statusChange.To != "done" {
		t.Fatalf("resumed follow ev3 missing status->done: %+v", ev3.Changes)
	}
	stopResumed()
}
