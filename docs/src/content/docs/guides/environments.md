---
title: Add or change environments
description: Reshape your environment chain, wire per-environment GitHub Environment settings, and apply branch protection.
---

This guide covers adding an environment to an existing pipeline, configuring each environment (required reviewers, wait timers, branch policy), and applying those settings to GitHub.

## Add an environment

`environments` is an ordered list; position defines the promotion ladder. By default the last environment is the release stage and the second-to-last is the prerelease stage. Each entry is a bare name (an environment with no extra settings) or an object carrying that environment's name, optional `role`, and inline settings. Add an entry at the position you want, then regenerate:

```yaml
environments: [dev, staging, prod]
```

```bash
cascade generate-workflow -f
```

cascade adds the new environment's `state.<env>` entry automatically the next time orchestrate or promote finalizes; you never hand-author `state:`. Appending to the end of the list shifts which environment is the release stage, since that role defaults to the last position, so reorder deliberately rather than just appending if you want to keep an existing environment as production. To pin the release stage regardless of order, set `role: release` on that entry (see [Roles](#pin-a-role-explicitly)).

## Per-environment config

Per-environment settings live inline on an environment's object entry, replacing the bare string. All fields are optional and additive; a bare-string entry carries none of them.

```yaml
environments:
  - dev
  - name: prod
    gha_environment: production
    required_reviewers: ["octocat", "team/ops"]
    wait_timer: 10
    branch_policy: protected
```

| Field | Purpose |
|-------|---------|
| `gha_environment` | Maps this cascade environment to a GitHub Environment: native deployment records, `environment_url`, required reviewers, wait timers, env-scoped secrets. |
| `required_reviewers` | User or team slugs (for example `octocat`, `team/ops`) that may approve a deployment. |
| `wait_timer` | Delay in minutes before a job targeting this environment runs. GitHub accepts 0 to 43200 (30 days). |
| `branch_policy` | `protected` (protected branches only), `custom` (only branches/tags matching patterns), or `all` (no restriction). Empty is treated as `all`. |

### Full field reference

A few more fields round out the block, mostly for the `custom` branch policy or operator record-keeping:

| Field | Purpose |
|-------|---------|
| `branch_patterns` | Branch name patterns allowed to deploy when `branch_policy: custom`. |
| `tag_patterns` | Tag name patterns allowed to deploy when `branch_policy: custom`. |
| `secrets` | Expected env-scoped secret **names** only. cascade never stores or emits values; create them out of band. |
| `variables` | Expected env-scoped variable **names** only, same rule as secrets. |
| `environment_url` | URL reported to the GitHub Deployments API for this environment's deployment status. |

GitHub Environment support is shipped: `gha_environment` drives native GitHub deployments and `environment_url`, and the fields above feed the `environments` command below. It lands in generated output today, not a "modeled but not emitted" state.

## Pin a role explicitly

By default the release and prerelease stages are positional: the last environment is the release stage, the second-to-last is prerelease. Set `role: release` or `role: prerelease` on an entry to declare that stage explicitly, so reordering the list no longer silently changes which environment publishes.

```yaml
environments:
  - name: dev
  - name: prod
    role: release       # prod publishes even if it is not last
  - name: canary
    role: prerelease
```

`role` is optional; when omitted the positional default applies unchanged. At most one entry may declare `role: release` and at most one `role: prerelease`.

## Apply GitHub Environment settings with the `environments` command

`cascade environments` reads your manifest and emits a per-environment configuration file for an operator to apply. cascade never calls the GitHub API itself:

```bash
cascade environments
```

The output has one entry per manifest environment, in manifest order:

| Key | Contents |
|-----|----------|
| `environments[].name` | The cascade environment name. |
| `environments[].gha_environment` | The GitHub Environment to configure. |
| `environments[].environment` | The body to `PUT` to the Environments API (`wait_timer` and the branch-policy fields cascade can fully form). |
| `environments[].operator_todo` | Guidance that is not part of the API body: reviewer slugs to resolve to numeric IDs, and secret/variable names to create. |

Apply each entry by sending only its `.environment` object:

```bash
cascade environments | jq -c '.environments[] | {gha_environment, environment}' | \
  while read -r row; do
    env=$(jq -r .gha_environment <<<"$row")
    jq .environment <<<"$row" | \
      gh api -X PUT "repos/OWNER/REPO/environments/$env" --input -
  done
```

Required reviewers need a manual step: the Environments API takes numeric reviewer IDs, not slugs, so resolve each slug under `operator_todo.required_reviewers` and add it to the body's `reviewers` array yourself. Secrets and variables are names only under `operator_todo`; create them through the environment-secrets and environment-variables APIs and set values yourself.

Flags: `-c/--config` (auto-detects `.github/manifest.yaml`), `--manifest-key`, `-o/--output` (write to a file instead of stdout).

## Branch protection

`cascade branch-protection` emits a JSON wrapper for GitHub's branch-protection API. By default it recommends no protection body at all, because cascade cannot know which check-run contexts report on your pull requests: the orchestration jobs (Setup, and Finalize gated on setup's success) run on push (when the topology enables it) and workflow_dispatch, not `pull_request`, and the reusable-workflow caller jobs' inner names live in workflows cascade does not author. Requiring a context that does not report on pull requests could block every pull request (an unrelated producer reporting the same name would keep one green — a matching name alone proves neither the producer's identity nor its success):

```bash
cascade branch-protection --branch main
```

The output has two keys: `protection` (the PUT body, or `null` by default) and `operator_todo`. Reconcile the complete set of checks that actually report on your pull requests yourself — export the current settings, verify which contexts each producer runs on real pull requests and merge-queue groups — then pass that complete replacement set for an applicable body:

```bash
cascade branch-protection --branch main \
  --required-check 'ci / validate' --required-check 'e2e / integration'
```

With `--required-check` (one flag per context, exact names, no comma splitting), `protection` carries the full body: your contexts plus the retained defaults (one approving review, dismiss stale reviews, enforce admins, strict, linear history, conversation resolution). That PUT replaces the branch's entire protection configuration, so anything it cannot express (rulesets, app-bound checks, nondefault restrictions) must be reconciled externally.

Pass `--apply` to PUT the body directly instead of emitting JSON; it requires a scoped, repo-admin token via `--token` (or `GITHUB_TOKEN`), plus `--repo` (default `GITHUB_REPOSITORY`) and `--api-url` (default `GITHUB_API_URL`, then `https://api.github.com`). Without `--required-check`, `--apply` refuses before any network call; `--dry-run` previews that refusal without error. Export and keep the prior settings so the change can be reverted.

## The runner-override caveat

Per-environment (and per-callback) `runs_on` is validated-only: cascade parses and schema-checks it, but never emits it into generated YAML. GitHub Actions forbids a `runs-on:` key on a job that calls a reusable workflow with `uses:`, and every cascade-generated caller job is exactly that shape. So cascade-owned jobs are hardcoded to `ubuntu-latest`, and there is no way to point one environment's orchestration job at a different runner.

Your own callback workflows are unaffected: set `runs-on:` inside your `workflow_call` workflow's job as you would in any other GitHub Actions workflow. The restriction only applies to the caller job cascade generates.

---

**Prerequisite:** [Getting Started](/cascade/start/getting-started/) for a running pipeline to reshape.
**Next:** [Promote a release](/cascade/guides/promote/).
