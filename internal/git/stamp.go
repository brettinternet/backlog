package git

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/brettinternet/backlog/internal/model"
	"github.com/brettinternet/backlog/internal/project"
)

const maxDirtyPaths = 5

// Stamp describes whether evidence can be bound to the invocation checkout's
// HEAD commit, or why no commit was recorded (design.md D49).
type Stamp struct {
	Commit string   `json:"commit,omitempty"`
	Reason string   `json:"reason,omitempty"`
	Paths  []string `json:"paths,omitempty"`
}

// CheckStamp verifies that d is a Git checkout with a valid HEAD, no
// repository-configured filter driver, and no modified, staged, or untracked
// paths outside itemDirs (slash-separated paths relative to d.CheckoutRoot).
func CheckStamp(ctx context.Context, d project.Discovery, itemDirs []string) Stamp {
	if d.GitDir == "" || d.CheckoutRoot == "" || d.GitDir == d.CheckoutRoot {
		return Stamp{Reason: "no-repository"}
	}
	short := model.ShortCommit(Head(d))
	if short == "" {
		return Stamp{Reason: "unborn-head"}
	}
	filtered, err := RepoFilter(ctx, d.CheckoutRoot)
	if err != nil || filtered {
		return Stamp{Reason: "unverifiable"}
	}
	out, err := Run(ctx, d.CheckoutRoot, "status", "--porcelain", "-z", "--untracked-files=all", "--ignore-submodules=all", "--no-renames")
	if err != nil {
		return Stamp{Reason: "unverifiable"}
	}
	var dirty []string
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if len(entry) <= 3 {
			continue
		}
		path := entry[3:]
		if isItemPath(path, itemDirs) {
			continue
		}
		if len(dirty) < maxDirtyPaths && !slices.Contains(dirty, path) {
			dirty = append(dirty, path)
		}
	}
	if len(dirty) > 0 {
		return Stamp{Reason: "dirty", Paths: dirty}
	}
	return Stamp{Commit: short}
}

// CheckRunStamp checks the checkout after an observed command exited 0, also
// verifying that HEAD did not move while the command ran.
func CheckRunStamp(ctx context.Context, d project.Discovery, itemDirs []string, preHead string) Stamp {
	if d.GitDir == "" || d.CheckoutRoot == "" || d.GitDir == d.CheckoutRoot {
		return Stamp{Reason: "no-repository"}
	}
	if Head(d) != preHead {
		return Stamp{Reason: "head-moved"}
	}
	return CheckStamp(ctx, d, itemDirs)
}

func isItemPath(path string, itemDirs []string) bool {
	for _, raw := range itemDirs {
		dir := strings.Trim(filepath.ToSlash(filepath.Clean(raw)), "/")
		if dir == "" || dir == "." || dir == ".." || strings.HasPrefix(dir, "../") {
			continue
		}
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return true
		}
	}
	return false
}
