package engine

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/cache"
	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/stats"
)

const (
	// StatsActivityLoadingReason is reported while the Git activity read runs
	// asynchronously on the TUI stats worker.
	StatsActivityLoadingReason = "reading git activity"

	defaultActivityMaxCommits = 20000
	defaultActivityDeadline   = 30 * time.Second
)

var errActivityBound = errors.New("activity bound reached")

type activityOptions struct {
	maxCommits int
	deadline   time.Duration
	stream     func(ctx context.Context, dir string, consume func(io.Reader) error, args ...string) error
	run        func(ctx context.Context, dir string, args ...string) ([]byte, error)
}

func (o activityOptions) withDefaults() activityOptions {
	if o.maxCommits <= 0 {
		o.maxCommits = defaultActivityMaxCommits
	}
	if o.deadline <= 0 {
		o.deadline = defaultActivityDeadline
	}
	if o.stream == nil {
		o.stream = git.Stream
	}
	if o.run == nil {
		o.run = git.Run
	}
	return o
}

type activityRepo struct {
	name        string
	repoRoot    string
	commonDir   string
	cacheDir    string
	branch      string
	ref         string
	head        string
	viewerEmail string
	exclude     []string
	unavailable string
}

type workerActivityEntry struct {
	branch string
	head   string
	since  time.Time
	input  stats.RepoActivityInput
}

func (e workerActivityEntry) covers(branch, head string, wantSince time.Time) bool {
	return e.head != "" && e.branch == branch && e.head == head && !e.since.IsZero() && !wantSince.Before(e.since)
}

func collectActivityRepos(cfg project.Config, scopeProject string) []activityRepo {
	projects := []project.Config{cfg}
	if cfg.Workspace != nil {
		projects = nil
		for _, p := range cfg.Workspace.Projects {
			if scopeProject != "" && p.Project.ID != scopeProject {
				continue
			}
			projects = append(projects, p)
		}
	}
	out := make([]activityRepo, 0, len(projects))
	seen := map[string]bool{}
	for _, p := range projects {
		if p.Discovery.GitDir == "" || p.Discovery.CommonDir == "" {
			out = append(out, activityRepo{
				name:        p.Project.ID,
				unavailable: "no git repository",
			})
			continue
		}
		common := filepath.Clean(p.Discovery.CommonDir)
		if seen[common] {
			continue
		}
		seen[common] = true

		branch, ref, head, err := git.DefaultBranch(common)
		if err != nil {
			out = append(out, activityRepo{
				name:        p.Project.ID,
				commonDir:   common,
				unavailable: err.Error(),
			})
			continue
		}
		if branch == "" || head == "" {
			out = append(out, activityRepo{
				name:        p.Project.ID,
				commonDir:   common,
				unavailable: "no default branch",
			})
			continue
		}
		repoRoot := p.Discovery.ControlRoot
		if repoRoot == "" {
			repoRoot = p.Discovery.CheckoutRoot
		}
		_, originRepo := project.Origin(p.Discovery)
		name := originRepo
		if name == "" {
			name = p.Project.ID
		}
		if name == "" && repoRoot != "" {
			name = filepath.Base(repoRoot)
		}
		out = append(out, activityRepo{
			name:        name,
			repoRoot:    repoRoot,
			commonDir:   common,
			cacheDir:    p.Paths.CacheDir,
			branch:      branch,
			ref:         ref,
			head:        head,
			viewerEmail: git.UserEmail(p.Discovery),
			exclude:     p.Settings.Stats.Activity.Exclude,
		})
	}
	return out
}

// loadActivityPanel synchronously loads (or refreshes from Git) the Activity
// panel for bl stats and MCP stats (design.md D48).
func loadActivityPanel(ctx context.Context, cfg project.Config, w stats.Window, opts activityOptions) stats.ActivityPanel {
	opts = opts.withDefaults()
	repos := collectActivityRepos(cfg, "")
	if len(repos) == 0 {
		return stats.UnavailableActivity("no git repository")
	}
	inputs := make([]stats.RepoActivityInput, 0, len(repos))
	for _, repo := range repos {
		if ctx.Err() != nil {
			inputs = append(inputs, stats.RepoActivityInput{
				Name:   repo.name,
				Branch: repo.branch,
				Status: stats.StatusPartial,
				Reason: "cancelled",
			})
			continue
		}
		inputs = append(inputs, loadRepoActivityInput(ctx, repo, w.Since, opts))
	}
	return stats.ComputeActivity(inputs, w)
}

// readCachedActivityPanel reads cached activity snapshots without starting Git.
// Any repository lacking a warm cache entry covering (branch, head, w.Since)
// is returned in needsRefresh so the stats worker can refresh it asynchronously.
func readCachedActivityPanel(
	cfg project.Config,
	scopeProject string,
	w stats.Window,
	mem map[string]workerActivityEntry,
) (stats.ActivityPanel, []activityRepo) {
	repos := collectActivityRepos(cfg, scopeProject)
	if len(repos) == 0 {
		return stats.UnavailableActivity("no git repository"), nil
	}
	inputs := make([]stats.RepoActivityInput, 0, len(repos))
	var needsRefresh []activityRepo

	for _, repo := range repos {
		if repo.unavailable != "" {
			inputs = append(inputs, stats.RepoActivityInput{
				Name:   repo.name,
				Status: stats.StatusUnavailable,
				Reason: repo.unavailable,
			})
			continue
		}
		store := cache.NewActivity(repo.cacheDir, repo.commonDir)
		if cached, hit := store.Read(); hit && cached.Covers(repo.branch, repo.head, w.Since) {
			inputs = append(inputs, snapshotToActivityInput(repo, cached))
			continue
		} else if entry, ok := mem[repo.commonDir]; ok && entry.covers(repo.branch, repo.head, w.Since) {
			in := entry.input
			in.Exclude = repo.exclude
			inputs = append(inputs, in)
			continue
		} else if hit && cached.Branch == repo.branch {
			in := snapshotToActivityInput(repo, cached)
			in.Status = stats.StatusPartial
			in.Reason = StatsActivityLoadingReason
			inputs = append(inputs, in)
			needsRefresh = append(needsRefresh, repo)
			continue
		}
		inputs = append(inputs, stats.RepoActivityInput{
			Name:        repo.name,
			Branch:      repo.branch,
			ViewerEmail: repo.viewerEmail,
			Status:      stats.StatusPartial,
			Reason:      StatsActivityLoadingReason,
		})
		needsRefresh = append(needsRefresh, repo)
	}
	return stats.ComputeActivity(inputs, w), needsRefresh
}

func loadRepoActivityInput(ctx context.Context, repo activityRepo, wantSince time.Time, opts activityOptions) stats.RepoActivityInput {
	if repo.unavailable != "" {
		return stats.RepoActivityInput{
			Name:   repo.name,
			Status: stats.StatusUnavailable,
			Reason: repo.unavailable,
		}
	}
	opts = opts.withDefaults()
	store := cache.NewActivity(repo.cacheDir, repo.commonDir)
	snap, err := store.SingleFlight(ctx, repo.branch, repo.head, wantSince, func(prev cache.ActivitySnapshot, hasPrev bool) (cache.ActivitySnapshot, bool, error) {
		return readGitActivity(ctx, repo, wantSince, prev, hasPrev, opts)
	})
	if err != nil {
		if cached, hit := store.Read(); hit && cached.Branch == repo.branch {
			in := snapshotToActivityInput(repo, cached)
			in.Status = stats.StatusStale
			in.Reason = err.Error()
			return in
		}
		return stats.RepoActivityInput{
			Name:        repo.name,
			Branch:      repo.branch,
			ViewerEmail: repo.viewerEmail,
			Status:      stats.StatusUnavailable,
			Reason:      err.Error(),
		}
	}
	return snapshotToActivityInput(repo, snap)
}

func snapshotToActivityInput(repo activityRepo, snap cache.ActivitySnapshot) stats.RepoActivityInput {
	commits := make([]stats.ActivityCommit, len(snap.Commits))
	for i, c := range snap.Commits {
		var files []stats.ActivityFile
		if len(c.Files) > 0 {
			files = make([]stats.ActivityFile, len(c.Files))
			for j, f := range c.Files {
				files[j] = stats.ActivityFile{
					Path:    f.Path,
					Added:   f.Added,
					Removed: f.Removed,
				}
			}
		}
		commits[i] = stats.ActivityCommit{
			AuthorTime:  c.AuthorTime,
			AuthorName:  c.AuthorName,
			AuthorEmail: c.AuthorEmail,
			Added:       c.Added,
			Removed:     c.Removed,
			Files:       files,
		}
	}
	status := stats.StatusOK
	reason := ""
	if snap.Partial {
		status = stats.StatusPartial
		reason = snap.Reason
	}
	return stats.RepoActivityInput{
		Name:         repo.name,
		Branch:       repo.branch,
		ViewerEmail:  repo.viewerEmail,
		Status:       status,
		Reason:       reason,
		Commits:      commits,
		Exclude:      repo.exclude,
		CoveredSince: snap.Since,
	}
}

func readGitActivity(
	ctx context.Context,
	repo activityRepo,
	wantSince time.Time,
	prev cache.ActivitySnapshot,
	hasPrev bool,
	opts activityOptions,
) (cache.ActivitySnapshot, bool, error) {
	readCtx, cancel := context.WithTimeout(ctx, opts.deadline)
	defer cancel()

	incremental := false
	if hasPrev && prev.Branch == repo.branch && prev.Head != "" && prev.Head != repo.head && !prev.Since.IsZero() && !wantSince.Before(prev.Since) {
		anc, timedOut, err := checkActivityAncestor(readCtx, repo.repoRoot, prev.Head, repo.head, opts)
		if timedOut {
			return cache.ActivitySnapshot{
				Branch:  repo.branch,
				Head:    repo.head,
				Since:   prev.Since,
				Partial: true,
				Reason:  "read timed out",
				Commits: prev.Commits,
			}, false, nil
		}
		if err == nil {
			incremental = anc
		}
	}

	revRange := repo.head
	logSince := wantSince
	if incremental {
		revRange = prev.Head + ".." + repo.head
		logSince = prev.Since
	}

	commits, partial, reason, timedOut, err := runActivityLog(readCtx, repo.repoRoot, revRange, logSince, opts)
	if err != nil {
		return cache.ActivitySnapshot{}, false, err
	}

	if incremental {
		merged := mergeActivityCommits(commits, prev.Commits)
		if len(merged) > opts.maxCommits {
			merged = merged[:opts.maxCommits]
			if !partial {
				partial = true
				reason = fmt.Sprintf("exceeded %d commits", opts.maxCommits)
			}
		}
		if prev.Partial && !partial {
			partial = true
			reason = prev.Reason
		}
		commits = merged
	}

	snap := cache.ActivitySnapshot{
		Branch:  repo.branch,
		Head:    repo.head,
		Since:   logSince,
		Partial: partial,
		Reason:  reason,
		Commits: commits,
	}
	save := !timedOut
	return snap, save, nil
}

func checkActivityAncestor(ctx context.Context, repoRoot, older, newer string, opts activityOptions) (ancestor bool, timedOut bool, err error) {
	_, err = opts.run(ctx, repoRoot, "merge-base", "--is-ancestor", older, newer)
	if err == nil {
		return true, false, nil
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return false, true, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, false, nil
	}
	return false, false, err
}

func mergeActivityCommits(newer, older []cache.ActivityCommit) []cache.ActivityCommit {
	if len(newer) == 0 {
		return older
	}
	if len(older) == 0 {
		return newer
	}
	seen := make(map[string]struct{}, len(newer))
	out := make([]cache.ActivityCommit, 0, len(newer)+len(older))
	for _, c := range newer {
		if c.Hash != "" {
			if _, dup := seen[c.Hash]; dup {
				continue
			}
			seen[c.Hash] = struct{}{}
		}
		out = append(out, c)
	}
	for _, c := range older {
		if c.Hash != "" {
			if _, dup := seen[c.Hash]; dup {
				continue
			}
		}
		out = append(out, c)
	}
	return out
}

func runActivityLog(
	ctx context.Context,
	repoRoot, revRange string,
	since time.Time,
	opts activityOptions,
) (commits []cache.ActivityCommit, partial bool, reason string, timedOut bool, err error) {
	args := []string{
		"log",
		"--no-merges",
		"--numstat",
		"--no-color",
		"--no-ext-diff",
		"--no-textconv",
		"--use-mailmap",
		"--since=" + since.UTC().Format(time.RFC3339),
		fmt.Sprintf("--max-count=%d", opts.maxCommits+1),
		"--format=\x1e%H%x1f%at%x1f%aN%x1f%aE",
		revRange,
		"--",
	}

	streamErr := opts.stream(ctx, repoRoot, func(r io.Reader) error {
		br := bufio.NewReaderSize(r, 64<<10)
		for {
			line, readErr := br.ReadString('\n')
			if len(line) > 0 {
				line = strings.TrimRight(line, "\r\n")
				if len(line) > 0 {
					if line[0] == '\x1e' {
						if len(commits) >= opts.maxCommits {
							partial = true
							reason = fmt.Sprintf("exceeded %d commits", opts.maxCommits)
							return errActivityBound
						}
						c, ok := parseActivityHeader(line[1:])
						if ok {
							commits = append(commits, c)
						}
					} else if len(commits) > 0 {
						file, ok := parseNumstatLine(line)
						if ok {
							cur := &commits[len(commits)-1]
							cur.Added += file.Added
							cur.Removed += file.Removed
							cur.Files = append(cur.Files, file)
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
		if errors.Is(streamErr, errActivityBound) {
			return commits, partial, reason, false, nil
		}
		if errors.Is(streamErr, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return commits, true, "read timed out", true, nil
		}
		return nil, false, "", false, streamErr
	}
	return commits, partial, reason, false, nil
}

func parseActivityHeader(line string) (cache.ActivityCommit, bool) {
	parts := strings.Split(line, "\x1f")
	if len(parts) < 4 {
		return cache.ActivityCommit{}, false
	}
	sec, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return cache.ActivityCommit{}, false
	}
	return cache.ActivityCommit{
		Hash:        parts[0],
		AuthorTime:  time.Unix(sec, 0).UTC(),
		AuthorName:  parts[2],
		AuthorEmail: parts[3],
	}, true
}

func parseNumstatLine(line string) (cache.ActivityFile, bool) {
	addStr, rest, found := strings.Cut(line, "\t")
	if !found {
		return cache.ActivityFile{}, false
	}
	delStr, filePath, found := strings.Cut(rest, "\t")
	if !found || filePath == "" {
		return cache.ActivityFile{}, false
	}
	normPath := stats.NormalizeNumstatPath(filePath)
	// Binary files report "-" for both added and removed and add to neither
	// line count, but keep the path so area commit counts stay accurate.
	if addStr == "-" || delStr == "-" {
		return cache.ActivityFile{Path: normPath}, true
	}
	add, err1 := strconv.Atoi(addStr)
	del, err2 := strconv.Atoi(delStr)
	if err1 != nil || err2 != nil {
		return cache.ActivityFile{}, false
	}
	return cache.ActivityFile{Path: normPath, Added: add, Removed: del}, true
}
