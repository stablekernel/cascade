package harness

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stablekernel/cascade/internal/config"
)

func TestRunner_ExecuteStep_Commit(t *testing.T) {
	// This is a unit test for step execution logic
	// Full integration tests will be separate

	step := &Step{
		Name:   "Test commit",
		Action: "commit",
		Commit: &CommitStep{
			Message: "feat: test feature",
			Files:   map[string]string{"test.go": "package test"},
		},
	}

	// Without infrastructure, this should be a no-op for unit test
	// Just verify the step is recognized
	assert.Equal(t, "commit", step.Action)
	assert.NotNil(t, step.Commit)
	assert.Equal(t, "feat: test feature", step.Commit.Message)
}

func TestRunner_ValidateScenario(t *testing.T) {
	runner := &Runner{t: t}

	// Valid scenario
	scenario := &MultiStepScenario{
		Name: "Test",
		Config: Config{
			Environments: config.EnvNames("dev", "prod"),
		},
		Steps: []Step{
			{Name: "Step 1", Action: "commit", Commit: &CommitStep{Message: "test", Files: map[string]string{"a": "b"}}},
			{Name: "Step 2", Action: "orchestrate"},
		},
	}
	err := runner.ValidateScenario(scenario)
	require.NoError(t, err)

	// Invalid - unknown action
	scenario.Steps = append(scenario.Steps, Step{Name: "Bad", Action: "unknown"})
	err = runner.ValidateScenario(scenario)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "unknown action")
}

func TestRunner_ValidateScenario_CommitValidation(t *testing.T) {
	runner := &Runner{t: t}

	tests := []struct {
		name      string
		step      Step
		wantError string
	}{
		{
			name: "commit without commit config",
			step: Step{
				Name:   "Bad commit",
				Action: "commit",
				Commit: nil,
			},
			wantError: "commit action requires commit config",
		},
		{
			name: "commit without message",
			step: Step{
				Name:   "Bad commit",
				Action: "commit",
				Commit: &CommitStep{
					Message: "",
					Files:   map[string]string{"a": "b"},
				},
			},
			wantError: "commit must have a message",
		},
		{
			name: "commit without files",
			step: Step{
				Name:   "Bad commit",
				Action: "commit",
				Commit: &CommitStep{
					Message: "test",
					Files:   map[string]string{},
				},
			},
			wantError: "commit must have files",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scenario := &MultiStepScenario{
				Name:  "Test",
				Steps: []Step{tt.step},
			}
			err := runner.ValidateScenario(scenario)
			assert.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}
}

func TestRunner_ValidateScenario_PromoteValidation(t *testing.T) {
	runner := &Runner{t: t}

	tests := []struct {
		name      string
		step      Step
		wantError string
	}{
		{
			name: "promote without promote config",
			step: Step{
				Name:    "Bad promote",
				Action:  "promote",
				Promote: nil,
			},
			wantError: "promote action requires promote config",
		},
		{
			name: "promote with invalid mode",
			step: Step{
				Name:   "Bad promote",
				Action: "promote",
				Promote: &PromoteStep{
					Mode: "invalid",
				},
			},
			wantError: "promote mode must be 'default' or 'cascade'",
		},
		{
			name: "cascade without target",
			step: Step{
				Name:   "Bad promote",
				Action: "promote",
				Promote: &PromoteStep{
					Mode:   "cascade",
					Target: "",
				},
			},
			wantError: "cascade promote requires target",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scenario := &MultiStepScenario{
				Name:  "Test",
				Steps: []Step{tt.step},
			}
			err := runner.ValidateScenario(scenario)
			assert.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}
}

func TestRunner_ValidateScenario_RunWorkflowValidation(t *testing.T) {
	runner := &Runner{t: t}

	// A valid run_workflow step must pass validation (guards against the action
	// being defined but omitted from ValidateScenario's switch, which reds only
	// at act runtime with "unknown action").
	valid := &MultiStepScenario{
		Name: "Test",
		Steps: []Step{{
			Name:        "run merge-queue lane",
			Action:      "run_workflow",
			RunWorkflow: &RunWorkflowStep{WorkflowPath: ".github/workflows/cascade-merge-queue.yaml", Event: "merge_group"},
		}},
	}
	assert.NoError(t, runner.ValidateScenario(valid))

	tests := []struct {
		name      string
		step      Step
		wantError string
	}{
		{
			name:      "run_workflow without config",
			step:      Step{Name: "bad", Action: "run_workflow", RunWorkflow: nil},
			wantError: "run_workflow action requires run_workflow config",
		},
		{
			name:      "run_workflow without workflow_path",
			step:      Step{Name: "bad", Action: "run_workflow", RunWorkflow: &RunWorkflowStep{}},
			wantError: "run_workflow requires workflow_path",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runner.ValidateScenario(&MultiStepScenario{Name: "Test", Steps: []Step{tt.step}})
			assert.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantError)
		})
	}
}

func TestRunner_ExecuteCommit(t *testing.T) {
	runner := &Runner{
		ctx: NewExecutionContext(),
		t:   t,
	}

	commit := &CommitStep{
		Message: "feat: test feature",
		Files:   map[string]string{"test.go": "package test"},
	}

	ctx := context.Background()
	err := runner.executeCommit(ctx, commit)
	require.NoError(t, err)

	// Verify commit was tracked
	assert.Equal(t, 1, runner.ctx.GetCommitCount())
	sha := runner.ctx.ResolveSHA("commit1")
	assert.NotEmpty(t, sha)
	assert.Contains(t, sha, "sha_commit1") // placeholder SHA
}

// TestRunner_ExecuteCommit_NumbersOnlyCommitSteps proves the commitN alias
// counts `action: commit` steps and nothing else.
//
// A merge_pr that closes a hotfix records the post-merge env branch tip under
// the "hotfix_head" alias. That tip is a real commit, but it is not a step the
// scenario author wrote, so it must not shift the numbering of the commits they
// did write. If it does, every later commitN silently names the commit before
// the one the author meant, and an assertion against it looks right while
// proving nothing about the commit under test.
func TestRunner_ExecuteCommit_NumbersOnlyCommitSteps(t *testing.T) {
	runner := &Runner{
		ctx: NewExecutionContext(),
		t:   t,
	}
	ctx := context.Background()

	require.NoError(t, runner.executeCommit(ctx, &CommitStep{Message: "feat: first"}))

	// Stand in for executeMergePR recording the post-merge env branch tip.
	runner.ctx.RecordCommit("hotfix_head", "sha_hotfix_head")

	require.NoError(t, runner.executeCommit(ctx, &CommitStep{Message: "fix: second"}))

	assert.Equal(t, "sha_commit1", runner.ctx.ResolveSHA("commit1"))
	assert.Equal(t, "sha_commit2", runner.ctx.ResolveSHA("commit2"),
		"the second `action: commit` step must mint commit2; hotfix_head must not consume a number")
	assert.Empty(t, runner.ctx.ResolveSHA("commit3"),
		"no third commit step ran, so commit3 must not exist")
	assert.Equal(t, "sha_hotfix_head", runner.ctx.ResolveSHA("hotfix_head"),
		"hotfix_head stays resolvable as a named alias")
}

func TestRunner_AssertStep_UnchangedState(t *testing.T) {
	runner := &Runner{
		ctx: NewExecutionContext(),
		t:   t,
	}

	// Set up initial state
	runner.ctx.RecordState("dev", "abc123", "v0.1.0")

	// Take snapshot
	preState := runner.ctx.Clone()

	// Create step with unchanged expectation
	step := &Step{
		Name:   "Test step",
		Action: "orchestrate",
		Expect: &StepExpect{
			State: map[string]*StateExpect{
				"dev": {
					Unchanged: true,
				},
			},
		},
	}

	// Assert - should pass since state hasn't changed
	ctx := context.Background()
	errs := runner.assertStep(ctx, step, preState)
	assert.Empty(t, errs)

	// Now change state
	runner.ctx.RecordState("dev", "def456", "v0.2.0")

	// Assert - should fail since state changed
	errs = runner.assertStep(ctx, step, preState)
	assert.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "expected unchanged but changed")
}

func TestRunner_AssertStep_State(t *testing.T) {
	runner := &Runner{
		ctx: NewExecutionContext(),
		t:   t,
	}

	// Set up state
	runner.ctx.RecordCommit("commit1", "abc123")
	runner.ctx.RecordState("dev", "abc123", "v0.1.0-rc.0")

	step := &Step{
		Name:   "Test step",
		Action: "orchestrate",
		Expect: &StepExpect{
			State: map[string]*StateExpect{
				"dev": {
					SHA:     "commit1",
					Version: "v0.1.0-rc.0",
				},
			},
		},
	}

	ctx := context.Background()
	preState := runner.ctx.Clone()
	errs := runner.assertStep(ctx, step, preState)
	assert.Empty(t, errs)

	// Test with wrong version
	step.Expect.State["dev"].Version = "v0.2.0"
	errs = runner.assertStep(ctx, step, preState)
	assert.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "version")
}

func TestRunner_AssertStep_Tags(t *testing.T) {
	runner := &Runner{
		ctx: NewExecutionContext(),
		t:   t,
	}

	// Set up tags
	runner.ctx.RecordTag("v0.1.0-rc.0", true)
	runner.ctx.RecordTag("v0.1.0-rc.1", true)

	step := &Step{
		Name:   "Test step",
		Action: "orchestrate",
		Expect: &StepExpect{
			Tags: &TagsExpect{
				Exist:   []string{"v0.1.0-rc.0", "v0.1.0-rc.1"},
				Deleted: []string{"v0.1.0"},
			},
		},
	}

	ctx := context.Background()
	preState := runner.ctx.Clone()
	errs := runner.assertStep(ctx, step, preState)
	assert.Empty(t, errs)

	// Test with missing tag
	step.Expect.Tags.Exist = append(step.Expect.Tags.Exist, "v0.2.0")
	errs = runner.assertStep(ctx, step, preState)
	assert.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "v0.2.0")
}

func TestRunner_AssertStep_Releases(t *testing.T) {
	runner := &Runner{
		ctx: NewExecutionContext(),
		t:   t,
	}

	// Set up releases
	runner.ctx.RecordRelease(&ReleaseInfo{
		Tag:        "v0.1.0-rc.0",
		Prerelease: true,
		Draft:      true,
	})

	step := &Step{
		Name:   "Test step",
		Action: "orchestrate",
		Expect: &StepExpect{
			Releases: []ReleaseExpectStep{
				{
					Tag:        "v0.1.0-rc.0",
					Prerelease: true,
					Draft:      true,
				},
			},
		},
	}

	ctx := context.Background()
	preState := runner.ctx.Clone()
	errs := runner.assertStep(ctx, step, preState)
	assert.Empty(t, errs)

	// Test with wrong prerelease flag
	step.Expect.Releases[0].Prerelease = false
	errs = runner.assertStep(ctx, step, preState)
	assert.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "prerelease")
}

func TestRunner_Run_SimpleScenario(t *testing.T) {
	runner := &Runner{
		ctx: NewExecutionContext(),
		t:   t,
	}

	scenario := &MultiStepScenario{
		Name: "Simple test",
		Config: Config{
			Environments: config.EnvNames(),
		},
		Steps: []Step{
			{
				Name:   "First commit",
				Action: "commit",
				Commit: &CommitStep{
					Message: "feat: test",
					Files:   map[string]string{"test.go": "package test"},
				},
			},
		},
	}

	ctx := context.Background()
	err := runner.Run(ctx, scenario)
	require.NoError(t, err)

	// Verify commit was tracked
	assert.Equal(t, 1, runner.ctx.GetCommitCount())
}

func TestRunner_ApplySetup(t *testing.T) {
	runner := &Runner{
		ctx: NewExecutionContext(),
		t:   t,
	}

	setup := &SetupState{
		State: map[string]*EnvStateSetup{
			"dev": {
				SHA:     "abc123",
				Version: "v0.1.0",
			},
		},
		Tags: []string{"v0.1.0", "v0.2.0"},
		Releases: []ReleaseSetup{
			{
				Tag:        "v0.1.0",
				Prerelease: false,
			},
		},
	}

	ctx := context.Background()
	err := runner.applySetup(ctx, setup)
	require.NoError(t, err)

	// Verify state was applied
	state := runner.ctx.GetState("dev")
	assert.Equal(t, "abc123", state.SHA)
	assert.Equal(t, "v0.1.0", state.Version)

	// Verify tags
	assert.True(t, runner.ctx.HasTag("v0.1.0"))
	assert.True(t, runner.ctx.HasTag("v0.2.0"))

	// Verify releases
	release := runner.ctx.GetRelease("v0.1.0")
	assert.NotNil(t, release)
	assert.Equal(t, "v0.1.0", release.Tag)
	assert.False(t, release.Prerelease)
}

// TestValidateRemoveFixturePath pins the remove_path ownership confinement
// (#732): a verify step may only delete a fixture the same scenario created
// via an earlier create_path, and never through traversal, an absolute path,
// an option-shaped operand, or anything unlisted.
func TestValidateRemoveFixturePath(t *testing.T) {
	created := map[string]bool{".github/actions/manage-release/action.yaml": true}

	t.Run("scenario-created fixture is accepted", func(t *testing.T) {
		got, err := validateRemoveFixturePath(".github/actions/manage-release/action.yaml", created)
		require.NoError(t, err)
		assert.Equal(t, ".github/actions/manage-release/action.yaml", got)
	})

	t.Run("unlisted path is refused", func(t *testing.T) {
		_, err := validateRemoveFixturePath(".github/workflows/cascade-validate.yaml", created)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "not created by an earlier create_path step")
	})

	t.Run("traversal outside the checkout is refused", func(t *testing.T) {
		for _, p := range []string{"../synthetic-sibling", "..", "."} {
			_, err := validateRemoveFixturePath(p, created)
			require.Error(t, err, p)
			assert.Contains(t, err.Error(), "inside the mock checkout", p)
		}
	})

	t.Run("absolute path is refused", func(t *testing.T) {
		_, err := validateRemoveFixturePath("/etc/passwd", created)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "checkout-relative")
	})

	t.Run("option-shaped operand is refused", func(t *testing.T) {
		_, err := validateRemoveFixturePath("-rf", created)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "checkout-relative")
	})

	t.Run("cleaned spelling of a created fixture is accepted", func(t *testing.T) {
		got, err := validateRemoveFixturePath(".github/actions/manage-release/./action.yaml", created)
		require.NoError(t, err)
		assert.Equal(t, ".github/actions/manage-release/action.yaml", got)
	})
}
