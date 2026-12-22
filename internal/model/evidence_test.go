package model_test

import (
	"bytes"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/brettinternet/backlog/internal/model"
)

func TestParseEvidenceGrammar(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want model.EvidenceProof
		ok   bool
	}{
		{name: "empty", raw: "", ok: false},
		{name: "whitespace only", raw: "   ", ok: false},
		{
			name: "plain text",
			raw:  "published at https://example.com/releases/1.4",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "published at https://example.com/releases/1.4"},
			ok:   true,
		},
		{
			name: "ran with commit",
			raw:  "ran 3ff4dea0c1b2: go test ./internal/tui -run TestHeldKey",
			want: model.EvidenceProof{Kind: model.EvidenceRan, Commit: "3ff4dea0c1b2", Command: "go test ./internal/tui -run TestHeldKey"},
			ok:   true,
		},
		{
			name: "ran with commit and note",
			raw:  "ran 3ff4dea0c1b2: go test ./internal/tui -run TestHeldKey # p95 9.8 ms",
			want: model.EvidenceProof{Kind: model.EvidenceRan, Commit: "3ff4dea0c1b2", Command: "go test ./internal/tui -run TestHeldKey", Note: "p95 9.8 ms"},
			ok:   true,
		},
		{
			name: "ran with full 40-char commit",
			raw:  "ran 3ff4dea0c1b23ff4dea0c1b23ff4dea0c1b23ff4: task ci",
			want: model.EvidenceProof{Kind: model.EvidenceRan, Commit: "3ff4dea0c1b23ff4dea0c1b23ff4dea0c1b23ff4", Command: "task ci"},
			ok:   true,
		},
		{
			name: "ran without commit",
			raw:  "ran: go test ./...",
			want: model.EvidenceProof{Kind: model.EvidenceRan, Command: "go test ./..."},
			ok:   true,
		},
		{
			name: "ran without commit with note",
			raw:  "ran: go test ./... # ok",
			want: model.EvidenceProof{Kind: model.EvidenceRan, Command: "go test ./...", Note: "ok"},
			ok:   true,
		},
		{
			name: "ran with hash inside single-quoted arg and note",
			raw:  "ran 3ff4dea0c1b2: printf '%s\\n' 'a # b' # checked #2",
			want: model.EvidenceProof{Kind: model.EvidenceRan, Commit: "3ff4dea0c1b2", Command: "printf '%s\\n' 'a # b'", Note: "checked #2"},
			ok:   true,
		},
		{
			name: "ran with escaped single quote and hash inside arg beside note",
			raw:  `ran 3ff4dea0c1b2: echo 'it'\''s # here' # real note`,
			want: model.EvidenceProof{Kind: model.EvidenceRan, Commit: "3ff4dea0c1b2", Command: `echo 'it'\''s # here'`, Note: "real note"},
			ok:   true,
		},
		{
			name: "claimed with commit",
			raw:  "claimed 3ff4dea0c1b2: tour step 4",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Commit: "3ff4dea0c1b2", Note: "tour step 4"},
			ok:   true,
		},
		// Malformed lines starting with ran or claimed must fall back to plain claimed text.
		{
			name: "ran bare word",
			raw:  "ran",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran"},
			ok:   true,
		},
		{
			name: "ran space before colon",
			raw:  "ran : go test ./...",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran : go test ./..."},
			ok:   true,
		},
		{
			name: "ran missing space after colon",
			raw:  "ran:go test ./...",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran:go test ./..."},
			ok:   true,
		},
		{
			name: "ran commit missing space after colon",
			raw:  "ran 3ff4dea0c1b2:go test ./...",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran 3ff4dea0c1b2:go test ./..."},
			ok:   true,
		},
		{
			name: "ran short commit",
			raw:  "ran 3ff4dea0c1b: go test ./...",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran 3ff4dea0c1b: go test ./..."},
			ok:   true,
		},
		{
			name: "ran uppercase commit",
			raw:  "ran 3FF4DEA0C1B2: go test ./...",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran 3FF4DEA0C1B2: go test ./..."},
			ok:   true,
		},
		{
			name: "ran non-hex commit",
			raw:  "ran 3ff4dea0c1bz: go test ./...",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran 3ff4dea0c1bz: go test ./..."},
			ok:   true,
		},
		{
			name: "ran over 64 hex commit",
			raw:  "ran " + strings.Repeat("a", 65) + ": go test",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran " + strings.Repeat("a", 65) + ": go test"},
			ok:   true,
		},
		{
			name: "ran empty command",
			raw:  "ran: ",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran: "},
			ok:   true,
		},
		{
			name: "ran commit empty command",
			raw:  "ran 3ff4dea0c1b2: ",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran 3ff4dea0c1b2: "},
			ok:   true,
		},
		{
			name: "ran leading space before command",
			raw:  "ran:  echo ok",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran:  echo ok"},
			ok:   true,
		},
		{
			name: "ran prose starting with ran",
			raw:  "ran the test suite and everything passed",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "ran the test suite and everything passed"},
			ok:   true,
		},
		{
			name: "claimed bare word",
			raw:  "claimed",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "claimed"},
			ok:   true,
		},
		{
			name: "claimed without commit",
			raw:  "claimed: tour step 4",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "claimed: tour step 4"},
			ok:   true,
		},
		{
			name: "claimed short commit",
			raw:  "claimed 3ff4dea0c1b: tour step 4",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "claimed 3ff4dea0c1b: tour step 4"},
			ok:   true,
		},
		{
			name: "claimed uppercase commit",
			raw:  "claimed 3FF4DEA0C1B2: tour step 4",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "claimed 3FF4DEA0C1B2: tour step 4"},
			ok:   true,
		},
		{
			name: "claimed empty text",
			raw:  "claimed 3ff4dea0c1b2:   ",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "claimed 3ff4dea0c1b2:   "},
			ok:   true,
		},
		{
			name: "claimed prose",
			raw:  "claimed by reviewer in PR #42",
			want: model.EvidenceProof{Kind: model.EvidenceClaimed, Note: "claimed by reviewer in PR #42"},
			ok:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := model.ParseEvidence(tc.raw)
			if ok != tc.ok {
				t.Fatalf("ParseEvidence(%q) ok=%v, want %v (got %+v)", tc.raw, ok, tc.ok, got)
			}
			if got != tc.want {
				t.Fatalf("ParseEvidence(%q) = %+v, want %+v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestQuoteCommandPOSIXRoundTripAndLimits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell round-trip requires sh")
	}

	args := []string{
		"cmd",
		"",
		"with spaces",
		`double "quoted"`,
		"single 'quoted'",
		"'",
		"a # b",
		"#leading",
		"it's # tricky",
		"café 日本語",
		"plain_@%+=:,./-09AZ",
	}
	quoted, err := model.QuoteCommand(args)
	if err != nil {
		t.Fatalf("QuoteCommand: %v", err)
	}

	// Verify round-trip through FormatRanEvidence + ParseEvidence with a note.
	line := model.FormatRanEvidence("3ff4dea0c1b299998888", quoted, "note # with hash")
	proof, ok := model.ParseEvidence(line)
	if !ok || proof.Kind != model.EvidenceRan || proof.Commit != "3ff4dea0c1b2" || proof.Command != quoted || proof.Note != "note # with hash" {
		t.Fatalf("round-trip ParseEvidence(%q) = %+v, ok=%v", line, proof, ok)
	}

	// Verify POSIX sh parses proof.Command back to the exact original arguments.
	script := `set -- ` + proof.Command + `; for a in "$@"; do printf '%s\0' "$a"; done`
	out, err := exec.Command("sh", "-c", script).Output()
	if err != nil {
		t.Fatalf("sh parse failed: %v", err)
	}
	parts := bytes.Split(out, []byte{0})
	if len(parts) == 0 || len(parts[len(parts)-1]) != 0 {
		t.Fatalf("unexpected NUL framing: %q", out)
	}
	parts = parts[:len(parts)-1]
	got := make([]string, len(parts))
	for i, p := range parts {
		got[i] = string(p)
	}
	if !slices.Equal(got, args) {
		t.Fatalf("POSIX shell arguments = %#v, want %#v (quoted: %s)", got, args, quoted)
	}

	// Control characters must be refused.
	for _, bad := range [][]string{
		{"echo", "line1\nline2"},
		{"echo", "cr\rhere"},
		{"echo", "tab\there"},
		{"echo", "esc\x1b[31m"},
		{"echo", "nul\x00byte"},
		{"echo", "del\x7f"},
	} {
		if _, err := model.QuoteCommand(bad); err == nil {
			t.Errorf("QuoteCommand(%q) succeeded, want error for control character", bad)
		}
	}

	// Over 1 KiB once quoted must be refused; exactly 1 KiB must succeed.
	exact := []string{"echo", strings.Repeat("a", model.MaxEvidenceCommandBytes-len("echo "))}
	if q, err := model.QuoteCommand(exact); err != nil || len(q) != model.MaxEvidenceCommandBytes {
		t.Fatalf("exact 1 KiB command failed: len=%d err=%v", len(q), err)
	}
	over := []string{"echo", strings.Repeat("a", model.MaxEvidenceCommandBytes-len("echo ")+1)}
	if _, err := model.QuoteCommand(over); err == nil {
		t.Fatal("over 1 KiB command succeeded, want error")
	}
	// Quoting expansion past 1 KiB must also be refused.
	expanded := []string{"echo", strings.Repeat("'", 300)}
	if _, err := model.QuoteCommand(expanded); err == nil {
		t.Fatal("quoting-expanded >1 KiB command succeeded, want error")
	}
}
