package generate

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDeployOnlyGraph_CustomSourceDistributesEverySetup pins the cli_source
// threading across the release-disabled promote workflow in both install
// modes. A disabled component's workflow carries exactly three Setup CLI steps
// (the preflight job, the promote validation job and the finalize job); both must install from the
// configured distribution, so a site that forgets the source cannot hide
// behind its enabled-mode sibling (which the multi-env cli_source suite
// covers on the release-enabled shape).
func TestDeployOnlyGraph_CustomSourceDistributesEverySetup(t *testing.T) {
	for _, mode := range []struct {
		name string
		mode cliInstallMode
	}{{"action", cliInstallModeAction}, {"binary", cliInstallModeBinary}} {
		t.Run(mode.name, func(t *testing.T) {
			cfg := deployOnlyGraphConfig([]string{"dev", "test", "prod"}, 1, 0)
			cfg.CLISource = "acme/cascade"
			// The release-disabled pin contract requires an explicit version;
			// the value itself is the operator's compatibility choice.
			cfg.CLIVersion = "v1.2.3"
			gen := NewPromoteGenerator(cfg, "")
			gen.setInstallMode(mode.mode)
			content, err := gen.Generate()
			require.NoError(t, err)

			assert.NotContains(t, content, "uses: stablekernel/cascade/.github/actions/setup-cli@",
				"a disabled workflow must not keep an upstream setup-cli reference under cli_source acme/cascade")
			assert.Equal(t, 3, strings.Count(content, "name: Setup CLI\n"),
				"the disabled promote workflow carries exactly the preflight, promote-validation and finalize setup steps")

			for _, step := range setupCLIStepBlocks(t, "promote.yaml", content) {
				if mode.mode == cliInstallModeAction {
					assert.Contains(t, step, "uses: acme/cascade/.github/actions/setup-cli@",
						"every disabled-mode setup step must reference the configured distribution: %s", step)
					assert.Contains(t, step, "          source: acme/cascade\n",
						"every disabled-mode setup step must bind the source input: %s", step)
				} else {
					assert.Contains(t, step, "          CASCADE_CLI_SOURCE: acme/cascade\n",
						"every disabled-mode setup step must override the install source in binary mode: %s", step)
					assert.Contains(t, step, "          CASCADE_INSTALL_DIR: ${{ runner.temp }}/cascade-cli\n",
						"every disabled-mode setup step must name the isolated custom install destination: %s", step)
				}
			}
		})
	}
}
