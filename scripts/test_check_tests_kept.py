"""Tests for scripts/check-tests-kept: dropped Go tests and added skip calls."""

import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

SCRIPT = Path(__file__).with_name("check-tests-kept").resolve()


def _clean_git_env() -> dict[str, str]:
    env = {**os.environ, "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1"}
    for key in list(env):
        if key in ("GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE"):
            env.pop(key)
    return env


class _GitRepo:
    def __init__(self, root: Path):
        self.root = root
        self.root.mkdir(parents=True, exist_ok=True)
        self.env = _clean_git_env()
        self.git("init", "-b", "main")
        self.git("config", "user.name", "Test")
        self.git("config", "user.email", "test@example.invalid")

    def git(self, *args: str, cwd: Path | None = None) -> subprocess.CompletedProcess:
        return subprocess.run(
            ["git", *args],
            cwd=cwd or self.root,
            env=self.env,
            text=True,
            capture_output=True,
            check=True,
        )

    def write(self, relpath: str, content: str, root: Path | None = None) -> Path:
        target = (root or self.root) / relpath
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_text(content)
        return target

    def commit_all(self, message: str, cwd: Path | None = None) -> None:
        self.git("add", "-A", cwd=cwd)
        self.git("-c", "core.hooksPath=/dev/null", "commit", "-m", message, cwd=cwd)

    def run_check(self, *args: str, cwd: Path | None = None) -> subprocess.CompletedProcess:
        return subprocess.run(
            [sys.executable, str(SCRIPT), *args],
            cwd=cwd or self.root,
            env=self.env,
            text=True,
            capture_output=True,
        )


class CheckTestsKeptTests(unittest.TestCase):
    def test_dropped_test_benchmark_fuzz_and_duplicate_across_packages(self):
        with tempfile.TemporaryDirectory(prefix="bl-tests-kept-") as directory:
            repo = _GitRepo(Path(directory))
            repo.write(
                "pkg1/a_test.go",
                "package pkg1\n"
                "import \"testing\"\n"
                "func TestAlpha(t *testing.T) {}\n"
                "func TestShared(t *testing.T) {}\n"
                "func BenchmarkSpeed(b *testing.B) {}\n"
                "func FuzzParse(f *testing.F) {}\n",
            )
            repo.write(
                "pkg2/b_test.go",
                "package pkg2\n"
                "import \"testing\"\n"
                "func TestShared(t *testing.T) {}\n",
            )
            repo.commit_all("initial")

            repo.git("checkout", "-b", "feature")
            # Drop TestAlpha, BenchmarkSpeed, FuzzParse, and one of the two TestShared functions.
            repo.write(
                "pkg1/a_test.go",
                "package pkg1\n"
                "import \"testing\"\n"
                "func TestAdded(t *testing.T) {}\n",
            )
            repo.commit_all("drop tests")

            res = repo.run_check()
            self.assertNotEqual(res.returncode, 0)
            lines = res.stdout.strip().splitlines()
            self.assertEqual(len(lines), 4, res.stdout)
            joined = "\n".join(lines)
            for name in ("TestAlpha", "TestShared", "BenchmarkSpeed", "FuzzParse"):
                self.assertIn(name, joined)

    def test_renamed_and_moved_test_files_pass(self):
        with tempfile.TemporaryDirectory(prefix="bl-tests-kept-rename-") as directory:
            repo = _GitRepo(Path(directory))
            original = (
                "package pkg\n"
                "import \"testing\"\n"
                "func TestOne(t *testing.T) { t.Skip(\"existing\") }\n"
                "func TestTwo(t *testing.T) {}\n"
            )
            repo.write("pkg/old_test.go", original)
            repo.commit_all("initial")

            repo.git("checkout", "-b", "rename")
            repo.git("mv", "pkg/old_test.go", "pkg/new_test.go")
            repo.commit_all("rename test file")

            res = repo.run_check()
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)
            self.assertEqual(res.stdout, "")

            # Splitting TestTwo into another file also keeps multiset counts intact.
            repo.write(
                "pkg/new_test.go",
                "package pkg\n"
                "import \"testing\"\n"
                "func TestOne(t *testing.T) { t.Skip(\"existing\") }\n",
            )
            repo.write(
                "pkg/split_test.go",
                "package pkg\n"
                "import \"testing\"\n"
                "func TestTwo(t *testing.T) {}\n",
            )
            repo.commit_all("split test file")

            res = repo.run_check()
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)

    def test_added_skip_calls_detected_and_comments_strings_ignored(self):
        with tempfile.TemporaryDirectory(prefix="bl-tests-kept-skip-") as directory:
            repo = _GitRepo(Path(directory))
            repo.write(
                "pkg/a_test.go",
                "package pkg\n"
                "import \"testing\"\n"
                "// func TestCommentedOut(t *testing.T) {}\n"
                "func TestKeep(t *testing.T) {\n"
                "    _ = t.Skipped()\n"
                "}\n",
            )
            repo.commit_all("initial")

            repo.git("checkout", "-b", "comments-only")
            # Mentions inside comments, interpreted strings, raw strings, and rune literals must pass.
            repo.write(
                "pkg/a_test.go",
                "package pkg\n"
                "import \"testing\"\n"
                "func TestKeep(t *testing.T) {\n"
                "    // t.Skip(\"in line comment\")\n"
                "    /* b.Skipf(\"in block comment\") */\n"
                "    _ = \"f.SkipNow()\"\n"
                "    _ = `tb.Skip(\"in raw string\")`\n"
                "    _ = '\"'\n"
                "    _ = t.Skipped()\n"
                "}\n",
            )
            repo.commit_all("comments and strings only")

            res = repo.run_check()
            self.assertEqual(res.returncode, 0, res.stdout + res.stderr)

            # Now add real Skip/Skipf/SkipNow calls on t, b, f, tb.
            repo.write(
                "pkg/a_test.go",
                "package pkg\n"
                "import \"testing\"\n"
                "func TestKeep(t *testing.T) {\n"
                "    t.Skip(\"nope\")\n"
                "}\n"
                "func BenchmarkKeep(b *testing.B) {\n"
                "    b.Skipf(\"%s\", \"nope\")\n"
                "}\n"
                "func FuzzKeep(f *testing.F) {\n"
                "    f.SkipNow()\n"
                "}\n"
                "func helper(tb testing.TB) {\n"
                "    tb.Skip(\"helper\")\n"
                "}\n",
            )
            repo.commit_all("add skips")

            res = repo.run_check()
            self.assertNotEqual(res.returncode, 0)
            lines = res.stdout.strip().splitlines()
            self.assertEqual(len(lines), 4, res.stdout)
            joined = "\n".join(lines)
            for call in ("t.Skip", "b.Skipf", "f.SkipNow", "tb.Skip"):
                self.assertIn(call, joined)

    def test_works_from_subdirectory_and_linked_worktree(self):
        with tempfile.TemporaryDirectory(prefix="bl-tests-kept-wt-") as directory:
            base = Path(directory)
            repo = _GitRepo(base / "primary")
            repo.write(
                "pkg/sub/a_test.go",
                "package sub\nimport \"testing\"\nfunc TestWorktree(t *testing.T) {}\n",
            )
            repo.commit_all("initial")

            worktree = base / "linked"
            repo.git("worktree", "add", "-b", "wt-branch", str(worktree), "main")
            repo.write(
                "pkg/sub/a_test.go",
                "package sub\nimport \"testing\"\n",
                root=worktree,
            )
            repo.commit_all("drop in worktree", cwd=worktree)

            # Uncommitted restore in working tree must not hide the committed drop.
            repo.write(
                "pkg/sub/a_test.go",
                "package sub\nimport \"testing\"\nfunc TestWorktree(t *testing.T) {}\n",
                root=worktree,
            )

            res = repo.run_check("--base", "main", cwd=worktree / "pkg/sub")
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("TestWorktree", res.stdout)

    def test_help_notes_weakened_assertions_limitation(self):
        res = subprocess.run(
            [sys.executable, str(SCRIPT), "--help"],
            text=True,
            capture_output=True,
            check=True,
        )
        self.assertIn("weakened", res.stdout.lower())


if __name__ == "__main__":
    unittest.main()
