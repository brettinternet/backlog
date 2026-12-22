"""Regression: dirty primary source must never leak into the shared CLI build."""

import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parent.parent
WRAPPER = Path(__file__).with_name("backlog-cli").resolve()
BACKLOG_TASKFILE = REPO_ROOT / ".taskfiles" / "backlog.yaml"


def clean_env():
    env = {**os.environ, "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1"}
    for key in list(env):
        if key.startswith(("BL_", "WORKLEASE_")) or key in ("GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"):
            env.pop(key)
    return env


def task_cmd():
    task = shutil.which("task")
    return [task] if task else ["mise", "exec", "task", "--", "task"]


class PrimaryBuildTest(unittest.TestCase):
    def test_committed_source_and_commit_keyed_cache(self):
        with tempfile.TemporaryDirectory(prefix="bl-wrapper-test-") as directory:
            root = Path(directory)
            env = clean_env()

            def run(*args, check=True):
                return subprocess.run(args, cwd=root, env=env, text=True, capture_output=True, check=check)

            run("git", "init", "-b", "main")
            run("git", "config", "user.name", "Test")
            run("git", "config", "user.email", "test@example.invalid")
            (root / "go.mod").write_text("module test.invalid/primary\n\ngo 1.27\n")
            (root / "cmd/bl").mkdir(parents=True)
            source = root / "cmd/bl/main.go"
            source.write_text('package main\nimport "fmt"\nfunc main() { fmt.Println("committed") }\n')
            run("git", "add", ".")
            run("git", "-c", "core.hooksPath=/dev/null", "commit", "-m", "initial")
            source.write_text("not valid Go; must not be built\n")
            self.assertEqual(run(sys.executable, str(WRAPPER)).stdout.strip(), "committed")
            builds = root / ".git/backlog-cli"
            first = {path.name for path in builds.iterdir() if path.is_dir()}
            # A task-state commit must reuse the build rather than add another binary.
            (root / "backlog").mkdir()
            (root / "backlog/BL-1.md").write_text("task\n")
            run("git", "add", "backlog")
            run("git", "-c", "core.hooksPath=/dev/null", "commit", "-m", "task")
            self.assertEqual(run(sys.executable, str(WRAPPER)).stdout.strip(), "committed")
            self.assertEqual({path.name for path in builds.iterdir() if path.is_dir()}, first)
            source.write_text('package main\nimport "fmt"\nfunc main() { fmt.Println("updated") }\n')
            run("git", "add", ".")
            run("git", "-c", "core.hooksPath=/dev/null", "commit", "-m", "update")
            self.assertEqual(run(sys.executable, str(WRAPPER)).stdout.strip(), "updated")
            self.assertEqual(len([path for path in builds.iterdir() if path.is_dir()]), 1)
            run("git", "checkout", "--detach")
            self.assertNotEqual(run(sys.executable, str(WRAPPER), check=False).returncode, 0)

    def test_linked_worktree_uses_caller_directory_and_primary_build(self):
        with tempfile.TemporaryDirectory(prefix="bl-wrapper-wt-test-") as directory:
            root = Path(directory) / "primary"
            wt = Path(directory) / "linked"
            root.mkdir()
            env = clean_env()

            def run(*args, cwd=root, check=True):
                return subprocess.run(args, cwd=cwd, env=env, text=True, capture_output=True, check=check)

            run("git", "init", "-b", "main")
            run("git", "config", "user.name", "Test")
            run("git", "config", "user.email", "test@example.invalid")
            (root / "go.mod").write_text("module test.invalid/primary\n\ngo 1.27\n")
            (root / "cmd/bl").mkdir(parents=True)
            (root / "cmd/bl/main.go").write_text(
                'package main\n'
                'import ("fmt"; "os"; "strings")\n'
                'func main() {\n'
                '    wd, _ := os.Getwd()\n'
                '    fmt.Printf("primary\\n%s\\n%s\\n", wd, strings.Join(os.Args[1:], " "))\n'
                '}\n'
            )
            (root / ".taskfiles").mkdir()
            shutil.copy2(BACKLOG_TASKFILE, root / ".taskfiles/backlog.yaml")
            (root / "scripts").mkdir()
            shutil.copy2(WRAPPER, root / "scripts/backlog-cli")
            (root / "Taskfile.dist.yaml").write_text(
                'version: "3"\nincludes:\n  backlog: .taskfiles/backlog.yaml\n'
            )
            run("git", "add", ".")
            run("git", "-c", "core.hooksPath=/dev/null", "commit", "-m", "initial")

            run("git", "worktree", "add", "-b", "bl-1-demo", str(wt))
            (wt / "cmd/bl/main.go").write_text(
                'package main\nimport "fmt"\nfunc main() { fmt.Println("worktree") }\n'
            )
            run("git", "add", "cmd/bl/main.go", cwd=wt)
            run("git", "-c", "core.hooksPath=/dev/null", "commit", "-m", "worktree change", cwd=wt)

            result = run(*task_cmd(), "backlog:cli", "--", "show", ".", cwd=wt)
            lines = result.stdout.strip().splitlines()
            self.assertEqual(lines[0], "primary")
            self.assertEqual(Path(lines[1]).resolve(), wt.resolve())
            self.assertEqual(lines[2], "show .")
            self.assertTrue((root / ".git/backlog-cli").is_dir())

            # task -d <worktree> from primary also runs bl in the target worktree.
            via_dir = run(*task_cmd(), "-d", str(wt), "backlog:cli", "--", "ac", "BL-1", cwd=root)
            via_dir_lines = via_dir.stdout.strip().splitlines()
            self.assertEqual(via_dir_lines[0], "primary")
            self.assertEqual(Path(via_dir_lines[1]).resolve(), wt.resolve())
            self.assertEqual(via_dir_lines[2], "ac BL-1")


if __name__ == "__main__":
    unittest.main()
