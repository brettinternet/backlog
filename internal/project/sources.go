package project

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/brettinternet/backlog/internal/filelock"
	"go.yaml.in/yaml/v3"
)

// ErrDuplicateSource is returned by AddSource when a source with the same ID
// is already declared in the config file.
var ErrDuplicateSource = errors.New("source already exists")

var (
	sourcePrefixPattern  = regexp.MustCompile(`^[A-Z][A-Z0-9]*$`)
	sourceCloudIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]+$`)
)

// ValidateSource validates and normalizes a SourceConfig for guided setup
// (native, github, linear, or jira).
func ValidateSource(src SourceConfig) (SourceConfig, error) {
	src.ID = strings.TrimSpace(src.ID)
	src.Type = strings.TrimSpace(src.Type)
	src.Path = strings.TrimSpace(src.Path)
	src.Prefix = strings.TrimSpace(src.Prefix)
	src.Account = strings.TrimSpace(src.Account)
	src.Host = strings.TrimSpace(src.Host)
	src.Repo = strings.TrimSpace(src.Repo)
	src.Site = strings.TrimSpace(src.Site)
	src.Team = strings.TrimSpace(src.Team)
	src.Project = strings.TrimSpace(src.Project)
	src.JQL = strings.TrimSpace(src.JQL)
	src.CloudID = strings.TrimSpace(src.CloudID)

	if src.ID == "" {
		return SourceConfig{}, fmt.Errorf("source id is required")
	}
	if strings.ContainsAny(src.ID, " :\t\r\n/") {
		return SourceConfig{}, fmt.Errorf("source id %q must not contain spaces, colons, or slashes", src.ID)
	}
	if src.Type == "" {
		return SourceConfig{}, fmt.Errorf("source type is required (native, github, linear, or jira)")
	}
	if len(src.Run) > 0 {
		return SourceConfig{}, fmt.Errorf("run is not supported for %s sources", src.Type)
	}

	switch src.Type {
	case "native":
		if src.Path == "" {
			return SourceConfig{}, fmt.Errorf("native source requires --path")
		}
		if !sourcePrefixPattern.MatchString(src.Prefix) {
			return SourceConfig{}, fmt.Errorf("native source --prefix must match [A-Z][A-Z0-9]*")
		}
		if src.Account != "" || src.Host != "" || src.Repo != "" || src.Site != "" || src.Team != "" || src.Project != "" || src.JQL != "" || src.CloudID != "" || src.AllowWrites || src.GitHubProject != nil || len(src.StatusLabels) > 0 {
			return SourceConfig{}, fmt.Errorf("native source accepts only --id, --path, and --prefix")
		}
		cleaned := filepath.Clean(src.Path)
		if !filepath.IsAbs(cleaned) {
			cleaned = filepath.ToSlash(cleaned)
		}
		src.Path = cleaned
		return src, nil

	case "github":
		if !ownerRepo.MatchString(src.Repo) {
			return SourceConfig{}, fmt.Errorf("github source requires --repo in owner/repo format")
		}
		if src.Account == "" || strings.ContainsAny(src.Account, " \t\r\n") {
			return SourceConfig{}, fmt.Errorf("github source requires --account without whitespace")
		}
		if src.Host != "" && strings.ContainsAny(src.Host, "/\\ :@?#\t\r\n") {
			return SourceConfig{}, fmt.Errorf("github source --host %q must be a hostname without scheme or path", src.Host)
		}
		if src.Path != "" || src.Prefix != "" || src.Site != "" || src.Team != "" || src.Project != "" || src.JQL != "" || src.CloudID != "" || src.AllowWrites {
			return SourceConfig{}, fmt.Errorf("github source accepts only --id, --repo, --account, --host, and --status-label")
		}
		if len(src.StatusLabels) > 0 {
			seen := map[string]string{}
			for label, category := range src.StatusLabels {
				trimmed := strings.TrimSpace(label)
				folded := strings.ToLower(trimmed)
				switch {
				case trimmed == "":
					return SourceConfig{}, fmt.Errorf("status label name must not be empty")
				case folded == "open" || folded == "closed" || folded == "unknown":
					return SourceConfig{}, fmt.Errorf("status label %q shadows built-in GitHub status %q", label, folded)
				case seen[folded] != "":
					return SourceConfig{}, fmt.Errorf("status labels %q and %q are duplicates (GitHub labels are case-insensitive)", seen[folded], label)
				case !slices.Contains([]string{"backlog", "todo", "active", "done", "canceled"}, category):
					return SourceConfig{}, fmt.Errorf("status label %q has unknown category %q; use backlog, todo, active, done, or canceled", label, category)
				}
				seen[folded] = label
			}
		}
		return src, nil

	case "linear":
		if !isUUID(src.Site) {
			return SourceConfig{}, fmt.Errorf("linear source requires --site as an organization UUID")
		}
		if !isUUID(src.Team) {
			return SourceConfig{}, fmt.Errorf("linear source requires --team as a team UUID")
		}
		if src.Project != "" && !isUUID(src.Project) {
			return SourceConfig{}, fmt.Errorf("linear source --project must be a UUID")
		}
		if src.Account == "" || strings.ContainsAny(src.Account, " \t\r\n") {
			return SourceConfig{}, fmt.Errorf("linear source requires --account without whitespace")
		}
		if src.Path != "" || src.Prefix != "" || src.Host != "" || src.Repo != "" || src.JQL != "" || src.CloudID != "" || src.GitHubProject != nil || len(src.StatusLabels) > 0 {
			return SourceConfig{}, fmt.Errorf("linear source accepts only --id, --site, --team, --project, --account, and --allow-writes")
		}
		return src, nil

	case "jira":
		canonical := CanonicalJiraSite(src.Site)
		if canonical == "" {
			return SourceConfig{}, fmt.Errorf("jira source requires --site as https://<site>.atlassian.net")
		}
		src.Site = canonical
		if src.JQL == "" {
			return SourceConfig{}, fmt.Errorf("jira source requires non-empty --jql")
		}
		if src.Account == "" || strings.ContainsAny(src.Account, " \t\r\n") {
			return SourceConfig{}, fmt.Errorf("jira source requires --account without whitespace")
		}
		if src.CloudID != "" && !sourceCloudIDPattern.MatchString(src.CloudID) {
			return SourceConfig{}, fmt.Errorf("jira source --cloud-id %q must contain only letters, digits, and hyphens", src.CloudID)
		}
		if src.Path != "" || src.Prefix != "" || src.Host != "" || src.Repo != "" || src.Team != "" || src.Project != "" || src.GitHubProject != nil || len(src.StatusLabels) > 0 {
			return SourceConfig{}, fmt.Errorf("jira source accepts only --id, --site, --jql, --account, --cloud-id, and --allow-writes")
		}
		return src, nil

	default:
		return SourceConfig{}, fmt.Errorf("unsupported source type %q; use native, github, linear, or jira", src.Type)
	}
}

func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// AddSource appends a validated source declaration to a project config file
// (such as backlog.yaml) using an atomic minimal-diff edit that preserves
// existing comments and keys. It never writes credentials or grants trust.
func AddSource(path string, src SourceConfig) (SourceConfig, error) {
	src, err := ValidateSource(src)
	if err != nil {
		return SourceConfig{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return SourceConfig{}, err
	}
	unlock, err := filelock.LockDir(context.Background(), filepath.Dir(path))
	if err != nil {
		return SourceConfig{}, err
	}
	defer unlock()

	typ := reflect.TypeFor[Settings]()
	root, err := readConfig(path, typ)
	if err != nil {
		return SourceConfig{}, err
	}
	list := field(root, "sources")
	if list != nil && list.Kind == yaml.SequenceNode {
		for _, entry := range list.Content {
			if id := field(entry, "id"); id != nil && id.Value == src.ID {
				return SourceConfig{}, fmt.Errorf("%w: %q is already declared in %s", ErrDuplicateSource, src.ID, path)
			}
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return SourceConfig{}, err
	}
	eol := "\n"
	if bytes.Contains(raw, []byte("\r\n")) {
		eol = "\r\n"
	}
	lines := strings.SplitAfter(string(raw), "\n")
	encode := func(v any) string {
		var b bytes.Buffer
		enc := yaml.NewEncoder(&b)
		enc.SetIndent(2)
		_ = enc.Encode(v)
		_ = enc.Close()
		return strings.ReplaceAll(b.String(), "\n", eol)
	}

	var next string
	if list == nil {
		next = string(raw)
		if next != "" && !strings.HasSuffix(next, "\n") {
			next += eol
		}
		if strings.TrimSpace(next) == "" {
			next += "version: 1" + eol
		}
		next += "sources:" + eol + "  " + strings.ReplaceAll(strings.TrimSuffix(encode([]SourceConfig{src}), eol), eol, eol+"  ") + eol
	} else if list.Kind != yaml.SequenceNode {
		return SourceConfig{}, fmt.Errorf("%s: line %d: key sources: expected a sequence", path, list.Line)
	} else if list.Style&yaml.FlowStyle != 0 {
		var entries []SourceConfig
		if err = list.Decode(&entries); err != nil {
			return SourceConfig{}, err
		}
		entries = append(entries, src)
		start := byteOffset(lines, list.Line, list.Column)
		end := flowEnd(string(raw), start)
		if end < 0 {
			return SourceConfig{}, fmt.Errorf("cannot locate sources sequence in %s", path)
		}
		var node yaml.Node
		_ = node.Encode(entries)
		node.Style = yaml.FlowStyle
		next = string(raw[:start]) + strings.TrimSuffix(encode(&node), eol) + string(raw[end:])
	} else {
		start := nodeLastLine(list)
		indent := list.Column - 1
		replacement := strings.Repeat(" ", indent) + strings.ReplaceAll(strings.TrimSuffix(encode([]SourceConfig{src}), eol), eol, eol+strings.Repeat(" ", indent)) + eol
		prefix := strings.Join(lines[:start], "")
		if prefix != "" && !strings.HasSuffix(prefix, "\n") {
			prefix += eol
		}
		next = prefix + replacement + strings.Join(lines[start:], "")
	}

	var check yaml.Node
	if err = yaml.Unmarshal([]byte(next), &check); err != nil {
		return SourceConfig{}, err
	}
	if err = validateNode(check.Content[0], typ, "$"); err != nil {
		return SourceConfig{}, err
	}
	if err = validateSettings(check.Content[0]); err != nil {
		return SourceConfig{}, err
	}
	mode := os.FileMode(0644)
	if info, statErr := os.Stat(path); statErr == nil {
		mode = info.Mode()
	}
	if err := writeAtomic(path, []byte(next), mode); err != nil {
		return SourceConfig{}, err
	}
	return src, nil
}
