package project

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"go.yaml.in/yaml/v3"
)

// Settings is the shared, non-secret project configuration vocabulary. Loading
// these declarations never executes a program or contacts a source.
type Settings struct {
	Version      int                `yaml:"version,omitempty" json:"version"`
	Git          GitConfig          `yaml:"git,omitempty" json:"git"`
	Root         string             `yaml:"root,omitempty" json:"root,omitempty"`
	Project      ProjectConfig      `yaml:"project,omitempty" json:"project"`
	UI           UIConfig           `yaml:"ui,omitempty" json:"ui"`
	Sources      []SourceConfig     `yaml:"sources,omitempty" json:"sources,omitempty"`
	Statuses     []StatusConfig     `yaml:"statuses,omitempty" json:"statuses,omitempty"`
	Workflow     WorkflowConfig     `yaml:"workflow,omitempty" json:"workflow"`
	Milestones   []Milestone        `yaml:"milestones,omitempty" json:"milestones,omitempty"`
	Labels       []string           `yaml:"labels,omitempty" json:"labels,omitempty"`
	Ready        ReadyConfig        `yaml:"ready,omitempty" json:"ready"`
	Defaults     DefaultsConfig     `yaml:"defaults,omitempty" json:"defaults"`
	Views        []ViewConfig       `yaml:"views,omitempty" json:"views,omitempty"`
	Coordination CoordinationConfig `yaml:"coordination,omitempty" json:"coordination"`
	Hooks        []HookConfig       `yaml:"hooks,omitempty" json:"hooks,omitempty"`
	Actions      []ActionConfig     `yaml:"actions,omitempty" json:"actions,omitempty"`
	// Agents is honored only from built-ins and user config (design.md D40).
	Agents   map[string]AgentConfig `yaml:"agents,omitempty" json:"agents,omitempty"`
	History  HistoryConfig          `yaml:"history,omitempty" json:"history"`
	Changes  ChangesConfig          `yaml:"changes,omitempty" json:"changes"`
	Tours    ToursConfig            `yaml:"tours,omitempty" json:"tours"`
	Evidence EvidenceConfig         `yaml:"evidence,omitempty" json:"evidence"`
	Stats    StatsConfig            `yaml:"stats,omitempty" json:"stats"`
	// Contact adds or disables contact resolvers by name; like Agents, it is
	// honored only from user config (design.md D40).
	Contact map[string]ContactResolver `yaml:"contact,omitempty" json:"contact,omitempty"`
}

// ContactResolver is a user contact resolver's argv, or Disabled for false,
// which turns off the built-in resolver of that name.
type ContactResolver struct {
	Argv     []string
	Disabled bool
}

func (r *ContactResolver) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!bool" && node.Value == "false" {
		*r = ContactResolver{Disabled: true}
		return nil
	}
	var argv []string
	if err := node.Decode(&argv); err != nil || len(argv) == 0 {
		return fmt.Errorf("line %d: contact resolver must be a nonempty argv or false", node.Line)
	}
	*r = ContactResolver{Argv: argv}
	return nil
}

func (r ContactResolver) MarshalJSON() ([]byte, error) {
	if r.Disabled {
		return []byte("false"), nil
	}
	return json.Marshal(r.Argv)
}

// HistoryConfig chooses where handoffs go and the commit trailer that ties a
// commit to an item (design.md D40).
type HistoryConfig struct {
	// Handoff is local (the default) or comment, which also posts each
	// handoff as a comment on the item.
	Handoff       string `yaml:"handoff,omitempty" json:"handoff,omitempty"`
	CommitTrailer string `yaml:"commitTrailer,omitempty" json:"commitTrailer,omitempty"`
}

// ChangesConfig chooses where linked changes come from (design.md D43): Git
// reads local branches, worktrees, and landed commits; Forges list pull
// requests. Without Forges, a GitHub origin with exactly one account for its
// host is the forge.
type ChangesConfig struct {
	Git    bool          `yaml:"git" json:"git"`
	Forges []ForgeConfig `yaml:"forges,omitempty" json:"forges,omitempty"`
}

// ToursConfig opts a project in to agent-written tours (design.md D43).
// Mode is off (the default), suggest, which asks agents for a tour of each
// open change at one of Stages, or require, which also refuses done until each
// has a tour for its current head.
type ToursConfig struct {
	Mode   string   `yaml:"mode,omitempty" json:"mode"`
	Stages []string `yaml:"stages,omitempty" json:"stages"`
}

// EvidenceConfig opts a project in to suggesting or requiring current evidence
// before done (design.md D49). Mode is off (the default), suggest, which asks
// agents for current evidence and returns evidenceRequest on done, or require,
// which also refuses moving into a done-category status while a checked
// non-Human entry's evidence is missing or not current.
type EvidenceConfig struct {
	Mode string `yaml:"mode,omitempty" json:"mode"`
}

// StatsConfig configures read-only stats reporting (design.md D48).
type StatsConfig struct {
	Activity StatsActivityConfig `yaml:"activity,omitempty" json:"activity"`
}

// StatsActivityConfig configures the Git Activity stats panel.
// Exclude lists slash-normalized glob patterns (including ** wildcards)
// excluded from added/removed line counts without dropping commit counts.
type StatsActivityConfig struct {
	Exclude []string `yaml:"exclude,omitempty" json:"exclude,omitempty"`
}

// ForgeConfig is a repository whose pull requests link to items. Account
// names a configured account, as a source's does.
type ForgeConfig struct {
	Type    string `yaml:"type" json:"type"`
	Host    string `yaml:"host,omitempty" json:"host,omitempty"`
	Repo    string `yaml:"repo" json:"repo"`
	Account string `yaml:"account,omitempty" json:"account,omitempty"`
}

// AgentConfig detects an agent kind: Session names the environment variable
// whose presence detects it and holds its harness session ID. Resume and Fork
// reopen a recorded session; Detach runs them in the background (BL-138).
type AgentConfig struct {
	Session string   `yaml:"session,omitempty" json:"session,omitempty"`
	Resume  []string `yaml:"resume,omitempty" json:"resume,omitempty"`
	Fork    []string `yaml:"fork,omitempty" json:"fork,omitempty"`
	Detach  bool     `yaml:"detach,omitempty" json:"detach,omitempty"`
}

// SprintCapable reports whether any configured source can supply sprints.
func (s Settings) SprintCapable() bool {
	return slices.ContainsFunc(s.Sources, SourceConfig.Sprints)
}

// Sprints reports whether the source can supply sprints: Linear and Jira
// always can; a GitHub source needs a Projects v2 binding, since plain Issues
// have no iteration concept.
func (c SourceConfig) Sprints() bool {
	return c.Type == "linear" || c.Type == "jira" || c.Type == "github" && c.GitHubProject != nil
}

type GitConfig struct {
	AutoCommit bool `yaml:"autoCommit,omitempty" json:"autoCommit"`
}
type ProjectConfig struct {
	ID   string `yaml:"id,omitempty" json:"id"`
	Name string `yaml:"name,omitempty" json:"name,omitempty"`
}
type SourceConfig struct {
	ID                      string               `yaml:"id" json:"id"`
	Type                    string               `yaml:"type" json:"type"`
	Path                    string               `yaml:"path,omitempty" json:"path,omitempty"`
	Prefix                  string               `yaml:"prefix,omitempty" json:"prefix,omitempty"`
	Team                    string               `yaml:"team,omitempty" json:"team,omitempty"`
	Account                 string               `yaml:"account,omitempty" json:"account,omitempty"`
	Site                    string               `yaml:"site,omitempty" json:"site,omitempty"`
	Project                 string               `yaml:"project,omitempty" json:"project,omitempty"`
	Host                    string               `yaml:"host,omitempty" json:"host,omitempty"`
	Repo                    string               `yaml:"repo,omitempty" json:"repo,omitempty"`
	Run                     []string             `yaml:"run,omitempty" json:"run,omitempty"`
	GitHubProject           *GitHubProjectConfig `yaml:"githubProject,omitempty" json:"githubProject,omitempty"`
	StatusLabels            map[string]string    `yaml:"statusLabels,omitempty" json:"statusLabels,omitempty"`
	JQL                     string               `yaml:"jql,omitempty" json:"jql,omitempty"`
	CloudID                 string               `yaml:"cloudId,omitempty" json:"cloudId,omitempty"`
	HardLinkTypes           []string             `yaml:"hardLinkTypes,omitempty" json:"hardLinkTypes,omitempty"`
	UnsuccessfulResolutions []string             `yaml:"unsuccessfulResolutions,omitempty" json:"unsuccessfulResolutions,omitempty"`
	AllowWrites             bool                 `yaml:"allowWrites,omitempty" json:"allowWrites,omitempty"`
	// Statuses optionally narrows the configured statuses a source without
	// provider status choices accepts (design.md D35).
	Statuses []string `yaml:"statuses,omitempty" json:"statuses,omitempty"`
}

// GitHubProjectConfig binds immutable provider IDs, not mutable display names.
type GitHubProjectConfig struct {
	Owner       string            `yaml:"owner" json:"owner"`
	Number      int               `yaml:"number" json:"number"`
	ID          string            `yaml:"id" json:"id"`
	FieldID     string            `yaml:"fieldId" json:"fieldId"`
	Options     map[string]string `yaml:"options" json:"options"`
	AllowWrites bool              `yaml:"allowWrites,omitempty" json:"allowWrites,omitempty"`
	// IterationFieldID optionally names the ProjectV2IterationField to use for
	// sprints. Unset autodetects the single iteration field present; a project
	// with none is not sprint-capable, and several with no configured choice
	// is a refusal, not a guess.
	IterationFieldID string `yaml:"iterationFieldId,omitempty" json:"iterationFieldId,omitempty"`
}
type StatusConfig struct {
	Key      string `yaml:"key" json:"key"`
	Name     string `yaml:"name" json:"name"`
	Category string `yaml:"category" json:"category"`
	// Includes lists other sources' status keys shown, queried, and written
	// through this entry. Items keep their own key (design.md D36).
	Includes []string `yaml:"includes,omitempty" json:"includes,omitempty"`
}

// StatusEntry returns the configured status entry key covers: the entry with
// that key, else the entry that includes it, else key itself.
func (s Settings) StatusEntry(key string) string {
	for _, status := range s.Statuses {
		if status.Key == key {
			return key
		}
	}
	for _, status := range s.Statuses {
		if slices.Contains(status.Includes, key) {
			return status.Key
		}
	}
	return key
}

// StatusMembers returns the entry key followed by the keys it includes, or
// nil when key isn't a configured entry.
func (s Settings) StatusMembers(key string) []string {
	for _, status := range s.Statuses {
		if status.Key == key {
			return append([]string{key}, status.Includes...)
		}
	}
	return nil
}

type WorkflowConfig struct {
	Start string `yaml:"start,omitempty" json:"start,omitempty"`
	Done  string `yaml:"done,omitempty" json:"done,omitempty"`
}
type Milestone struct {
	Key         string `yaml:"key" json:"key"`
	Name        string `yaml:"name" json:"name"`
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Archived    bool   `yaml:"archived,omitempty" json:"archived"`
}
type ReadyConfig struct {
	Statuses       []string `yaml:"statuses,omitempty" json:"statuses,omitempty"`
	SatisfiedBy    []string `yaml:"satisfiedBy,omitempty" json:"satisfiedBy,omitempty"`
	ExcludeLabels  []string `yaml:"excludeLabels,omitempty" json:"excludeLabels,omitempty"`
	SkipContainers bool     `yaml:"skipContainers,omitempty" json:"skipContainers"`
	// Sprint (current or next) makes items outside that sprint ineligible.
	Sprint string `yaml:"sprint,omitempty" json:"sprint,omitempty"`
}
type DefaultsConfig struct {
	Source string   `yaml:"source,omitempty" json:"source,omitempty"`
	Type   string   `yaml:"type,omitempty" json:"type,omitempty"`
	DOD    []string `yaml:"dod,omitempty" json:"dod,omitempty"`
}
type ViewConfig struct {
	Columns []string `yaml:"columns,omitempty" json:"columns,omitempty"`
	Name    string   `yaml:"name" json:"name"`
	Query   string   `yaml:"query,omitempty" json:"query,omitempty"`
	Sort    string   `yaml:"sort,omitempty" json:"sort,omitempty"`
	Group   string   `yaml:"group,omitempty" json:"group,omitempty"`
	Layout  string   `yaml:"layout,omitempty" json:"layout,omitempty"`
	Since   string   `yaml:"since,omitempty" json:"since,omitempty"`
}
type CoordinationConfig struct {
	Worklease *struct{} `yaml:"worklease,omitempty" json:"worklease,omitempty"`
}

// Enabled reports whether any claim system is configured.
func (c CoordinationConfig) Enabled() bool { return c.Worklease != nil }

type HookConfig struct {
	Name    string   `yaml:"name" json:"name"`
	On      string   `yaml:"on" json:"on"`
	If      string   `yaml:"if,omitempty" json:"if,omitempty"`
	Phase   string   `yaml:"phase,omitempty" json:"phase,omitempty"`
	CWD     string   `yaml:"cwd,omitempty" json:"cwd,omitempty"`
	Run     []string `yaml:"run" json:"run"`
	Timeout string   `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}
type ActionConfig struct {
	Name    string   `yaml:"name" json:"name"`
	Key     string   `yaml:"key,omitempty" json:"key,omitempty"`
	When    string   `yaml:"when,omitempty" json:"when,omitempty"`
	CWD     string   `yaml:"cwd,omitempty" json:"cwd,omitempty"`
	Run     []string `yaml:"run" json:"run"`
	Confirm bool     `yaml:"confirm,omitempty" json:"confirm,omitempty"`
	Detach  bool     `yaml:"detach,omitempty" json:"detach,omitempty"`
}
type AccountConfig struct {
	Email      string   `yaml:"email,omitempty" json:"email,omitempty"`
	Name       string   `yaml:"name,omitempty" json:"name,omitempty"`
	Host       string   `yaml:"host,omitempty" json:"host,omitempty"`
	User       string   `yaml:"user,omitempty" json:"user,omitempty"`
	Credential []string `yaml:"credential,omitempty" json:"-"`
	Env        string   `yaml:"env,omitempty" json:"-"`
	OAuth      bool     `yaml:"oauth,omitempty" json:"oauth,omitempty"`
	Provider   string   `yaml:"-" json:"-"`
}
type MeConfig struct {
	Default string `yaml:"default,omitempty" json:"default,omitempty"`
}
type WorkspaceConfig struct {
	Name     string   `yaml:"name" json:"name"`
	Projects []string `yaml:"projects" json:"projects"`
}
type UserConfig struct {
	Settings         `yaml:",inline"`
	Me               MeConfig                   `yaml:"me,omitempty" json:"me"`
	Accounts         map[string][]AccountConfig `yaml:"accounts,omitempty" json:"-"`
	Projects         map[string]Settings        `yaml:"projects,omitempty" json:"-"`
	Workspaces       []WorkspaceConfig          `yaml:"workspaces,omitempty" json:"workspaces,omitempty"`
	DefaultWorkspace string                     `yaml:"defaultWorkspace,omitempty" json:"defaultWorkspace,omitempty"`
	Keys             map[string]string          `yaml:"keys,omitempty" json:"keys,omitempty"`
}

type Provenance struct {
	Layer string `json:"layer"`
	File  string `json:"file,omitempty"`
	Line  int    `json:"line,omitempty"`
}

// Privileged identifies an effective declaration and its resolved trust boundary.
// Source and hook runners must enforce this boundary before executing entries.
type Privileged struct {
	Key     string     `json:"key"`
	Trusted bool       `json:"trusted"`
	Origin  Provenance `json:"origin"`
}

// Ignored is a key a configuration layer may not set, kept out of the
// effective configuration and reported by bl doctor.
type Ignored struct {
	Key    string     `json:"key"`
	Origin Provenance `json:"origin"`
}

// DetectAgent names the agent running bl and its harness session ID:
// BL_AGENT if set, else the first agent, in key order, whose session variable
// is set. An empty session means the caller's own session (design.md D40).
func (s Settings) DetectAgent(getenv func(string) string) (agent, session string) {
	if kind := getenv("BL_AGENT"); kind != "" {
		if variable := s.Agents[kind].Session; variable != "" {
			session = getenv(variable)
		}
		return kind, session
	}
	for _, kind := range slices.Sorted(maps.Keys(s.Agents)) {
		if variable := s.Agents[kind].Session; variable != "" && getenv(variable) != "" {
			return kind, getenv(variable)
		}
	}
	return "", ""
}
