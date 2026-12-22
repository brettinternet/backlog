package model

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxEvidenceCommandBytes is the maximum byte length of a shell-quoted command
// recorded in a ran evidence line (docs/proof.md).
const MaxEvidenceCommandBytes = 1024

// EvidenceKind classifies an entry's evidence line (design.md D49).
type EvidenceKind string

const (
	EvidenceRan     EvidenceKind = "ran"
	EvidenceClaimed EvidenceKind = "claimed"
)

// EvidenceState reports whether stamped evidence still describes the item's
// linked changes (design.md D49).
type EvidenceState string

const (
	EvidenceCurrent EvidenceState = "current"
	EvidenceStale   EvidenceState = "stale"
	EvidenceUnknown EvidenceState = "unknown"
)

// EvidenceProof is the parsed form of a criterion's evidence line, plus
// derived state and independence when evaluated against linked changes and the
// local event log.
type EvidenceProof struct {
	Kind        EvidenceKind  `json:"kind"`
	Commit      string        `json:"commit,omitempty"`
	Command     string        `json:"command,omitempty"`
	Note        string        `json:"note,omitempty"`
	State       EvidenceState `json:"state,omitempty"`
	Reason      string        `json:"reason,omitempty"`
	Independent bool          `json:"independent,omitempty"`
}

// IsCommitHex reports whether s is 12 to 64 lowercase hexadecimal digits.
func IsCommitHex(s string) bool {
	if len(s) < 12 || len(s) > 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// ShortCommit returns the canonical 12-character lowercase hex prefix of
// commit, or "" when commit is not a valid commit ID.
func ShortCommit(commit string) string {
	if !IsCommitHex(commit) {
		return ""
	}
	return commit[:12]
}

// QuoteCommand formats argv as a single-line POSIX-shell-pasteable command.
// Each argument is single-quoted when empty or holding anything outside ASCII
// letters, digits, and _@%+=:,./-. Commands holding any control character or
// exceeding MaxEvidenceCommandBytes once quoted are refused.
func QuoteCommand(argv []string) (string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return "", fmt.Errorf("command must not be empty")
	}
	parts := make([]string, len(argv))
	for i, arg := range argv {
		if !utf8.ValidString(arg) {
			return "", fmt.Errorf("command argument %d is not valid UTF-8", i)
		}
		for _, r := range arg {
			if unicode.IsControl(r) {
				return "", fmt.Errorf("command must not contain control characters")
			}
		}
		parts[i] = quoteShellArg(arg)
	}
	quoted := strings.Join(parts, " ")
	if len(quoted) > MaxEvidenceCommandBytes {
		return "", fmt.Errorf("quoted command is %d bytes, exceeding the %d-byte limit", len(quoted), MaxEvidenceCommandBytes)
	}
	return quoted, nil
}

func quoteShellArg(arg string) string {
	if arg == "" {
		return "''"
	}
	if isSafeUnquotedArg(arg) {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

func isSafeUnquotedArg(arg string) bool {
	for i := range len(arg) {
		c := arg[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '_', '@', '%', '+', '=', ':', ',', '.', '/', '-':
			continue
		default:
			return false
		}
	}
	return true
}

// FormatRanEvidence formats an observed command run for an evidence line.
// command must already be quoted by QuoteCommand.
func FormatRanEvidence(commit, command, note string) string {
	var b strings.Builder
	if short := ShortCommit(commit); short != "" {
		b.WriteString("ran ")
		b.WriteString(short)
		b.WriteString(": ")
	} else {
		b.WriteString("ran: ")
	}
	b.WriteString(command)
	if note != "" {
		b.WriteString(" # ")
		b.WriteString(note)
	}
	return b.String()
}

// FormatClaimedEvidence formats caller-supplied evidence text, prefixing the
// canonical 12-character commit when one is present.
func FormatClaimedEvidence(commit, text string) string {
	if short := ShortCommit(commit); short != "" {
		return "claimed " + short + ": " + text
	}
	return text
}

// ParseEvidence parses one evidence line into its structured proof form.
// Empty evidence returns ok=false. Any non-empty line that does not match the
// ran or stamped claimed grammar exactly reads as plain claimed text.
func ParseEvidence(raw string) (EvidenceProof, bool) {
	if strings.TrimSpace(raw) == "" {
		return EvidenceProof{}, false
	}
	if rest, ok := strings.CutPrefix(raw, "ran: "); ok {
		if proof, matched := parseRanRest("", rest); matched {
			return proof, true
		}
		return EvidenceProof{Kind: EvidenceClaimed, Note: raw}, true
	}
	if rest, ok := strings.CutPrefix(raw, "ran "); ok {
		if commit, after, found := strings.Cut(rest, ": "); found && IsCommitHex(commit) {
			if proof, matched := parseRanRest(commit, after); matched {
				return proof, true
			}
		}
		return EvidenceProof{Kind: EvidenceClaimed, Note: raw}, true
	}
	if rest, ok := strings.CutPrefix(raw, "claimed "); ok {
		if commit, text, found := strings.Cut(rest, ": "); found && IsCommitHex(commit) && strings.TrimSpace(text) != "" {
			return EvidenceProof{Kind: EvidenceClaimed, Commit: commit, Note: text}, true
		}
		return EvidenceProof{Kind: EvidenceClaimed, Note: raw}, true
	}
	return EvidenceProof{Kind: EvidenceClaimed, Note: raw}, true
}

func parseRanRest(commit, rest string) (EvidenceProof, bool) {
	if rest == "" || rest[0] == ' ' {
		return EvidenceProof{}, false
	}
	command, note := splitRanNote(rest)
	if strings.TrimSpace(command) == "" {
		return EvidenceProof{}, false
	}
	return EvidenceProof{Kind: EvidenceRan, Commit: commit, Command: command, Note: note}, true
}

// splitRanNote splits "COMMAND # NOTE" at the first " # " outside single-quoted
// arguments (respecting POSIX '\” escapes outside quotes).
func splitRanNote(rest string) (command, note string) {
	inSingle := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if !inSingle && c == '\\' && i+1 < len(rest) {
			i++
			continue
		}
		if c == '\'' {
			inSingle = !inSingle
			continue
		}
		if !inSingle && strings.HasPrefix(rest[i:], " # ") {
			return rest[:i], rest[i+3:]
		}
	}
	return rest, ""
}
