package harness

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"strings"

	tcexec "github.com/testcontainers/testcontainers-go/exec"
	"gopkg.in/yaml.v3"
)

// inlineCallbackJobKeys is the whitelist of callee job keys the inline form
// can carry over. Any other key (env, strategy, services, container,
// defaults, if, permissions, timeout-minutes, ...) would be silently dropped
// by the inlining and change the callee's behavior, so it is a refusal.
var inlineCallbackJobKeys = map[string]bool{"name": true, "runs-on": true, "steps": true}

// inlineCallbackWorkflowKeys is the whitelist of top-level callback keys the
// inline form preserves. Anything else (env, defaults, permissions,
// concurrency, ...) applies to the callee workflow but not to the rewritten
// copy, where it would be silently dropped and change the callback's
// behavior, so it is a refusal.
var inlineCallbackWorkflowKeys = map[string]bool{"name": true, "on": true, "jobs": true}

// inlineCallbackWorkflow returns a copy of the generated workflow in which the
// job named jobID no longer calls a reusable workflow: the job's `uses`/
// `with`/`secrets` (the generator emits the call on the job itself) are
// replaced by the callee's own `runs-on` and `steps`. The job's id, name,
// needs, if, permissions and every other key in their order, and every other
// job, event, SHA, repository and origin stay exactly as generated.
//
// The rewrite never falls back silently. It refuses, with a clear error, when
// the job is missing or has no job-level `uses` pointing at a local
// `./.github/workflows/` callback; when the callee carries a top-level key
// other than name, on and jobs, has more than one job, or declares outputs;
// and when the callee's runs-on or steps read the inputs or secrets context
// in any case or form (dotted, bracketed, spaced, passed whole as in
// toJSON(inputs), or a step's `if:` condition, which is an expression even
// without ${{ }} markers): the caller's `with`/`secrets` bindings are dropped
// by the inlining, so a callee that read them would behave differently than
// the real callback. Ordinary text that merely contains the words — a step
// named "gather inputs" — is not a context use and is not refused. A step
// `if:` condition whose text merely contains the word is refused with the
// rest: the whole condition is an expression, and a false refusal there fails
// loudly instead of silently changing the step's behavior.
//
// readCallee resolves the callee's repo-relative path to its content, read
// from the synced repository at the commit being run.
func inlineCallbackWorkflow(workflow []byte, jobID string, readCallee func(path string) ([]byte, error)) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(workflow, &doc); err != nil {
		return nil, fmt.Errorf("parsing the generated workflow: %w", err)
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, fmt.Errorf("the generated workflow is not a YAML document")
	}
	jobs := mappingValueNode(doc.Content[0], "jobs")
	if jobs == nil {
		return nil, fmt.Errorf("the generated workflow has no jobs mapping")
	}
	job := mappingValueNode(jobs, jobID)
	if job == nil {
		return nil, fmt.Errorf("job %q not found in the generated workflow; inline_callback must name an existing job", jobID)
	}
	uses := mappingValueNode(job, "uses")
	if uses == nil {
		return nil, fmt.Errorf("job %q has no job-level uses, so it is not a reusable callback; refusing to inline", jobID)
	}
	if !strings.HasPrefix(uses.Value, "./.github/workflows/") {
		return nil, fmt.Errorf("job %q uses %q, which is not a local ./.github/workflows/ callback; refusing to inline", jobID, uses.Value)
	}
	calleePath := strings.TrimPrefix(uses.Value, "./")
	callee, err := readCallee(calleePath)
	if err != nil {
		return nil, fmt.Errorf("reading the callback %q from the synced repository: %w", calleePath, err)
	}

	var calleeDoc yaml.Node
	if err := yaml.Unmarshal(callee, &calleeDoc); err != nil {
		return nil, fmt.Errorf("parsing the callback %q: %w", calleePath, err)
	}
	if calleeDoc.Kind != yaml.DocumentNode || len(calleeDoc.Content) == 0 {
		return nil, fmt.Errorf("the callback %q is not a YAML document", calleePath)
	}
	// A top-level key outside the whitelist (env, defaults, permissions,
	// concurrency, ...) governs the callee workflow but not the rewritten
	// copy, where it would be silently dropped.
	for i := 0; i+1 < len(calleeDoc.Content[0].Content); i += 2 {
		if key := calleeDoc.Content[0].Content[i].Value; !inlineCallbackWorkflowKeys[key] {
			return nil, fmt.Errorf("the callback %q carries top-level %q, which the inlined form would silently drop; refusing to inline", calleePath, key)
		}
	}
	calleeJobs := mappingValueNode(calleeDoc.Content[0], "jobs")
	if calleeJobs == nil || len(calleeJobs.Content) == 0 {
		return nil, fmt.Errorf("the callback %q declares no jobs", calleePath)
	}
	if len(calleeJobs.Content) != 2 {
		return nil, fmt.Errorf("the callback %q declares %d jobs; only a single-job callback can be inlined", calleePath, len(calleeJobs.Content)/2)
	}
	calleeJob := calleeJobs.Content[1]

	// Outputs have no inlined reader, and any job key outside the whitelist
	// (env, strategy, services, container, defaults, if, permissions, ...)
	// would be silently dropped and change the callee's behavior.
	refuseOutputs := func(where string, node *yaml.Node) error {
		if outputs := mappingValueNode(node, "outputs"); outputs != nil && len(outputs.Content) > 0 {
			return fmt.Errorf("the callback %q declares %s outputs; refusing to inline", calleePath, where)
		}
		return nil
	}
	if on := mappingValueNode(calleeDoc.Content[0], "on"); on != nil {
		if workflowCall := mappingValueNode(on, "workflow_call"); workflowCall != nil {
			if err := refuseOutputs("workflow_call", workflowCall); err != nil {
				return nil, err
			}
		}
	}
	if err := refuseOutputs("job", calleeJob); err != nil {
		return nil, err
	}
	for i := 0; i+1 < len(calleeJob.Content); i += 2 {
		if key := calleeJob.Content[i].Value; !inlineCallbackJobKeys[key] {
			return nil, fmt.Errorf("the callback %q's job carries %q, which the inlined form would silently drop; refusing to inline", calleePath, key)
		}
	}
	calleeSteps := mappingValueNode(calleeJob, "steps")
	if calleeSteps == nil || calleeSteps.Kind != yaml.SequenceNode || len(calleeSteps.Content) == 0 {
		return nil, fmt.Errorf("the callback %q declares no steps to inline", calleePath)
	}
	// runs-on and steps are the only job keys the rewrite carries over, so
	// they are the only places a inputs/secrets reference could survive the
	// inlining unbound. Any expression form counts: dotted, bracketed,
	// spaced, upper-case, or the context object passed whole. A step's `if:`
	// value is an expression even without ${{ }} markers, so it is scanned
	// in full as well — which also refuses a condition whose text merely
	// contains the word.
	if runsOn := mappingValueNode(calleeJob, "runs-on"); runsOn != nil && nodeContextRef(runsOn) {
		return nil, fmt.Errorf("the callback %q's runs-on reads the inputs or secrets context, which the inlined form cannot bind; refusing to inline", calleePath)
	}
	for i, calleeStep := range calleeSteps.Content {
		cond := mappingValueNode(calleeStep, "if")
		if nodeContextRef(calleeStep) || (cond != nil && contextRefRE.MatchString(cond.Value)) {
			return nil, fmt.Errorf("callback step %d reads the inputs or secrets context, which the inlined form cannot bind; refusing to inline", i+1)
		}
	}

	// Rebuild the job node: every caller key in its original order except the
	// call keys (uses, with, secrets), then the callee's runs-on and steps.
	newJob := &yaml.Node{Kind: yaml.MappingNode}
	for i := 0; i+1 < len(job.Content); i += 2 {
		switch job.Content[i].Value {
		case "uses", "with", "secrets":
		default:
			newJob.Content = append(newJob.Content, job.Content[i], job.Content[i+1])
		}
	}
	if runsOn := mappingValueNode(calleeJob, "runs-on"); runsOn != nil {
		newJob.Content = append(newJob.Content, scalarNode("runs-on"), runsOn)
	}
	newJob.Content = append(newJob.Content, scalarNode("steps"), calleeSteps)
	job.Content = newJob.Content

	var buf bytes.Buffer
	encoder := yaml.NewEncoder(&buf)
	encoder.SetIndent(2)
	if err := encoder.Encode(&doc); err != nil {
		return nil, fmt.Errorf("serializing the inlined workflow: %w", err)
	}
	if err := encoder.Close(); err != nil {
		return nil, fmt.Errorf("serializing the inlined workflow: %w", err)
	}
	return buf.Bytes(), nil
}

// mappingValueNode returns the value node for key in a mapping node, or nil.
func mappingValueNode(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// contextRefRE matches the inputs or secrets context as an identifier inside
// an expression, in any case: dotted (inputs.sha), bracketed
// (inputs["sha"]), spaced (inputs .sha), or passed whole (toJSON(inputs)).
// A qualified path (github.event.inputs) matches too, which is deliberate:
// the inlining cannot bind it either, and a refusal is the safe direction.
var contextRefRE = regexp.MustCompile(`(?i)\b(?:inputs|secrets)\b`)

// expressionContextRef reports whether s contains a ${{ ... }} expression
// that reads the inputs or secrets context. Text outside an expression — a
// step named "gather inputs", an echo of the bare word — is not a context
// use and never matches.
func expressionContextRef(s string) bool {
	for rest := s; rest != ""; {
		start := strings.Index(rest, "${{")
		if start < 0 {
			return false
		}
		body := rest[start+3:]
		expr := body
		if end := strings.Index(body, "}}"); end >= 0 {
			expr = body[:end]
			rest = body[end+2:]
		} else {
			rest = ""
		}
		if contextRefRE.MatchString(expr) {
			return true
		}
	}
	return false
}

// nodeContextRef reports whether any scalar in the node tree carries an
// expression reading the inputs or secrets context.
func nodeContextRef(node *yaml.Node) bool {
	if node == nil {
		return false
	}
	switch node.Kind {
	case yaml.ScalarNode:
		return expressionContextRef(node.Value)
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			if nodeContextRef(node.Content[i]) || nodeContextRef(node.Content[i+1]) {
				return true
			}
		}
	case yaml.SequenceNode:
		for _, item := range node.Content {
			if nodeContextRef(item) {
				return true
			}
		}
	}
	return false
}

func scalarNode(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Value: value}
}

// stageInlineCallbackWorkflow reads the generated workflow and its callback
// from the synced repository at the commit being run, applies the inline
// rewrite, and stages the result at a fixed temporary path in the act
// container OUTSIDE the tracked tree, so the state write's `git add` can never
// pick it up. The returned path is passed to act as -W.
func (r *Runner) stageInlineCallbackWorkflow(ctx context.Context, workflowPath, jobID, sha string) (string, error) {
	workflow, err := r.readRepoFileAt(ctx, sha, workflowPath)
	if err != nil {
		return "", fmt.Errorf("reading the generated workflow: %w", err)
	}
	localized, err := inlineCallbackWorkflow(workflow, jobID, func(path string) ([]byte, error) {
		return r.readRepoFileAt(ctx, sha, path)
	})
	if err != nil {
		return "", err
	}
	dest := fmt.Sprintf("/tmp/inline-callback-%s-%s/orchestrate.yaml", jobID, truncateSHA(sha))
	if err := r.harness.act.Container().CopyToContainer(ctx, localized, dest, 0o644); err != nil {
		return "", fmt.Errorf("staging the inlined workflow copy: %w", err)
	}
	return dest, nil
}

// removeInlineCallbackWorkflow deletes the temporary inlined workflow copy.
func (r *Runner) removeInlineCallbackWorkflow(ctx context.Context, path string) {
	_, _, _ = r.execBuffered(ctx, []string{"bash", "-c", "rm -rf " + strings.TrimSuffix(path, "/orchestrate.yaml")})
}

// readRepoFileAt reads a file's content from the synced repository at a
// specific commit, without touching the working tree.
func (r *Runner) readRepoFileAt(ctx context.Context, sha, path string) ([]byte, error) {
	out, exitCode, err := r.execBuffered(ctx, []string{"bash", "-c",
		fmt.Sprintf("cd /tmp/repo && git show %s:%s", sha, path)})
	if err != nil || exitCode != 0 {
		return nil, fmt.Errorf("git show %s:%s failed (exit %d)", truncateSHA(sha), path, exitCode)
	}
	return []byte(out), nil
}

// execBuffered runs a command inside the act runner container and returns its
// combined output, demultiplexed with the same reader the workflow runner uses
// (a TTY-less exec frames every chunk with Docker's 8-byte stream header, so
// framed output would corrupt anything parsed downstream). Output echoed on
// failure is redacted against the Gitea admin password so clone/push
// diagnostics never carry credentials into test logs. Read errors propagate.
func (r *Runner) execBuffered(ctx context.Context, cmd []string) (string, int, error) {
	exitCode, reader, err := r.harness.act.Container().Exec(ctx, cmd, tcexec.Multiplexed())
	if err != nil {
		return "", exitCode, err
	}
	out, err := readDemuxedStream(reader)
	if err != nil {
		return "", exitCode, fmt.Errorf("reading command output: %w", err)
	}
	return strings.ReplaceAll(out, AdminPassword, "***"), exitCode, nil
}
