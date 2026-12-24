package config

import (
	"strings"
	"testing"
)

// deployOnlyPromoteBase returns a minimal multi-environment manifest whose
// release management is disabled: the shape that generates a deploy-only
// promote workflow whose preflight passes --require-deploy-only-v1. The
// cli_version line is left to each case so the pin contract can be judged
// pinned and unpinned against the same shape.
func deployOnlyPromoteBase(t *testing.T, cliVersion string) *TrunkConfig {
	t.Helper()
	cliLine := ""
	if cliVersion != "" {
		cliLine = "cli_version: " + cliVersion + "\n"
	}
	return parseInline(t, `
trunk_branch: main
environments: [dev, prod]
`+cliLine+`
builds:
  - name: app
    workflow: .github/workflows/build.yaml
deploys:
  - name: cdk
    workflow: .github/workflows/deploy.yaml
release_build:
  disabled: true
`)
}

// TestValidateReleaseDisabledPromotion_RequiresCompatibleCLIPin proves a
// release-disabled promote workflow never ships against the built-in default
// pin: the generated preflight passes --require-deploy-only-v1, which the
// built-in default predates, so an unpinned manifest would generate a
// workflow whose every promotion fails preflight before any deploy. An
// explicit pin passes; the operator owns choosing one whose cascade release
// includes deploy-only support. Like the checks-only guard this is a
// conscious-pinning guard, not a compatibility test: it must not compare
// against DefaultCLIVersion, because that default moves every release.
func TestValidateReleaseDisabledPromotion_RequiresCompatibleCLIPin(t *testing.T) {
	for _, tt := range []struct {
		name       string
		cliVersion string
		wantErr    bool
	}{
		{name: "default pin is refused", cliVersion: "", wantErr: true},
		{name: "mutable latest is refused", cliVersion: "latest", wantErr: true},
		{name: "explicit release pin passes", cliVersion: "v1.2.3"},
		{name: "explicit built-in default passes; operator owns compatibility", cliVersion: DefaultCLIVersion},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := deployOnlyPromoteBase(t, tt.cliVersion)
			errs := Validate(cfg)
			if tt.wantErr != (len(errs) > 0) {
				t.Fatalf("Validate() errors = %v, wantErr %v", errs, tt.wantErr)
			}
			if tt.wantErr {
				joined := strings.Join(errs, " ")
				for _, want := range []string{"cli_version", "--require-deploy-only-v1", DefaultCLIVersion} {
					if !strings.Contains(joined, want) {
						t.Fatalf("expected the pin error to name %q, got: %v", want, errs)
					}
				}
			}
		})
	}
}

// TestValidateReleaseDisabledPromotion_SingleEnvironmentExempt proves the pin
// contract tracks the promote surface, not the disabling flag alone: a
// single-environment manifest keeps the release workflow (which passes no
// --require-deploy-only-v1), so a disabled release build with an unpinned
// cli_version stays valid there.
func TestValidateReleaseDisabledPromotion_SingleEnvironmentExempt(t *testing.T) {
	cfg := parseInline(t, `
trunk_branch: main
environments: [dev]
builds:
  - name: app
    workflow: .github/workflows/build.yaml
deploys:
  - name: cdk
    workflow: .github/workflows/deploy.yaml
release_build:
  disabled: true
`)
	if errs := Validate(cfg); len(errs) != 0 {
		t.Fatalf("single-environment disabled manifest with an unpinned cli_version must stay valid, got %v", errs)
	}
}

// TestValidateReleaseDisabledPromotion_ComponentAttribution proves the
// contract reaches component-level disabling through each component's
// resolved config: only the disabled component's promote workflow is refused,
// the error is attributed to that component, and a sibling left on release
// management is not named.
func TestValidateReleaseDisabledPromotion_ComponentAttribution(t *testing.T) {
	cfg := parseInline(t, `
trunk_branch: main
environments: [dev, prod]
builds:
  - name: app
    workflow: .github/workflows/build.yaml
deploys:
  - name: cdk
    workflow: .github/workflows/deploy.yaml
components:
  web:
    path: services/web
    tag_grammar:
      prefix: web-
    release_build:
      disabled: true
  api:
    path: services/api
    tag_grammar:
      prefix: api-
`)
	errs := Validate(cfg)
	if !hasErrContaining(errs, "components.web:") || !hasErrContaining(errs, "cli_version") {
		t.Fatalf("expected a components.web-attributed cli_version refusal, got %v", errs)
	}
	if hasErrContaining(errs, "components.api:") {
		t.Fatalf("release-enabled component api must not be refused, got %v", errs)
	}
}

// TestValidateReleaseDisabledPromotion_ComponentOverrideReEnables proves a
// root-level disabling that every component overrides back to enabled
// generates no deploy-only promote workflow, so the pin contract stays quiet.
func TestValidateReleaseDisabledPromotion_ComponentOverrideReEnables(t *testing.T) {
	cfg := parseInline(t, `
trunk_branch: main
environments: [dev, prod]
release_build:
  disabled: true
builds:
  - name: app
    workflow: .github/workflows/build.yaml
deploys:
  - name: cdk
    workflow: .github/workflows/deploy.yaml
components:
  web:
    path: services/web
    tag_grammar:
      prefix: web-
    release_build:
      disabled: false
`)
	if errs := Validate(cfg); len(errs) != 0 {
		t.Fatalf("root disabling overridden to enabled on every component must stay valid, got %v", errs)
	}
}

// TestValidateReleaseDisabledPromotion_SingleEnvRootMultiEnvComponentExempt
// proves the pin contract tracks the root's promote surface for components
// too: a single-environment root keeps the single release workflow and fans
// out no promote-<name>.yaml, so a disabled component that overrides its
// environments to several is not refused for an unpinned cli_version. The
// recursive per-component Validate fires the refusal on the component's own
// resolved config; the component loop skips it because the refusal has no
// promote workflow to bite.
func TestValidateReleaseDisabledPromotion_SingleEnvRootMultiEnvComponentExempt(t *testing.T) {
	cfg := parseInline(t, `
trunk_branch: main
environments: [dev]
builds:
  - name: app
    workflow: .github/workflows/build.yaml
deploys:
  - name: cdk
    workflow: .github/workflows/deploy.yaml
components:
  web:
    path: services/web
    tag_grammar:
      prefix: web-
    environments: [dev, prod]
    release_build:
      disabled: true
`)
	if errs := Validate(cfg); len(errs) != 0 {
		t.Fatalf("single-environment root generates no promote workflow for the component, so its unpinned cli_version must stay valid, got %v", errs)
	}
}

// TestValidateReleaseDisabledPromotion_MultiEnvRootSingleEnvComponentRefused
// proves the sibling guard the exemption above must not swallow: a
// multi-environment root fans out a promote-<name>.yaml for EVERY component,
// so a component whose resolved config is single-environment but disabled
// with an unpinned cli_version is still refused, attributed to the component.
// Removing the single-environment-component refusal in parse.go fails this
// test and no other.
func TestValidateReleaseDisabledPromotion_MultiEnvRootSingleEnvComponentRefused(t *testing.T) {
	cfg := parseInline(t, `
trunk_branch: main
environments: [dev, prod]
builds:
  - name: app
    workflow: .github/workflows/build.yaml
deploys:
  - name: cdk
    workflow: .github/workflows/deploy.yaml
components:
  web:
    path: services/web
    tag_grammar:
      prefix: web-
    environments: [dev]
    release_build:
      disabled: true
`)
	errs := Validate(cfg)
	if !hasErrContaining(errs, "components.web:") || !hasErrContaining(errs, "cli_version") {
		t.Fatalf("expected a components.web-attributed cli_version refusal for the disabled single-environment component, got %v", errs)
	}
}

// TestValidateReleaseDisabledPromotion_ChecksOnlyWithDisabledReleaseExempt
// proves the root guard's checks-only exemption: a checks-only manifest that
// also disables release management generates no promote workflow, so it is
// refused by the checks-only pin contract alone and the deploy-only promote
// refusal adds nothing. Without the exemption this shape collects both
// refusals, and this test fails while every other stays green (a checks-only
// manifest without release_build.disabled leaves ReleaseEnabled true and the
// promote guard unreachable either way).
func TestValidateReleaseDisabledPromotion_ChecksOnlyWithDisabledReleaseExempt(t *testing.T) {
	cfg := parseInline(t, `
trunk_branch: main
environments: [dev, prod]
checks_only: true
validate_check:
  enabled: true
release_build:
  disabled: true
`)
	errs := Validate(cfg)
	if !hasErrContaining(errs, "checks_only requires an explicit cli_version") {
		t.Fatalf("expected the checks-only cli_version refusal, got %v", errs)
	}
	if hasErrContaining(errs, "release_build.disabled promotion") {
		t.Fatalf("checks-only generates no promote workflow, so the promote pin contract must stay quiet, got %v", errs)
	}
}

// TestValidateReleaseDisabledPromotion_ChecksOnlyKeepsOwnContract proves the
// two unpinned-version refusals do not collide: a checks-only manifest is
// refused by the checks-only contract (which names checks_only), and the
// promote-surface refusal adds nothing because checks-only generates no
// promote workflow.
func TestValidateReleaseDisabledPromotion_ChecksOnlyKeepsOwnContract(t *testing.T) {
	cfg := parseInline(t, `
trunk_branch: main
environments: [dev, prod]
checks_only: true
validate_check:
  enabled: true
`)
	errs := Validate(cfg)
	if !hasErrContaining(errs, "checks_only") {
		t.Fatalf("expected the checks-only cli_version refusal, got %v", errs)
	}
	if hasErrContaining(errs, "release_build.disabled promotion") {
		t.Fatalf("checks-only generates no promote workflow, so the promote pin contract must stay quiet, got %v", errs)
	}
}
