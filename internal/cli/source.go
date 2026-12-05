package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/brettinternet/backlog/internal/project"
	urfave "github.com/urfave/cli/v3"
)

type sourceAddResult struct {
	Config            string               `json:"config"`
	UserConfig        string               `json:"userConfig"`
	Source            project.SourceConfig `json:"source"`
	AccountConfigured *bool                `json:"accountConfigured,omitempty"`
	AccountReady      *bool                `json:"accountReady,omitempty"`
	AccountStatus     *accountStatus       `json:"accountStatus,omitempty"`
	AccountSnippet    string               `json:"accountSnippet,omitempty"`
	TrustRequired     bool                 `json:"trustRequired"`
	NextSteps         []string             `json:"nextSteps"`
}

func sourceCommands(directory *string, out io.Writer) *urfave.Command {
	add := &urfave.Command{
		Name:        "add",
		Usage:       "Validate and add a source declaration to backlog.yaml",
		Description: sourceAddHelp,
		Flags: []urfave.Flag{
			&urfave.StringFlag{Name: "id", Required: true, Usage: "Unique source `ID`"},
			&urfave.StringFlag{Name: "type", Required: true, Usage: "Source type: native, github, linear, or jira"},
			&urfave.StringFlag{Name: "path", Usage: "Item directory for a native source"},
			&urfave.StringFlag{Name: "prefix", Usage: "Item ID prefix for a native source (for example BL)"},
			&urfave.StringFlag{Name: "account", Usage: "User config account `NAME` (github, linear, jira)"},
			&urfave.StringFlag{Name: "repo", Usage: "GitHub repository in `OWNER/REPO` format"},
			&urfave.StringFlag{Name: "host", Usage: "GitHub hostname (default: github.com)"},
			&urfave.StringSliceFlag{Name: "status-label", Usage: "GitHub label-to-category mapping as `LABEL=CATEGORY` (repeatable)"},
			&urfave.StringFlag{Name: "site", Aliases: []string{"org"}, Usage: "Linear organization UUID or Jira site URL (https://SITE.atlassian.net)"},
			&urfave.StringFlag{Name: "team", Usage: "Linear team UUID"},
			&urfave.StringFlag{Name: "project", Usage: "Optional Linear project UUID"},
			&urfave.StringFlag{Name: "jql", Usage: "Jira JQL scope query"},
			&urfave.StringFlag{Name: "cloud-id", Usage: "Optional Jira Atlassian cloud ID"},
			&urfave.BoolFlag{Name: "allow-writes", Usage: "Allow remote writes for a linear or jira source"},
		},
		Action: func(_ context.Context, cmd *urfave.Command) error {
			statusLabels, err := parseStatusLabels(cmd.StringSlice("status-label"))
			if err != nil {
				return err
			}
			src := project.SourceConfig{
				ID:           cmd.String("id"),
				Type:         cmd.String("type"),
				Path:         cmd.String("path"),
				Prefix:       cmd.String("prefix"),
				Account:      cmd.String("account"),
				Host:         cmd.String("host"),
				Repo:         cmd.String("repo"),
				Site:         cmd.String("site"),
				Team:         cmd.String("team"),
				Project:      cmd.String("project"),
				JQL:          cmd.String("jql"),
				CloudID:      cmd.String("cloud-id"),
				AllowWrites:  cmd.Bool("allow-writes"),
				StatusLabels: statusLabels,
			}
			normalized, err := project.ValidateSource(src)
			if err != nil {
				return &Error{Reason: "usage", Message: err.Error()}
			}
			discovery, err := project.Discover(*directory)
			if err != nil {
				return &Error{Reason: "invalid-config", Message: err.Error()}
			}
			if discovery.ControlRoot == "" {
				return &Error{Reason: "invalid-config", Message: "bl source add requires a Git repository"}
			}
			configPath := filepath.Join(discovery.ControlRoot, "backlog.yaml")
			added, err := project.AddSource(configPath, normalized)
			if err != nil {
				if errors.Is(err, project.ErrDuplicateSource) {
					return &Error{Reason: "rejected", Message: err.Error()}
				}
				return &Error{Reason: "invalid-config", Message: err.Error()}
			}
			if added.Type == "native" {
				resolvedPath := added.Path
				if !filepath.IsAbs(resolvedPath) {
					resolvedPath = filepath.Join(discovery.ControlRoot, resolvedPath)
				}
				if err := os.MkdirAll(resolvedPath, 0755); err != nil {
					return &Error{Reason: "internal", Message: err.Error()}
				}
			}
			cfg, err := loadConfig(cmd, *directory)
			if err != nil {
				return err
			}
			result := buildSourceAddResult(cfg, configPath, added)
			if cmd.Bool("json") {
				return success(out, "source add", result)
			}
			return writeSourceAddResult(out, result)
		},
	}
	return &urfave.Command{
		Name:     "source",
		Usage:    "Configure backlog sources in backlog.yaml",
		Category: categoryProject,
		Action:   groupHelp("use bl source add"),
		Commands: []*urfave.Command{add},
	}
}

func parseStatusLabels(entries []string) (map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(entries))
	for _, entry := range entries {
		label, category, ok := strings.Cut(entry, "=")
		label = strings.TrimSpace(label)
		category = strings.TrimSpace(category)
		if !ok || label == "" || category == "" {
			return nil, &Error{Reason: "usage", Message: fmt.Sprintf("invalid --status-label %q; use LABEL=CATEGORY", entry)}
		}
		out[label] = category
	}
	return out, nil
}

func buildSourceAddResult(cfg project.Config, configPath string, src project.SourceConfig) sourceAddResult {
	res := sourceAddResult{
		Config:     configPath,
		UserConfig: cfg.Paths.ConfigFile,
		Source:     src,
		NextSteps:  []string{},
	}
	if src.Type == "native" {
		res.NextSteps = append(res.NextSteps, "Run `bl doctor` to verify the configuration")
		return res
	}
	for i, configured := range cfg.Sources {
		if configured.ID == src.ID {
			res.TrustRequired = cfg.RequireTrusted(fmt.Sprintf("sources[%d]", i)) != nil
			break
		}
	}
	account, err := cfg.SourceAccount(src)
	if err != nil {
		configured, ready := false, false
		res.AccountConfigured = &configured
		res.AccountReady = &ready
		snippet, step := missingAccountGuidance(src, cfg.Paths.ConfigFile)
		res.AccountSnippet = snippet
		res.NextSteps = append(res.NextSteps, step)
	} else {
		configured := true
		res.AccountConfigured = &configured
		provider := account.Provider
		if provider == "" {
			provider = src.Type
		}
		status := accountStatusFor(oauthManager(cfg), provider, account, cfg.Paths.ConfigFile)
		ready := status.Ready
		res.AccountReady = &ready
		res.AccountStatus = &status
		if !status.Ready && status.Fix != "" {
			res.NextSteps = append(res.NextSteps, status.Fix)
		}
	}
	if res.TrustRequired {
		res.NextSteps = append(res.NextSteps, "Review and trust the source: `bl trust --show && bl trust`")
	}
	res.NextSteps = append(res.NextSteps, "Verify setup with `bl doctor`")
	return res
}

func missingAccountGuidance(src project.SourceConfig, configFile string) (snippet, step string) {
	switch src.Type {
	case "github":
		host := src.Host
		if host == "" {
			host = "github.com"
		}
		if host == "github.com" {
			snippet = fmt.Sprintf("accounts: {github: [{name: %s, host: github.com, user: YOUR_GITHUB_LOGIN, oauth: true}]}", src.Account)
			step = fmt.Sprintf("Add the GitHub account to %s, then run `bl auth login github %s`", configFile, src.Account)
		} else {
			snippet = fmt.Sprintf("accounts: {github: [{name: %s, host: %s, user: YOUR_GITHUB_LOGIN}]}", src.Account, host)
			step = fmt.Sprintf("Add the GitHub account to %s (with credential or env), then run `bl auth login github %s` or `bl auth status`", configFile, src.Account)
		}
	case "linear":
		snippet = fmt.Sprintf("accounts: {linear: [{name: %s, user: YOUR_LINEAR_USER_UUID, oauth: true}]}", src.Account)
		step = fmt.Sprintf("Add the Linear account to %s, then run `bl auth login linear %s`", configFile, src.Account)
	case "jira":
		snippet = fmt.Sprintf("accounts: {jira: [{name: %s, host: %s, user: YOUR_JIRA_ACCOUNT_ID, email: you@example.com, env: JIRA_API_TOKEN}]}", src.Account, src.Site)
		step = fmt.Sprintf("Add the Jira account to %s (with credential or env; Jira does not use OAuth), then run `bl auth status`", configFile)
	}
	return snippet, step
}

func writeSourceAddResult(out io.Writer, res sourceAddResult) error {
	if _, err := fmt.Fprintf(out, "Added %s source %q to %s.\n", res.Source.Type, res.Source.ID, res.Config); err != nil {
		return err
	}
	if res.AccountConfigured != nil {
		if !*res.AccountConfigured {
			if _, err := fmt.Fprintf(out, "Account: %q is not configured in %s.\n", res.Source.Account, res.UserConfig); err != nil {
				return err
			}
			if res.AccountSnippet != "" {
				if _, err := fmt.Fprintf(out, "  %s\n", res.AccountSnippet); err != nil {
					return err
				}
			}
		} else if res.AccountStatus != nil {
			state := "ready"
			if !res.AccountStatus.Ready {
				state = "not ready"
			}
			if _, err := fmt.Fprintf(out, "Account: %s (%s: %s)\n", res.AccountStatus.Account, state, res.AccountStatus.State); err != nil {
				return err
			}
		}
	}
	if len(res.NextSteps) > 0 {
		if _, err := fmt.Fprintln(out, "Next steps:"); err != nil {
			return err
		}
		for i, step := range res.NextSteps {
			if _, err := fmt.Fprintf(out, "  %d. %s\n", i+1, step); err != nil {
				return err
			}
		}
	}
	return nil
}
