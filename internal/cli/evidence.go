package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/osc7577"
	"github.com/brettinternet/backlog/internal/project"
	"github.com/brettinternet/backlog/internal/source/backlogmd"
)

func projectItemDirs(cfg project.Config) []string {
	checkoutRoot := cfg.Discovery.CheckoutRoot
	if checkoutRoot == "" {
		return nil
	}
	checkoutResolved, err := filepath.EvalSymlinks(checkoutRoot)
	if err != nil {
		checkoutResolved = filepath.Clean(checkoutRoot)
	}
	var dirs []string
	addFrom := func(p project.Config) {
		base := p.Discovery.ControlRoot
		if base == "" {
			base = p.Discovery.CheckoutRoot
		}
		for _, src := range p.Sources {
			if (src.Type != "native" && src.Type != "backlog-md") || src.Path == "" {
				continue
			}
			var candidates []string
			if filepath.IsAbs(src.Path) {
				candidates = append(candidates, src.Path)
			} else {
				if base != "" {
					candidates = append(candidates, filepath.Join(base, src.Path))
				}
				candidates = append(candidates, filepath.Join(checkoutRoot, src.Path))
			}
			for _, cand := range candidates {
				cand = filepath.Clean(cand)
				if src.Type == "backlog-md" {
					if resolved, err := backlogmd.ResolveRoot(cand); err == nil {
						cand = filepath.Clean(resolved)
					}
				}
				if resolved, err := filepath.EvalSymlinks(cand); err == nil {
					cand = resolved
				}
				rel, err := filepath.Rel(checkoutResolved, cand)
				if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
					continue
				}
				slash := filepath.ToSlash(rel)
				if !slices.Contains(dirs, slash) {
					dirs = append(dirs, slash)
				}
			}
		}
	}
	addFrom(cfg)
	if cfg.Workspace != nil {
		for _, member := range cfg.Workspace.Projects {
			addFrom(member)
		}
	}
	return dirs
}

func runEvidenceCommand(ctx context.Context, dir string, argv []string, quoted string, errOut io.Writer) *Error {
	child := exec.CommandContext(ctx, argv[0], argv[1:]...)
	child.Dir = dir
	child.Env = osc7577.StripEnv(os.Environ())
	child.Stdin = nil
	child.Stdout = errOut
	child.Stderr = errOut
	child.Cancel = func() error { return child.Process.Signal(os.Interrupt) }
	child.WaitDelay = 10 * time.Second
	if err := child.Start(); err != nil {
		return &Error{
			Reason:  "rejected",
			Message: fmt.Sprintf("command %s failed to start: %v", quoted, err),
			Details: map[string]any{"command": quoted, "exitStatus": -1},
		}
	}
	err := child.Wait()
	if err == nil {
		return nil
	}
	code := -1
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			code = 128 + int(status.Signal())
		} else {
			code = exit.ExitCode()
		}
	}
	return &Error{
		Reason:  "rejected",
		Message: fmt.Sprintf("command %s exited with status %d", quoted, code),
		Details: map[string]any{"command": quoted, "exitStatus": code},
	}
}

func warnStampOmitted(errOut io.Writer, stamp *git.Stamp) {
	if stamp == nil || stamp.Commit != "" || stamp.Reason == "" {
		return
	}
	if len(stamp.Paths) > 0 {
		fmt.Fprintf(errOut, "bl: warning: evidence recorded without commit (%s: %s)\n", stamp.Reason, strings.Join(stamp.Paths, ", "))
		return
	}
	fmt.Fprintf(errOut, "bl: warning: evidence recorded without commit (%s)\n", stamp.Reason)
}
