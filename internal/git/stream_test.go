package git

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func initTestRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", "hello.txt")
	run("commit", "-m", "initial")
	head := run("rev-parse", "HEAD")
	return dir, head
}

// Catches Stream / StreamIO failing to pipe stdout/stdin or hanging on early stop.
func TestStreamAndStreamIO(t *testing.T) {
	dir, head := initTestRepo(t)

	var got string
	err := Stream(context.Background(), dir, func(r io.Reader) error {
		b, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		got = strings.TrimSpace(string(b))
		return nil
	}, "rev-parse", "HEAD")
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if got != head {
		t.Fatalf("Stream HEAD = %q, want %q", got, head)
	}

	// Early stop sentinel cancels git cleanly without SIGPIPE noise.
	stopErr := errors.New("stop early")
	err = Stream(context.Background(), dir, func(r io.Reader) error {
		return stopErr
	}, "log", "--format=%H")
	if !errors.Is(err, stopErr) {
		t.Fatalf("early stop err = %v, want %v", err, stopErr)
	}

	// StreamIO with git cat-file --batch.
	var header string
	err = StreamIO(context.Background(), dir, func(stdin io.WriteCloser, stdout io.Reader) error {
		if _, err := io.WriteString(stdin, head+"\n"); err != nil {
			return err
		}
		_ = stdin.Close()
		br := bufio.NewReader(stdout)
		line, err := br.ReadString('\n')
		if err != nil {
			return err
		}
		header = strings.TrimSpace(line)
		_, _ = io.Copy(io.Discard, br)
		return nil
	}, "cat-file", "--batch")
	if err != nil {
		t.Fatalf("StreamIO: %v", err)
	}
	if !strings.HasPrefix(header, head+" commit ") {
		t.Fatalf("cat-file header = %q, want prefix %q", header, head+" commit ")
	}

	// Caller-supplied deadline is honoured.
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := Stream(expired, dir, func(r io.Reader) error { return nil }, "rev-parse", "HEAD"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expired Stream err = %v, want DeadlineExceeded", err)
	}
}
