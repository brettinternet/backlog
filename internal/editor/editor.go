// Package editor launches $EDITOR on a file for bl edit and the TUI.
package editor

import (
	"context"
	"os"
	"os/exec"

	"github.com/brettinternet/backlog/internal/osc7577"
)

// Command opens path in $EDITOR. On Unix the shell interprets $EDITOR and vi
// is the default; Windows has no /bin/sh, so $EDITOR is split into arguments
// with Windows quoting rules and notepad is the default.
func Command(ctx context.Context, path string) (*exec.Cmd, error) {
	cmd, err := command(ctx, os.Getenv("EDITOR"), path)
	if err != nil {
		return nil, err
	}
	// Temporary edit buffers must not let $EDITOR register or clear bl's
	// terminal resume record (OSC 7577).
	cmd.Env = osc7577.StripEnv(os.Environ())
	return cmd, nil
}
