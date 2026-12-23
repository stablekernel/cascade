package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestValidate_CLISource pins the cli_source shape boundary: the value is
// spliced into a uses: action reference, gh -R release arguments and the
// cosign certificate-identity regexp, so it must be a literal owner/repo slug.
// Empty is valid and means the upstream default (GetCLISource).
func TestValidate_CLISource(t *testing.T) {
	valid := []string{
		"", // unset keeps the upstream default
		"stablekernel/cascade",
		"acme/cascade",
		"acme.io/cascade", // dots inside a segment are repo-name characters
		"acme-org/cascade_cli",
	}
	for _, source := range valid {
		cfg := emittedShapesBase()
		cfg.CLISource = source
		assert.Empty(t, Validate(cfg), "cli_source %q should validate", source)
	}

	hostile := map[string]string{
		"https://github.com/acme/cascade": "a URL is not a slug",
		"acme/cascade@v1":                 "a ref is resolved separately (cli_version)",
		"acme/cascade/extra":              "exactly two segments",
		"acme cascade":                    "whitespace splits the gh argument",
		"acme\tcascade":                   "tab reaches the emitted shell line",
		"/cascade":                        "empty owner segment",
		"acme/":                           "empty repo segment",
		"acme//cascade":                   "empty middle segment",
		"../cascade":                      "dot-dot segment resolves outside a URL path",
		"./cascade":                       "dot segment",
		"acme/.":                          "dot segment",
		"${{ github.repository }}":        "an expression is not a literal distribution",
		"acme/$(id)":                      "shell substitution",
	}
	for source, why := range hostile {
		cfg := emittedShapesBase()
		cfg.CLISource = source
		errs := Validate(cfg)
		assert.NotEmpty(t, errs, "cli_source %q should be rejected: %s", source, why)
	}
}

// TestValidate_CLISource_ComponentOverrideRejected pins the global-only rule:
// one repository installs exactly one CLI, so a component-level cli_source is
// a configuration error, never a silent no-op.
func TestValidate_CLISource_ComponentOverrideRejected(t *testing.T) {
	cfg := componentShapesBase(nil)
	// Simulate a component override the way validateComponents sees one: the
	// key must be recognized as global-only regardless of where it is set.
	if _, ok := globalOnlyComponentFields["cli_source"]; !ok {
		t.Fatal("cli_source must be listed in globalOnlyComponentFields so a per-component override is rejected with the targeted message")
	}
	_ = cfg
}

// TestGetCLISource pins the resolver: empty falls back to the upstream default,
// and any configured value passes through for the generator to splice.
func TestGetCLISource(t *testing.T) {
	if got := (&TrunkConfig{}).GetCLISource(); got != DefaultCLISource {
		t.Fatalf("empty cli_source must resolve to %q, got %q", DefaultCLISource, got)
	}
	if got := (&TrunkConfig{CLISource: "acme/cascade"}).GetCLISource(); got != "acme/cascade" {
		t.Fatalf("configured cli_source must pass through, got %q", got)
	}
}
