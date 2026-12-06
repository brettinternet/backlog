package cli

import (
	"os"
	"path/filepath"
	"strings"

	urfave "github.com/urfave/cli/v3"

	"github.com/brettinternet/backlog/internal/osc7577"
	"github.com/brettinternet/backlog/internal/project"
)

func resolveResumeCommand(args []string) string {
	arg0 := "bl"
	if len(args) > 0 && args[0] != "" {
		arg0 = args[0]
	}
	return osc7577.ResolveCommand(arg0, os.Executable)
}

func resumeCWD(directory string, explicitDir bool) string {
	if explicitDir {
		if wd, err := os.Getwd(); err == nil {
			if abs, err := filepath.Abs(wd); err == nil {
				return abs
			}
		}
	}
	return directory
}

func appendFlag(argv []string, flag, value string) []string {
	if strings.HasPrefix(value, "-") {
		return append(argv, flag+"="+value)
	}
	return append(argv, flag, value)
}

func appendPositional(argv, positional []string) []string {
	if len(positional) == 0 {
		return argv
	}
	for _, arg := range positional {
		if strings.HasPrefix(arg, "-") {
			return append(append(argv, "--"), positional...)
		}
	}
	return append(argv, positional...)
}

func tuiResumeSpec(command string, cmd *urfave.Command, cfg project.Config, directory string) ([]string, string) {
	explicitDir := cmd.IsSet("C")
	cwd := resumeCWD(directory, explicitDir)
	base := []string{command}
	if explicitDir {
		base = appendFlag(base, "-C", directory)
	}
	if workspace := cmd.String("workspace"); workspace != "" {
		base = appendFlag(base, "--workspace", workspace)
	}
	if session := cmd.String("session"); session != "" {
		base = appendFlag(base, "--session", session)
	} else if session := os.Getenv("BL_SESSION"); session != "" {
		base = appendFlag(base, "--session", session)
	}
	if cmd.IsSet("high-contrast") {
		if cmd.Bool("high-contrast") {
			base = append(base, "--high-contrast")
		} else {
			base = append(base, "--high-contrast=false")
		}
	} else if cfg.Provenance["ui.highContrast"].Layer == "environment" {
		if cfg.UI.HighContrast {
			base = append(base, "--high-contrast")
		} else {
			base = append(base, "--high-contrast=false")
		}
	}
	return base, cwd
}

func tuiResumeArgv(base []string, view string, queryArgs []string) []string {
	argv := make([]string, 0, len(base)+len(queryArgs)+4)
	argv = append(argv, base...)
	if view == "" && len(queryArgs) == 0 {
		return argv
	}
	argv = append(argv, "tui")
	if view != "" {
		argv = appendFlag(argv, "--view", view)
	}
	return appendPositional(argv, queryArgs)
}

func eventsFollowResumeSpec(command string, cmd *urfave.Command, directory string, queryArgs []string) ([]string, string) {
	explicitDir := cmd.IsSet("C")
	cwd := resumeCWD(directory, explicitDir)
	argv := []string{command}
	if explicitDir {
		argv = appendFlag(argv, "-C", directory)
	}
	argv = append(argv, "events", "--follow")
	if since := cmd.String("since"); since != "" {
		argv = appendFlag(argv, "--since", since)
	}
	return appendPositional(argv, queryArgs), cwd
}
