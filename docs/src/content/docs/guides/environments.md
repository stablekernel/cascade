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

`cascade branch-protection` prints a static branch-protection ownership note for the trunk. It never recommends, requires, clears or applies branch-protection rules and does not report which checks the generated workflows run: which checks block a merge is the repository owner's decision, made and enforced in GitHub:

```bash
cascade branch-protection --branch main
```

The output has two keys: `protection` (always `null` — no protection body is emitted) and `operator_todo` (companion guidance that is not part of any API body). Apply nothing; cascade leaves existing rules untouched.

The earlier behaviors that emitted a protection body and offered `--apply` were removed because deciding protection policy is not cascade's job. In particular, never pipe this command's output through `jq .protection` into a protection PUT: the report no longer carries a protection body. If a pipeline still does this, retire it before upgrading.

Decide per repository which checks should block a merge and apply the protection policy you choose yourself in GitHub's settings or API. Keep a copy of the current rule set before changing anything, and read the result back after.

## The runner-override caveat

Per-environment (and per-callback) `runs_on` is validated-only: cascade parses and schema-checks it, but never emits it into generated YAML. GitHub Actions forbids a `runs-on:` key on a job that calls a reusable workflow with `uses:`, and every cascade-generated caller job is exactly that shape. So cascade-owned jobs are hardcoded to `ubuntu-latest`, and there is no way to point one environment's orchestration job at a different runner.

Your own callback workflows are unaffected: set `runs-on:` inside your `workflow_call` workflow's job as you would in any other GitHub Actions workflow. The restriction only applies to the caller job cascade generates.

---

**Prerequisite:** [Getting Started](/cascade/start/getting-started/) for a running pipeline to reshape.
**Next:** [Promote a release](/cascade/guides/promote/).
