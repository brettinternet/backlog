package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/brettinternet/backlog/internal/engine"
	"github.com/brettinternet/backlog/internal/git"
	"github.com/brettinternet/backlog/internal/osc7577"
	"github.com/brettinternet/backlog/internal/project"
)

func projectItemDirs(cfg project.Config) []string {
	return engine.ProjectItemDirs(cfg)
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
