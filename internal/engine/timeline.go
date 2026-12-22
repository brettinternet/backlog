package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source/backlogmd"
	"github.com/brettinternet/backlog/internal/source/native"
	"github.com/brettinternet/backlog/internal/stats"
)

const (
	// StatsTimelineLoadingReason is reported while the first Git timeline read
	// runs asynchronously on the TUI stats worker.
	StatsTimelineLoadingReason = "reading git timeline"

	defaultTimelineMaxAge     = 365 * 24 * time.Hour
	defaultTimelineMaxCommits = 20000
	defaultTimelineDeadline   = 30 * time.Second
)

var errTimelineBound = errors.New("timeline bound reached")

type timelineOptions struct {
	now        time.Time
	maxAge     time.Duration
	maxCommits int
	deadline   time.Duration
	stream     func(ctx context.Context, dir string, consume func(io.Reader) error, args ...string) error
	streamIO   func(ctx context.Context, dir string, run func(stdin io.WriteCloser, stdout io.Reader) error, args ...string) error
}

func (o timelineOptions) withDefaults() timelineOptions {
	if o.now.IsZero() {
		o.now = time.Now()
	}
	if o.maxAge <= 0 {
		o.maxAge = defaultTimelineMaxAge
	}
	if o.maxCommits <= 0 {
		o.maxCommits = defaultTimelineMaxCommits
	}
	if o.deadline <= 0 {
		o.deadline = defaultTimelineDeadline
	}
	if o.stream == nil {
		o.stream = git.Stream
	}
	if o.streamIO == nil {
		o.streamIO = git.StreamIO
	}
	return o
}

type timelineChange struct {
	relPath string
	oldOID  string
	oid     string
}

type timelineCommit struct {
	hash       string
	authorTime time.Time
	changes    []timelineChange
}

type parsedTimelineBlob struct {
	id      string
	status  string
	updated time.Time
}

// loadProjectTimelines synchronously loads (or refreshes from Git) the status
// timelines for every source in cfg.
func loadProjectTimelines(ctx context.Context, cfg project.Config, opts timelineOptions) map[string]stats.SourceTimeline {
	opts = opts.withDefaults()
	out := make(map[string]stats.SourceTimeline, len(cfg.Sources))
	for _, c := range cfg.Sources {
		if ctx.Err() != nil {
			out[c.ID] = stats.SourceTimeline{Partial: true, Reason: "cancelled"}
			continue
		}
		out[c.ID] = loadSourceTimeline(ctx, cfg, c, opts)
	}
	return out
}

// readCachedProjectTimelines reads already-cached timelines without starting
// Git. needsRefresh is true when any Git-backed source lacks a cache entry for
// the current HEAD.
func readCachedProjectTimelines(cfg project.Config) (timelines map[string]stats.SourceTimeline, needsRefresh bool) {
	timelines = make(map[string]stats.SourceTimeline, len(cfg.Sources))
	head := ""
	if cfg.Discovery.GitDir != "" {
		head = git.Head(cfg.Discovery)
	}
	for _, c := range cfg.Sources {
		if c.Type != "native" && c.Type != "backlog-md" {
			timelines[c.ID] = stats.SourceTimeline{Full: false}
			continue
		}
		if cfg.Discovery.GitDir == "" || head == "" {
			timelines[c.ID] = stats.SourceTimeline{Full: false, Partial: true, Reason: "no git history"}
			continue
		}
		sourceDir, _, ok := resolveTimelineSourceDir(cfg, c)
		if !ok {
			timelines[c.ID] = stats.SourceTimeline{Full: false, Partial: true, Reason: "source outside git repository"}
			continue
		}
		store := cache.NewTimeline(cfg.Paths.CacheDir, cfg.Project.ID, c.ID, sourceDir)
		if cached, hit := store.Read(); hit {
			st := toStatsTimeline(cached)
			if cached.Head != head {
				needsRefresh = true
				st.Partial = true
				st.Reason = StatsTimelineLoadingReason
			}
			timelines[c.ID] = st
			continue
		}
		needsRefresh = true
		timelines[c.ID] = stats.SourceTimeline{
			Full:    true,
			Partial: true,
			Reason:  StatsTimelineLoadingReason,
		}
	}
	return timelines, needsRefresh
}

func resolveTimelineSourceDir(cfg project.Config, c project.SourceConfig) (sourceDir, repoRel string, ok bool) {
	raw := c.Path
	if !filepath.IsAbs(raw) {
		raw = filepath.Join(cfg.Discovery.ControlRoot, raw)
	}
	sourceDir = filepath.Clean(raw)
	if c.Type == "backlog-md" {
		resolved, err := backlogmd.ResolveRoot(sourceDir)
		if err != nil {
			return "", "", false
		}
		sourceDir = filepath.Clean(resolved)
	}
	root := filepath.Clean(cfg.Discovery.ControlRoot)
	rel, err := filepath.Rel(root, sourceDir)
	if err != nil || strings.HasPrefix(rel, "..") {
		// Retry after resolving symlinks (e.g. /var -> /private/var on macOS).
		if rRoot, e1 := filepath.EvalSymlinks(root); e1 == nil {
			if rSrc, e2 := filepath.EvalSymlinks(sourceDir); e2 == nil {
				if rRel, e3 := filepath.Rel(rRoot, rSrc); e3 == nil && !strings.HasPrefix(rRel, "..") {
					rel = rRel
					err = nil
				}
			}
		}
	}
	if err != nil || strings.HasPrefix(rel, "..") {
		return "", "", false
	}
	return sourceDir, filepath.ToSlash(rel), true
}

func loadSourceTimeline(ctx context.Context, cfg project.Config, c project.SourceConfig, opts timelineOptions) stats.SourceTimeline {
	opts = opts.withDefaults()
	if c.Type != "native" && c.Type != "backlog-md" {
		return stats.SourceTimeline{Full: false}
	}
	if cfg.Discovery.GitDir == "" {
		return stats.SourceTimeline{Full: false, Partial: true, Reason: "no git history"}
	}
	head := git.Head(cfg.Discovery)
	if head == "" {
		return stats.SourceTimeline{Full: false, Partial: true, Reason: "no git history"}
	}
	sourceDir, repoRel, ok := resolveTimelineSourceDir(cfg, c)
	if !ok {
		return stats.SourceTimeline{Full: false, Partial: true, Reason: "source outside git repository"}
	}

	store := cache.NewTimeline(cfg.Paths.CacheDir, cfg.Project.ID, c.ID, sourceDir)
	snap, err := store.SingleFlight(ctx, head, func(prev cache.TimelineSnapshot, hasPrev bool) (cache.TimelineSnapshot, bool, error) {
		return readGitTimeline(ctx, cfg.Discovery.ControlRoot, c.Type, repoRel, head, prev, hasPrev, opts)
	})
	if err != nil {
		// Keep any cached data if available, marked partial.
		if cached, hit := store.Read(); hit {
			st := toStatsTimeline(cached)
			st.Partial = true
			st.Reason = err.Error()
			return st
		}
		return stats.SourceTimeline{Full: true, Partial: true, Reason: err.Error()}
	}
	return toStatsTimeline(snap)
}

func toStatsTimeline(snap cache.TimelineSnapshot) stats.SourceTimeline {
	transitions := make(map[string][]stats.StatusTransition, len(snap.Items))
	for id, item := range snap.Items {
		if len(item.Transitions) == 0 {
			continue
		}
		list := make([]stats.StatusTransition, len(item.Transitions))
		for i, tr := range item.Transitions {
			list[i] = stats.StatusTransition{Time: tr.Time, Status: tr.Status}
		}
		transitions[id] = list
	}
	return stats.SourceTimeline{
		Transitions:  transitions,
		Full:         true,
		Partial:      snap.Partial,
		Reason:       snap.Reason,
		CoveredSince: snap.Since,
	}
}

func readGitTimeline(
	ctx context.Context,
	repoRoot, sourceType, repoRel, head string,
	prev cache.TimelineSnapshot,
	hasPrev bool,
	opts timelineOptions,
) (cache.TimelineSnapshot, bool, error) {
	readCtx, cancel := context.WithTimeout(ctx, opts.deadline)
	defer cancel()

	cutoff := opts.now.Add(-opts.maxAge)

	var (
		commits     []timelineCommit
		uniqueOIDs  []string
		parsed      map[string]parsedTimelineBlob
		incremental bool
		partial     bool
		reason      string
		timedOut    bool
	)

	if !hasPrev || prev.Head == "" {
		// First read: at most 2 processes (git log, then git cat-file --batch).
		var err error
		commits, uniqueOIDs, partial, reason, timedOut, err = runTimelineLog(readCtx, repoRoot, sourceType, repoRel, head, cutoff, opts)
		if err != nil {
			return cache.TimelineSnapshot{}, false, err
		}
		if len(uniqueOIDs) > 0 && !timedOut {
			parsed, timedOut, err = readBlobsStandalone(readCtx, repoRoot, sourceType, uniqueOIDs, opts)
			if err != nil {
				return cache.TimelineSnapshot{}, false, err
			}
			if timedOut {
				partial = true
				reason = "read timed out"
			}
		}
	} else {
		// Cached head differs from current head: use ONE git cat-file --batch
		// process for both the ancestry check and the subsequent blob reads,
		// plus ONE git log process = at most 2 Git processes total.
		var outerErr error
		streamErr := opts.streamIO(readCtx, repoRoot, func(stdin io.WriteCloser, stdout io.Reader) error {
			bw := bufio.NewWriterSize(stdin, 64<<10)
			br := bufio.NewReaderSize(stdout, 64<<10)

			anc, err := catFileIsAncestor(readCtx, bw, br, prev.Head, head, opts.maxCommits)
			if err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					timedOut = true
					partial = true
					reason = "read timed out"
					return nil
				}
				outerErr = err
				return err
			}
			incremental = anc
			revRange := head
			if incremental {
				revRange = prev.Head + ".." + head
			}

			var logErr error
			commits, uniqueOIDs, partial, reason, timedOut, logErr = runTimelineLog(readCtx, repoRoot, sourceType, repoRel, revRange, cutoff, opts)
			if logErr != nil {
				outerErr = logErr
				return logErr
			}
			if len(uniqueOIDs) > 0 && !timedOut {
				var blobErr error
				parsed, timedOut, blobErr = catFileReadBlobs(readCtx, stdin, bw, br, sourceType, uniqueOIDs)
				if blobErr != nil {
					outerErr = blobErr
					return blobErr
				}
				if timedOut {
					partial = true
					reason = "read timed out"
				}
			}
			return nil
		}, "cat-file", "--batch")
		if outerErr != nil {
			return cache.TimelineSnapshot{}, false, outerErr
		}
		if streamErr != nil {
			if errors.Is(streamErr, context.DeadlineExceeded) {
				timedOut = true
				partial = true
				reason = "read timed out"
			} else if ctx.Err() != nil {
				return cache.TimelineSnapshot{}, false, ctx.Err()
			} else {
				return cache.TimelineSnapshot{}, false, streamErr
			}
		}
	}

	items := map[string]cache.TimelineItem{}
	if incremental && prev.Items != nil {
		items = prev.Items
	}
	if incremental && prev.Partial && !partial {
		partial = true
		reason = prev.Reason
	}

	// Apply commits in chronological order (oldest first).
	for i := len(commits) - 1; i >= 0; i-- {
		c := commits[i]
		for _, ch := range c.changes {
			pb, ok := parsed[ch.oid]
			if !ok {
				continue
			}
			id, status, ok := resolveTimelineEntry(sourceType, ch.relPath, pb)
			if !ok {
				continue
			}
			st := items[id]
			if status != st.LastStatus {
				// If the parent blob at this commit already had the same
				// frontmatter status (e.g. a body line starting with "status:"
				// matched -G on an item whose earlier commits were cut off by
				// a read bound), this commit did not change status.
				unchangedFromParent := false
				var oldPB parsedTimelineBlob
				hasOld := false
				if ch.oldOID != "" {
					if pbOld, okOld := parsed[ch.oldOID]; okOld {
						oldPB = pbOld
						hasOld = true
						if _, oldStatus, okRes := resolveTimelineEntry(sourceType, ch.relPath, pbOld); okRes && oldStatus == status {
							unchangedFromParent = true
						}
					}
				}
				if !unchangedFromParent {
					at := c.authorTime
					advanced := !pb.updated.IsZero() && (st.LastUpdated.IsZero() || pb.updated.After(st.LastUpdated))
					if hasOld {
						advanced = !pb.updated.IsZero() && (oldPB.updated.IsZero() || pb.updated.After(oldPB.updated))
					}
					if advanced {
						at = pb.updated
					}
					st.Transitions = append(st.Transitions, cache.TimelineTransition{
						Time:   at,
						Status: status,
					})
				}
				st.LastStatus = status
			}
			if !pb.updated.IsZero() && pb.updated.After(st.LastUpdated) {
				st.LastUpdated = pb.updated
			}
			items[id] = st
		}
	}

	since := cutoff
	if incremental && !prev.Since.IsZero() && prev.Since.Before(since) {
		since = prev.Since
	}
	snap := cache.TimelineSnapshot{
		Head:    head,
		Since:   since,
		Partial: partial,
		Reason:  reason,
		Items:   items,
	}
	// Persist complete and deterministic bounded reads; do not cache a timed-out
	// read as complete for head so the next refresh can finish it.
	save := !timedOut
	return snap, save, nil
}

func runTimelineLog(
	ctx context.Context,
	repoRoot, sourceType, repoRel, revRange string,
	cutoff time.Time,
	opts timelineOptions,
) (commits []timelineCommit, uniqueOIDs []string, partial bool, reason string, timedOut bool, err error) {
	pathspec := repoRel
	if pathspec == "" {
		pathspec = "."
	}
	prefix := ""
	if pathspec != "." {
		prefix = strings.TrimSuffix(pathspec, "/") + "/"
	}
	args := []string{
		"log",
		"--no-ext-diff", "--no-textconv", "--no-color",
		"--raw", "--no-renames", "--no-abbrev", "-z",
		"-G^status:",
		"--format=\x1e%H\x1f%at",
		revRange,
		"--", pathspec,
	}

	seenOID := map[string]struct{}{}
	streamErr := opts.stream(ctx, repoRoot, func(r io.Reader) error {
		br := bufio.NewReaderSize(r, 64<<10)
		for {
			tok, readErr := br.ReadString(0)
			if len(tok) > 0 {
				tok = strings.TrimSuffix(tok, "\x00")
				tok = strings.TrimLeft(tok, "\r\n")
				if len(tok) > 0 {
					switch tok[0] {
					case '\x1e':
						hash, secStr, ok := strings.Cut(tok[1:], "\x1f")
						if !ok {
							continue
						}
						sec, parseErr := strconv.ParseInt(secStr, 10, 64)
						if parseErr != nil {
							continue
						}
						at := time.Unix(sec, 0).UTC()
						if opts.maxAge > 0 && at.Before(cutoff) {
							partial = true
							reason = "history older than 1 year"
							return errTimelineBound
						}
						if len(commits) >= opts.maxCommits {
							partial = true
							reason = "exceeded 20,000 commits"
							return errTimelineBound
						}
						commits = append(commits, timelineCommit{
							hash:       hash,
							authorTime: at,
						})
					case ':':
						pathTok, pathErr := br.ReadString(0)
						if pathErr != nil && len(pathTok) == 0 {
							if errors.Is(pathErr, io.EOF) {
								return nil
							}
							return pathErr
						}
						repoPath := strings.TrimSuffix(pathTok, "\x00")
						if len(commits) == 0 {
							continue
						}
						oldOID, oid, statusCode, ok := parseRawHeader(tok)
						if !ok || statusCode == "D" || isZeroOID(oid) {
							continue
						}
						rel := repoPath
						if prefix != "" {
							var trimmed bool
							rel, trimmed = strings.CutPrefix(repoPath, prefix)
							if !trimmed {
								continue
							}
						}
						if !isTimelineItemPath(sourceType, rel) {
							continue
						}
						if isZeroOID(oldOID) {
							oldOID = ""
						}
						cur := &commits[len(commits)-1]
						cur.changes = append(cur.changes, timelineChange{relPath: rel, oldOID: oldOID, oid: oid})
						if oldOID != "" {
							if _, exists := seenOID[oldOID]; !exists {
								seenOID[oldOID] = struct{}{}
								uniqueOIDs = append(uniqueOIDs, oldOID)
							}
						}
						if _, exists := seenOID[oid]; !exists {
							seenOID[oid] = struct{}{}
							uniqueOIDs = append(uniqueOIDs, oid)
						}
					}
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					return nil
				}
				return readErr
			}
		}
	}, args...)

	if streamErr != nil {
		if errors.Is(streamErr, errTimelineBound) {
			return commits, uniqueOIDs, partial, reason, false, nil
		}
		if errors.Is(streamErr, context.DeadlineExceeded) {
			return commits, uniqueOIDs, true, "read timed out", true, nil
		}
		return nil, nil, false, "", false, streamErr
	}
	return commits, uniqueOIDs, partial, reason, false, nil
}

func parseRawHeader(tok string) (oldOID, newOID, statusCode string, ok bool) {
	// Format: :<oldmode> <newmode> <oldoid> <newoid> <status>
	fields := strings.Fields(tok[1:])
	if len(fields) < 5 {
		return "", "", "", false
	}
	return fields[2], fields[3], fields[4], true
}

func isZeroOID(oid string) bool {
	if len(oid) < 40 {
		return true
	}
	for i := 0; i < len(oid); i++ {
		if oid[i] != '0' {
			return false
		}
	}
	return true
}

func isTimelineItemPath(sourceType, rel string) bool {
	switch sourceType {
	case "native":
		_, ok := native.ItemIDFromRelPath(rel)
		return ok
	case "backlog-md":
		_, _, ok := backlogmd.ItemPartition(rel)
		return ok
	default:
		return false
	}
}

func parseTimelineBlob(sourceType string, data []byte) (parsedTimelineBlob, bool) {
	switch sourceType {
	case "native":
		status, updated, ok := native.ParseTimelineBlob(data)
		if !ok {
			return parsedTimelineBlob{}, false
		}
		return parsedTimelineBlob{status: status, updated: updated}, true
	case "backlog-md":
		id, status, updated, ok := backlogmd.ParseTimelineBlob(data)
		if !ok {
			return parsedTimelineBlob{}, false
		}
		return parsedTimelineBlob{id: id, status: status, updated: updated}, true
	default:
		return parsedTimelineBlob{}, false
	}
}

func resolveTimelineEntry(sourceType, relPath string, pb parsedTimelineBlob) (id, status string, ok bool) {
	switch sourceType {
	case "native":
		id, ok = native.ItemIDFromRelPath(relPath)
		if !ok || pb.status == "" {
			return "", "", false
		}
		return id, pb.status, true
	case "backlog-md":
		draft, completed, valid := backlogmd.ItemPartition(relPath)
		if !valid || pb.id == "" {
			return "", "", false
		}
		status = pb.status
		if completed {
			status = "Done"
		}
		if draft {
			status = "draft"
		}
		if status == "" {
			return "", "", false
		}
		return pb.id, status, true
	default:
		return "", "", false
	}
}

func readBlobsStandalone(ctx context.Context, repoRoot, sourceType string, oids []string, opts timelineOptions) (map[string]parsedTimelineBlob, bool, error) {
	var parsed map[string]parsedTimelineBlob
	var timedOut bool
	streamErr := opts.streamIO(ctx, repoRoot, func(stdin io.WriteCloser, stdout io.Reader) error {
		bw := bufio.NewWriterSize(stdin, 64<<10)
		br := bufio.NewReaderSize(stdout, 64<<10)
		var err error
		parsed, timedOut, err = catFileReadBlobs(ctx, stdin, bw, br, sourceType, oids)
		return err
	}, "cat-file", "--batch")
	if streamErr != nil {
		if errors.Is(streamErr, context.DeadlineExceeded) {
			return parsed, true, nil
		}
		return nil, false, streamErr
	}
	return parsed, timedOut, nil
}

// catFileIsAncestor checks whether ancestor is reachable from descendant by
// walking commit parents through an already-open git cat-file --batch stream.
func catFileIsAncestor(ctx context.Context, bw *bufio.Writer, br *bufio.Reader, ancestor, descendant string, maxVisited int) (bool, error) {
	if ancestor == descendant {
		return true, nil
	}
	// Verify ancestor exists as a commit first.
	if _, err := bw.WriteString(ancestor + "\n"); err != nil {
		return false, err
	}
	if err := bw.Flush(); err != nil {
		return false, err
	}
	typ, body, ok, err := readCatFileObject(br)
	if err != nil {
		return false, err
	}
	if !ok || typ != "commit" {
		return false, nil
	}
	_ = body

	visited := map[string]struct{}{descendant: {}}
	frontier := []string{descendant}
	total := 0

	const batchLimit = 256
	for len(frontier) > 0 && total < maxVisited {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		var next []string
		found := false
		for start := 0; start < len(frontier); start += batchLimit {
			chunk := frontier[start:min(start+batchLimit, len(frontier))]
			for _, oid := range chunk {
				if _, err := bw.WriteString(oid + "\n"); err != nil {
					return false, err
				}
			}
			if err := bw.Flush(); err != nil {
				return false, err
			}
			for range chunk {
				typ, body, ok, err := readCatFileObject(br)
				if err != nil {
					return false, err
				}
				if found || !ok || typ != "commit" {
					continue
				}
				for _, parent := range commitParents(body) {
					if parent == ancestor {
						found = true
						break
					}
					if _, seen := visited[parent]; !seen {
						visited[parent] = struct{}{}
						next = append(next, parent)
					}
				}
			}
			if found {
				return true, nil
			}
		}
		total += len(frontier)
		frontier = next
	}
	return false, nil
}

func commitParents(commitBody []byte) []string {
	var parents []string
	for len(commitBody) > 0 {
		line, rest, _ := bytes.Cut(commitBody, []byte("\n"))
		commitBody = rest
		if len(line) == 0 {
			break
		}
		if p, ok := bytes.CutPrefix(line, []byte("parent ")); ok {
			parents = append(parents, string(bytes.TrimSpace(p)))
		}
	}
	return parents
}

func catFileReadBlobs(ctx context.Context, stdin io.WriteCloser, bw *bufio.Writer, br *bufio.Reader, sourceType string, oids []string) (map[string]parsedTimelineBlob, bool, error) {
	parsed := make(map[string]parsedTimelineBlob, len(oids))
	writeErrCh := make(chan error, 1)
	go func() {
		var wErr error
		for _, oid := range oids {
			if ctx.Err() != nil {
				wErr = ctx.Err()
				break
			}
			if _, err := bw.WriteString(oid + "\n"); err != nil {
				wErr = err
				break
			}
		}
		if wErr == nil {
			wErr = bw.Flush()
		}
		_ = stdin.Close()
		writeErrCh <- wErr
	}()

	timedOut := false
	var readErr error
	for _, oid := range oids {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				timedOut = true
				break
			}
			readErr = ctx.Err()
			break
		}
		typ, body, ok, err := readCatFileObject(br)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				timedOut = true
				break
			}
			readErr = err
			break
		}
		if !ok || typ != "blob" {
			continue
		}
		if pb, valid := parseTimelineBlob(sourceType, body); valid {
			parsed[oid] = pb
		}
	}
	_ = stdin.Close()
	<-writeErrCh
	if readErr != nil {
		return parsed, timedOut, readErr
	}
	return parsed, timedOut, nil
}

func readCatFileObject(br *bufio.Reader) (typ string, body []byte, ok bool, err error) {
	header, err := br.ReadString('\n')
	if err != nil {
		return "", nil, false, err
	}
	header = strings.TrimSuffix(header, "\n")
	header = strings.TrimSuffix(header, "\r")
	fields := strings.Fields(header)
	if len(fields) == 2 && fields[1] == "missing" {
		return "", nil, false, nil
	}
	if len(fields) != 3 {
		return "", nil, false, fmt.Errorf("unexpected git cat-file header %q", header)
	}
	size, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || size < 0 {
		return "", nil, false, fmt.Errorf("invalid git cat-file size %q", fields[2])
	}
	body = make([]byte, size)
	if _, err := io.ReadFull(br, body); err != nil {
		return "", nil, false, err
	}
	// Consume the single trailing LF after the object payload.
	if _, err := br.ReadByte(); err != nil {
		return "", nil, false, err
	}
	return fields[1], body, true, nil
}
