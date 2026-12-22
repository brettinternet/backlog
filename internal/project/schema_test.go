package project_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/brettinternet/backlog/internal/project"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

// Keep the published examples executable: drift here otherwise sends users to
// editor diagnostics for a configuration copied from our own specification.
func TestDesignConfigSchemas(t *testing.T) {
	t.Parallel()
	compiler := jsonschema.NewCompiler()
	for _, name := range []string{"project-config.json", "user-config.json"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "docs", "schemas", name))
		if err != nil {
			t.Fatal(err)
		}
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if err := compiler.AddResource("https://backlog.test/"+name, doc); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "docs", "design.md"))
	if err != nil {
		t.Fatal(err)
	}
	section := strings.SplitN(strings.SplitN(string(data), "## 5. Projects, configuration, and trust", 2)[1], "## 6.", 2)[0]
	blocks := strings.Split(section, "```yaml\n")
	if len(blocks) != 3 {
		t.Fatalf("expected two §5 examples, got %d", len(blocks)-1)
	}
	for i, name := range []string{"project-config.json", "user-config.json"} {
		example := strings.SplitN(blocks[i+1], "```", 2)[0]
		var document any
		if err := yaml.Unmarshal([]byte(example), &document); err != nil {
			t.Fatal(err)
		}
		schema, err := compiler.Compile("https://backlog.test/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if err := schema.Validate(document); err != nil {
			t.Fatalf("%s example: %v", name, err)
		}
		// Runtime loading must accept the same examples as the editor schemas.
		path := filepath.Join(t.TempDir(), "config.yaml")
		put(t, path, example)
		if i == 0 {
			root := repo(t)
			put(t, filepath.Join(root, "backlog.yaml"), example)
			if _, err := project.Resolve(project.Paths{ConfigFile: filepath.Join(t.TempDir(), "absent.yaml")}, root, nil); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := project.Load(project.Paths{ConfigFile: path}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Catches schema or layered-config regressions for stats.activity.exclude
// across project, local, and user configs.
func TestConfigSchemaStatsActivityExclude(t *testing.T) {
	t.Parallel()
	compiler := jsonschema.NewCompiler()
	for _, name := range []string{"project-config.json", "user-config.json"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "docs", "schemas", name))
		if err != nil {
			t.Fatal(err)
		}
		var doc any
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatal(err)
		}
		if err := compiler.AddResource("https://backlog.test/"+name, doc); err != nil {
			t.Fatal(err)
		}
	}
	projSchema, err := compiler.Compile("https://backlog.test/project-config.json")
	if err != nil {
		t.Fatal(err)
	}
	userSchema, err := compiler.Compile("https://backlog.test/user-config.json")
	if err != nil {
		t.Fatal(err)
	}

	validYAML := "version: 1\nstats:\n  activity:\n    exclude:\n      - go.sum\n      - '**/package-lock.json'\n      - 'vendor/**'\n      - '*.pb.go'\n"
	var validDoc any
	if err := yaml.Unmarshal([]byte(validYAML), &validDoc); err != nil {
		t.Fatal(err)
	}
	if err := projSchema.Validate(validDoc); err != nil {
		t.Fatalf("project-config.json rejected valid stats.activity.exclude: %v", err)
	}
	if err := userSchema.Validate(validDoc); err != nil {
		t.Fatalf("user-config.json rejected valid stats.activity.exclude: %v", err)
	}

	invalidYAML := "version: 1\nstats:\n  activity:\n    exclude: ['']\n"
	var invalidDoc any
	if err := yaml.Unmarshal([]byte(invalidYAML), &invalidDoc); err != nil {
		t.Fatal(err)
	}
	if err := projSchema.Validate(invalidDoc); err == nil {
		t.Fatal("project-config.json accepted empty stats.activity.exclude pattern")
	}

	// Verify layered resolution: user -> project -> local (list replacement per D16).
	root := repo(t)
	userCfg := filepath.Join(t.TempDir(), "config.yaml")
	put(t, userCfg, "stats:\n  activity:\n    exclude: [go.sum]\n")
	cfg, err := project.Resolve(project.Paths{ConfigFile: userCfg}, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Stats.Activity.Exclude, ","); got != "go.sum" {
		t.Fatalf("user layer exclude = %q, want go.sum", got)
	}

	put(t, filepath.Join(root, "backlog.yaml"), validYAML)
	cfg, err = project.Resolve(project.Paths{ConfigFile: userCfg}, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Stats.Activity.Exclude, ","); got != "go.sum,**/package-lock.json,vendor/**,*.pb.go" {
		t.Fatalf("project layer exclude = %q", got)
	}

	put(t, filepath.Join(root, "backlog.local.yaml"), "stats:\n  activity:\n    exclude: ['**/*.snap']\n")
	cfg, err = project.Resolve(project.Paths{ConfigFile: userCfg}, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Stats.Activity.Exclude, ","); got != "**/*.snap" {
		t.Fatalf("local layer exclude = %q, want **/*.snap", got)
	}

	// Malformed glob syntax must be rejected at config load time.
	put(t, filepath.Join(root, "backlog.local.yaml"), "stats:\n  activity:\n    exclude: ['[unclosed']\n")
	if _, err := project.Resolve(project.Paths{ConfigFile: userCfg}, root, nil); err == nil {
		t.Fatal("expected error for invalid glob pattern in stats.activity.exclude")
	}
}
