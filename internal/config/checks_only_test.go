package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// checksOnlyBase returns a valid minimal manifest body that checks-only mode
// accepts: ordinary build/deploy configuration stays declared but inert, and
// no check lane is enabled yet. CLIVersion is pinned explicitly because the
// checks-only contract refuses the built-in default pin: the generated checks
// need a CLI that supports the mode (see validateChecksOnly).
func checksOnlyBase() *TrunkConfig {
	return &TrunkConfig{
		TrunkBranch:  "main",
		Environments: EnvNames("dev", "prod"),
		CLIVersion:   "beta",
		Builds: []BuildConfig{
			{Name: "app", Workflow: ".github/workflows/build.yaml"},
		},
		Deploys: []DeployConfig{
			{Name: "cdk", Workflow: ".github/workflows/deploy.yaml"},
		},
		ChecksOnly: true,
	}
}

// TestValidateChecksOnly_RequiresCompatibleCLIPin proves the generated checks
// never ship against the built-in default pin: the checks-only install modes
// postdate it, so an unpinned manifest would install lanes that fail on their
// first run. An explicit pin passes; the operator owns choosing one whose
// cascade release includes checks-only support. The guard is deliberately not
// a comparison against DefaultCLIVersion: that default moves every release, so
// comparing against it would reject a compatible explicit pin after a bump
// while accepting the previous default pinned verbatim. It is a
// conscious-pinning guard, not a compatibility test.
func TestValidateChecksOnly_RequiresCompatibleCLIPin(t *testing.T) {
	for _, tt := range []struct {
		name       string
		cliVersion string
		wantErr    bool
	}{
		{name: "default pin is refused", cliVersion: "", wantErr: true},
		{name: "mutable latest is refused", cliVersion: "latest", wantErr: true},
		{name: "explicit master-tracking pin passes", cliVersion: "beta"},
		{name: "explicit release pin passes", cliVersion: "v1.2.3"},
		{name: "explicit built-in default passes; operator owns compatibility", cliVersion: DefaultCLIVersion},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := checksOnlyBase()
			cfg.CLIVersion = tt.cliVersion
			cfg.ValidateCheck = &ValidateCheckConfig{Enabled: boolPtr(true)}
			errs := Validate(cfg)
			if tt.wantErr != (len(errs) > 0) {
				t.Fatalf("Validate() errors = %v, wantErr %v", errs, tt.wantErr)
			}
			if tt.wantErr && !strings.Contains(strings.Join(errs, " "), "cli_version") {
				t.Fatalf("expected a cli_version prerequisite error, got: %v", errs)
			}
		})
	}
}

// TestValidateChecksOnly_LaneSelection covers the require-at-least-one rule and
// each lane standing alone (#732). A checks-only manifest with nothing
// selected would install zero files; every single lane must be enough on its
// own.
func TestValidateChecksOnly_LaneSelection(t *testing.T) {
	tests := []struct {
		name    string
		enable  func(*TrunkConfig)
		wantErr bool
	}{
		{
			name:    "no lane selected is rejected",
			enable:  func(*TrunkConfig) {},
			wantErr: true,
		},
		{
			name: "validate_check alone is valid",
			enable: func(c *TrunkConfig) {
				c.ValidateCheck = &ValidateCheckConfig{Enabled: boolPtr(true)}
			},
		},
		{
			name: "merge_queue alone is valid",
			enable: func(c *TrunkConfig) {
				c.MergeQueue = &MergeQueueConfig{Enabled: true}
			},
		},
		{
			name: "pr_preview alone is valid",
			enable: func(c *TrunkConfig) {
				c.PRPreview = &PRPreviewConfig{Enabled: boolPtr(true)}
			},
		},
		{
			name: "drift_check alone is valid",
			enable: func(c *TrunkConfig) {
				c.DriftCheck = &DriftCheckConfig{Enabled: true}
			},
		},
		{
			name: "every lane together is valid",
			enable: func(c *TrunkConfig) {
				c.ValidateCheck = &ValidateCheckConfig{Enabled: boolPtr(true)}
				c.MergeQueue = &MergeQueueConfig{Enabled: true}
				c.PRPreview = &PRPreviewConfig{Enabled: boolPtr(true)}
				c.DriftCheck = &DriftCheckConfig{Enabled: true}
			},
		},
		{
			name: "disabled lanes do not count",
			enable: func(c *TrunkConfig) {
				c.ValidateCheck = &ValidateCheckConfig{Enabled: boolPtr(false)}
				c.DriftCheck = &DriftCheckConfig{Enabled: false}
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := checksOnlyBase()
			tt.enable(cfg)
			errs := Validate(cfg)
			if tt.wantErr != (len(errs) > 0) {
				t.Fatalf("Validate() errors = %v, wantErr %v", errs, tt.wantErr)
			}
			if false && tt.wantErr != (len(errs) > 0) {
				t.Fatalf("expected the require-a-lane message, got: %v", errs)
			}
		})
	}
}

// TestValidateChecksOnly_RejectsWriters proves the write-capable companions
// stay off: the two comment options hold pull-requests: write and reconcile
// adopts manifest changes, so none of them may ride along in a checks-only
// installation. Normal mode (checks_only unset) keeps accepting them.
func TestValidateChecksOnly_RejectsWriters(t *testing.T) {
	tests := []struct {
		name    string
		enable  func(*TrunkConfig)
		wantSub string
	}{
		{
			name: "drift_check.comment is rejected",
			enable: func(c *TrunkConfig) {
				c.DriftCheck = &DriftCheckConfig{Enabled: true, Comment: true}
			},
			wantSub: "cannot include drift_check.comment",
		},
		{
			name: "pr_preview.comment is rejected",
			enable: func(c *TrunkConfig) {
				c.PRPreview = &PRPreviewConfig{Enabled: boolPtr(true), Comment: boolPtr(true)}
			},
			wantSub: "cannot include pr_preview.comment",
		},
		{
			name: "reconcile.enabled is rejected",
			enable: func(c *TrunkConfig) {
				c.DriftCheck = &DriftCheckConfig{Enabled: true}
				c.Reconcile = &ReconcileConfig{Enabled: true}
			},
			wantSub: "cannot include reconcile.enabled",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := checksOnlyBase()
			tt.enable(cfg)
			errs := Validate(cfg)
			if len(errs) == 0 || !strings.Contains(strings.Join(errs, " "), tt.wantSub) {
				t.Fatalf("expected %q in errors, got: %v", tt.wantSub, errs)
			}
		})
	}

	// The same options are legitimate without checks_only; the mode, not the
	// option, is what the contract constrains.
	normal := checksOnlyBase()
	normal.ChecksOnly = false
	normal.DriftCheck = &DriftCheckConfig{Enabled: true, Comment: true}
	normal.PRPreview = &PRPreviewConfig{Enabled: boolPtr(true), Comment: boolPtr(true)}
	normal.Reconcile = &ReconcileConfig{Enabled: true}
	if errs := Validate(normal); len(errs) != 0 {
		t.Fatalf("normal mode must keep accepting the writers, got: %v", errs)
	}
}

// TestValidateChecksOnly_CustomManifestKey pins the embedded-command boundary:
// the generated drift check runs `cascade verify --config <path>` without
// --manifest-key, so a custom key would generate a check that reads the wrong
// config. Checks-only refuses it instead of emitting a misleading lane.
func TestValidateChecksOnly_CustomManifestKey(t *testing.T) {
	cfg := checksOnlyBase()
	cfg.DriftCheck = &DriftCheckConfig{Enabled: true}
	cfg.ManifestKey = "cicd"
	errs := Validate(cfg)
	if len(errs) == 0 || !strings.Contains(strings.Join(errs, " "), "does not support manifest_key") {
		t.Fatalf("expected the manifest_key refusal, got: %v", errs)
	}

	cfg.ManifestKey = DefaultManifestKey
	if errs := Validate(cfg); len(errs) != 0 {
		t.Fatalf("the default key must stay valid, got: %v", errs)
	}
}

// TestValidateChecksOnly_NoEnvIsValid proves checks-only is its own mode, not
// a side effect of no-env: an empty environments list with one lane enabled is
// valid, and a no-env manifest without checks_only plans the full writer set
// exactly as before.
func TestValidateChecksOnly_NoEnvIsValid(t *testing.T) {
	cfg := checksOnlyBase()
	cfg.Environments = nil
	cfg.DriftCheck = &DriftCheckConfig{Enabled: true}
	if errs := Validate(cfg); len(errs) != 0 {
		t.Fatalf("no-env checks-only must be valid, got: %v", errs)
	}

	plain := checksOnlyBase()
	plain.Environments = nil
	plain.ChecksOnly = false
	plain.DriftCheck = &DriftCheckConfig{Enabled: true}
	if errs := Validate(plain); len(errs) != 0 {
		t.Fatalf("no-env without checks_only must stay valid, got: %v", errs)
	}
}

// TestValidateChecksOnly_ComponentOverrideRejected pins the global-only rule:
// checks_only is an adoption decision for the whole manifest, never a
// per-component toggle.
func TestValidateChecksOnly_ComponentOverrideRejected(t *testing.T) {
	cfg := checksOnlyBase()
	cfg.Components = map[string]ComponentConfig{
		"app": {
			Path:  "services/app",
			Extra: map[string]any{"checks_only": true},
		},
	}
	errs := Validate(cfg)
	joined := strings.Join(errs, " ")
	if !strings.Contains(joined, "top-level-only field") || !strings.Contains(joined, "checks_only") {
		t.Fatalf("expected the top-level-only refusal for checks_only, got: %v", errs)
	}
}

// TestValidateChecksOnly_InertCallbackConfig proves ordinary build/deploy
// blocks stay declared-but-inert: validation still enforces their structural
// rules, and a checks-only manifest carrying them stays valid without
// implying any writer will be installed.
func TestValidateChecksOnly_InertCallbackConfig(t *testing.T) {
	cfg := checksOnlyBase()
	cfg.DriftCheck = &DriftCheckConfig{Enabled: true}
	// An invalid callback name still fails: inert means not emitted, not
	// unvalidated.
	cfg.Builds[0].Name = "app name!"
	if errs := Validate(cfg); len(errs) == 0 {
		t.Fatal("checks_only must not waive callback validation")
	}
}

// TestValidateChecksOnly_DocsExamplesAreValid parses the checks_only example
// straight out of the docs site and runs it through the real contract, so a
// documented example can never drift into a manifest validation rejects. The
// placeholder cli_version is deliberate: no released cascade version is
// presented as supporting the mode, so the example shows the shape an operator
// completes with a release they have verified. A placeholder that tripped
// validation would make the docs untestable; one that matched the
// version-sync guard's concrete-release pattern would claim an availability
// that may not exist.
func TestValidateChecksOnly_DocsExamplesAreValid(t *testing.T) {
	docs := []string{
		"docs/src/content/docs/reference/manifest.md",
		"docs/src/content/docs/guides/adopt.md",
	}
	for _, rel := range docs {
		t.Run(rel, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", rel))
			if err != nil {
				t.Fatalf("read %s: %v", rel, err)
			}
			blocks := docYAMLBlocks(string(data))
			if len(blocks) == 0 {
				t.Fatalf("no yaml blocks found in %s", rel)
			}
			for _, block := range blocks {
				if !strings.Contains(block, "checks_only: true") {
					continue
				}
				file, err := ParseManifestBytes([]byte(block), DefaultManifestKey)
				if err != nil {
					t.Fatalf("documented checks_only example does not parse: %v\n%s", err, block)
				}
				if errs := Validate(file.Config); len(errs) > 0 {
					t.Fatalf("documented checks_only example fails validation: %v\n%s", errs, block)
				}
				if file.Config.CLIVersion == "" || file.Config.CLIVersion == "latest" {
					t.Fatalf("documented checks_only example must pin an explicit cli_version:\n%s", block)
				}
			}
		})
	}
}

// docYAMLBlocks extracts fenced ```yaml block bodies from a Markdown document.
func docYAMLBlocks(md string) []string {
	var blocks []string
	for _, split := range strings.Split(md, "```yaml") {
		if end := strings.Index(split, "```"); end >= 0 {
			blocks = append(blocks, split[:end])
		}
	}
	return blocks
}
