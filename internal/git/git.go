// Package git reads a repository's refs, worktrees, and reflogs from .git
// without starting Git (design.md D5), and runs Git safely where reading files
// can't answer: no pager, external diff, textconv, fsmonitor, optional locks,
// or lazy fetches, in D21's minimal environment.
package git

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/brettinternet/backlog/internal/project"
)

func baseArgs(dir string, args ...string) []string {
	base := make([]string, 0, 9+len(args))
	base = append(base, "--no-pager", "--no-optional-locks", "--literal-pathspecs", "-c", "core.fsmonitor=false", "-c", "log.showSignature=false", "-C", dir)
	return append(base, args...)
}

func cmdName(args []string) string {
	if len(args) > 0 {
		return "git " + args[0]
	}
	return "git"
}

// Run runs git in dir and returns its standard output. Commands that diff
// still pass --no-ext-diff and --no-textconv themselves.
func Run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", baseArgs(dir, args...)...)
	cmd.Env = env()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %s", cmdName(args), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// Stream runs git in dir with D43's flags and environment, passing stdout to
// consume while the process runs. Unlike Run, Stream does not impose a
// 10-second timeout; callers bound runtime with ctx. If consume returns an
// error, the process is cancelled and consume's error is returned.
func Stream(ctx context.Context, dir string, consume func(io.Reader) error, args ...string) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", baseArgs(dir, args...)...)
	cmd.Env = env()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("%s: %w", cmdName(args), err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s: %w", cmdName(args), err)
	}
	consumeErr := consume(stdout)
	if consumeErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if consumeErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return consumeErr
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s: %w: %s", cmdName(args), waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// StreamIO runs git in dir with D43's flags and environment, passing stdin and
// stdout pipes to run while the process runs. Unlike Run, StreamIO does not
// impose a 10-second timeout; callers bound runtime with ctx. Callers should
// close stdin when done writing so git can exit cleanly.
func StreamIO(ctx context.Context, dir string, run func(stdin io.WriteCloser, stdout io.Reader) error, args ...string) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(runCtx, "git", baseArgs(dir, args...)...)
	cmd.Env = env()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("%s: %w", cmdName(args), err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("%s: %w", cmdName(args), err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s: %w", cmdName(args), err)
	}
	runErr := run(stdin, stdout)
	_ = stdin.Close()
	if runErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if runErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return runErr
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s: %w: %s", cmdName(args), waitErr, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// RepoFilter reports whether the repository's own config, rather than the
// user's, defines a clean or process filter. Git runs one while refreshing the
// index, as git status does, so that would run a command the repository names.
func RepoFilter(ctx context.Context, dir string) (bool, error) {
	out, err := Run(ctx, dir, "config", "--show-scope", "--name-only", "--get-regexp", `^filter\..*\.(clean|process)$`)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		if scope, _, _ := strings.Cut(line, "\t"); scope == "local" || scope == "worktree" {
			return true, nil
		}
	}
	return false, nil
}

// env is D21's minimal environment, with lazy fetches of a partial clone's
// missing objects and credential prompts turned off, since bl never fetches
// (D9).
func env() []string {
	var out []string
	for _, key := range []string{"PATH", "HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"} {
		if value, ok := os.LookupEnv(key); ok {
			out = append(out, key+"="+value)
		}
	}
	return append(out, "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0")
}

// Head resolves HEAD without running git, or returns "" when it can't.
func Head(d project.Discovery) string {
	data, err := os.ReadFile(filepath.Join(d.GitDir, "HEAD"))
	if err != nil {
		return ""
	}
	head := strings.TrimSpace(string(data))
	ref, symbolic := strings.CutPrefix(head, "ref: ")
	if !symbolic {
		return head
	}
	return resolve(d.GitDir, d.CommonDir, ref)
}

func resolve(gitDir, commonDir, ref string) string {
	for _, dir := range []string{gitDir, commonDir} {
		if data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(ref))); err == nil {
			return strings.TrimSpace(string(data))
		}
	}
	packed, err := os.ReadFile(filepath.Join(commonDir, "packed-refs"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(packed), "\n") {
		if commit, name, ok := strings.Cut(line, " "); ok && name == ref {
			return commit
		}
	}
	return ""
}

// ErrReftable reports a repository whose refs Git keeps in a reftable, which
// bl doesn't read.
var ErrReftable = errors.New("reftable repositories are not supported")

// Refs lists the commit of every ref under the given prefixes, such as
// refs/heads/, reading loose refs over packed ones.
func Refs(commonDir string, prefixes ...string) (map[string]string, error) {
	if _, err := os.Stat(filepath.Join(commonDir, "reftable")); err == nil {
		return nil, ErrReftable
	}
	refs := map[string]string{}
	wanted := func(name string) bool {
		for _, prefix := range prefixes {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		}
		return false
	}
	if packed, err := os.ReadFile(filepath.Join(commonDir, "packed-refs")); err == nil {
		for line := range strings.SplitSeq(string(packed), "\n") {
			commit, name, ok := strings.Cut(strings.TrimSpace(line), " ")
			if ok && len(commit) >= 40 && wanted(name) {
				refs[name] = commit
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, prefix := range prefixes {
		root := filepath.Join(commonDir, filepath.FromSlash(prefix))
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			rel, err := filepath.Rel(commonDir, path)
			if err != nil {
				return nil
			}
			// A symbolic ref such as refs/remotes/origin/HEAD is left out;
			// SymbolicTarget reads it.
			if value := strings.TrimSpace(string(data)); len(value) >= 40 && !strings.HasPrefix(value, "ref: ") {
				refs[filepath.ToSlash(rel)] = value
			}
			return nil
		})
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return refs, nil
}

// SymbolicTarget is the ref a symbolic ref names, such as
// refs/remotes/origin/main for refs/remotes/origin/HEAD, or "".
func SymbolicTarget(commonDir, ref string) string {
	data, err := os.ReadFile(filepath.Join(commonDir, filepath.FromSlash(ref)))
	if err != nil {
		return ""
	}
	target, _ := strings.CutPrefix(strings.TrimSpace(string(data)), "ref: ")
	if !strings.HasPrefix(target, "refs/") {
		return ""
	}
	return target
}

// Worktree is a checkout of the repository on a branch. Main marks the
// primary checkout; Created is when it was added, if known.
type Worktree struct {
	Path, Branch, Head string
	Main               bool
	Created            time.Time
}

// Worktrees lists the checkouts on a branch: the primary one, unless the
// repository is bare, then each linked worktree whose directory still exists.
// Detached checkouts have no branch to link and are left out.
func Worktrees(commonDir string) []Worktree {
	var out []Worktree
	if filepath.Base(commonDir) == ".git" {
		if w, ok := worktree(commonDir, commonDir, filepath.Dir(commonDir)); ok {
			w.Main = true
			out = append(out, w)
		}
	}
	entries, err := os.ReadDir(filepath.Join(commonDir, "worktrees"))
	if err != nil {
		return out
	}
	for _, entry := range entries {
		admin := filepath.Join(commonDir, "worktrees", entry.Name())
		data, err := os.ReadFile(filepath.Join(admin, "gitdir"))
		if err != nil {
			continue
		}
		path := filepath.Dir(strings.TrimSpace(string(data)))
		if !filepath.IsAbs(path) {
			path = filepath.Join(admin, path)
		}
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			continue
		}
		if w, ok := worktree(admin, commonDir, path); ok {
			if w.Created.IsZero() {
				if info, err := os.Stat(filepath.Join(admin, "commondir")); err == nil {
					w.Created = info.ModTime().UTC()
				}
			}
			out = append(out, w)
		}
	}
	return out
}

func worktree(gitDir, commonDir, path string) (Worktree, bool) {
	data, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return Worktree{}, false
	}
	ref, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "ref: refs/heads/")
	if !ok {
		return Worktree{}, false
	}
	return Worktree{Path: path, Branch: ref, Head: resolve(gitDir, commonDir, "refs/heads/"+ref), Created: FirstSeen(filepath.Join(gitDir, "logs", "HEAD"))}, true
}

// FirstSeen is the time of a reflog's first entry, such as when a branch was
// created, or zero when the reflog is missing.
func FirstSeen(reflog string) time.Time {
	f, err := os.Open(reflog)
	if err != nil {
		return time.Time{}
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), 64<<10)
	if !scanner.Scan() {
		return time.Time{}
	}
	// old new Name <email> 1698765432 -0700<TAB>message
	line, _, _ := strings.Cut(scanner.Text(), "\t")
	end := strings.LastIndex(line, "> ")
	if end < 0 {
		return time.Time{}
	}
	fields := strings.Fields(line[end+2:])
	if len(fields) == 0 {
		return time.Time{}
	}
	seconds, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(seconds, 0).UTC()
}

// DefaultBranch resolves the repository's default branch from .git without
// starting Git: origin's HEAD, else main, else master, preferring the local
// branch ref over origin's remote-tracking ref.
func DefaultBranch(commonDir string) (branch, ref, head string, err error) {
	if commonDir == "" {
		return "", "", "", nil
	}
	heads, err := Refs(commonDir, "refs/heads/")
	if err != nil {
		return "", "", "", err
	}
	remotes, err := Refs(commonDir, "refs/remotes/")
	if err != nil {
		return "", "", "", err
	}
	if target := SymbolicTarget(commonDir, "refs/remotes/origin/HEAD"); target != "" {
		branch = strings.TrimPrefix(target, "refs/remotes/origin/")
	} else {
		for _, name := range []string{"main", "master"} {
			if heads["refs/heads/"+name] != "" || remotes["refs/remotes/origin/"+name] != "" {
				branch = name
				break
			}
		}
	}
	if branch == "" {
		return "", "", "", nil
	}
	ref = "refs/heads/" + branch
	head = heads[ref]
	if head == "" {
		ref = "refs/remotes/origin/" + branch
		head = remotes[ref]
	}
	if head == "" {
		return "", "", "", nil
	}
	return branch, ref, head, nil
}

// UserEmail reads user.email for the repository without starting Git, checking
// worktree config, repository config, XDG git config, and ~/.gitconfig in
// precedence order. Includes are not followed.
func UserEmail(d project.Discovery) string {
	var candidates []string
	if d.GitDir != "" {
		candidates = append(candidates, filepath.Join(d.GitDir, "config.worktree"))
	}
	if d.CommonDir != "" {
		candidates = append(candidates, filepath.Join(d.CommonDir, "config"))
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		candidates = append(candidates, filepath.Join(xdg, "git", "config"))
	} else if home := os.Getenv("HOME"); home != "" {
		candidates = append(candidates, filepath.Join(home, ".config", "git", "config"))
	}
	if home := os.Getenv("HOME"); home != "" {
		candidates = append(candidates, filepath.Join(home, ".gitconfig"))
	}
	for _, path := range candidates {
		if v := readConfigKey(path, "user", "email"); v != "" {
			return v
		}
	}
	return ""
}

func readConfigKey(path, wantSection, wantKey string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), 256<<10)
	section := ""
	subsection := ""
	value := ""
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			end := strings.Index(line, "]")
			if end < 0 {
				continue
			}
			header := strings.TrimSpace(line[1:end])
			sec, sub, _ := strings.Cut(header, " ")
			section = strings.ToLower(strings.TrimSpace(sec))
			subsection = strings.TrimSpace(sub)
			if subsection == "" {
				if s, sub2, ok := strings.Cut(section, "."); ok {
					section, subsection = s, sub2
				}
			}
			continue
		}
		if section != wantSection || subsection != "" {
			continue
		}
		key, raw, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(key), wantKey) {
			continue
		}
		if parsed := parseConfigValue(strings.TrimSpace(raw)); parsed != "" {
			value = parsed
		}
	}
	return value
}

func parseConfigValue(raw string) string {
	var out strings.Builder
	quoted, escaped := false, false
	for _, r := range raw {
		if escaped {
			switch r {
			case 'n':
				out.WriteByte('\n')
			case 't':
				out.WriteByte('\t')
			case 'b':
				out.WriteByte('\b')
			default:
				out.WriteRune(r)
			}
			escaped = false
			continue
		}
		switch r {
		case '\\':
			escaped = true
		case '"':
			quoted = !quoted
		case '#', ';':
			if !quoted {
				return strings.TrimSpace(out.String())
			}
			out.WriteRune(r)
		default:
			out.WriteRune(r)
		}
	}
	return strings.TrimSpace(out.String())
}
