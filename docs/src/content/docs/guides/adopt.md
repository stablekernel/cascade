---
title: Adopt an existing pipeline
description: Map an existing CI/CD pipeline onto cascade, keep the tools you already use, and split a monolithic workflow into callbacks.
---

This guide is for a repository that already ships code through some pipeline today. It shows how to map your existing stages onto cascade's callbacks, keep tools like release-please or goreleaser, and split a monolithic workflow apart.

## When to adopt vs start fresh

If you have no pipeline yet, skip this page. Go straight to [Getting Started](/cascade/start/getting-started/) and build a green-field pipeline there; re-walking that tutorial here would just duplicate it.

Come back to this page once you have:

- An existing lint/test, build, or deploy job in GitHub Actions (or another CI system).
- A release tool such as release-please, git-cliff, or goreleaser you want to keep.
- A single monolithic workflow that does everything in one pass, which you need to split before cascade can orchestrate it.

## Map your existing stages to callbacks

cascade owns orchestration: promotion, state, versioning, and the release boundary. You keep the verbs: build, deploy, validate, and publish stay your logic, each supplied as a `workflow_call` reusable workflow that cascade calls with a fixed input contract.

| You have today | In cascade | What changes |
|----------------|-----------|--------------|
| A lint/test job | A **validate** callback | Move the checks into a `workflow_call` workflow; cascade calls it with `environment`, `sha`, `dry_run` before build. If validate runs in the same pass as build and deploy today, see [Split a monolithic pipeline](#split-a-monolithic-pipeline). |
| A build/package step | A **build** callback | Move the step into a `workflow_call` workflow; declare `artifact_id` (and any tags) as outputs so they chain to deploys and to publish. |
| A deploy script or job | A **deploy** callback | Move the script into a `workflow_call` workflow; cascade calls it with `environment`, `sha`, `dry_run`, plus the build's declared outputs. If build and deploy are fused today, see [Split a monolithic pipeline](#split-a-monolithic-pipeline). |
| A release-tagging or retag step | A **publish** callback | Move it into a `workflow_call` workflow; cascade calls it once per build at the release boundary with `build_name`, `old_version`, `new_version`, `sha`, `artifact_id`. |
| Hand-rolled env-promotion scripts | cascade's promotion chain | Delete your promotion glue. cascade orchestrates, pins SHAs, and gates the release boundary for you. |
| Manual or tool-driven version bumping | Conventional-commit-driven version derivation | Your bump logic goes away; commit messages drive the semver, and this is required, not optional. |
| A changelog tool (release-please, git-cliff) | A **changelog** callback, or keep the tool standalone | See [Keep release-please or git-cliff](#keep-release-please-or-git-cliff). |
| A release tool (goreleaser) | An external release via `release_build.tag`, or keep the tool standalone | See [Keep goreleaser](#keep-goreleaser). |

Every callback is a reusable workflow with an `on: workflow_call` trigger; see the [Callback contract](/cascade/reference/callbacks/) for the full input/output shape of each callback type. A minimal manifest expressing the mapping above:

```yaml
ci:
  config:
    schema_version: 1
    trunk_branch: main
    cli_version: v0.16.2

    environments: [dev, staging, prod]

    validate:
      workflow: .github/workflows/validate.yaml

    builds:
      - name: app
        workflow: .github/workflows/build-app.yaml
        triggers: ["src/**", "Dockerfile", "go.mod"]

    deploys:
      - name: app
        workflow: .github/workflows/deploy-app.yaml
        depends_on: [app]

  state:
    dev: {}
    staging: {}
    prod: {}
```

## Keep release-please or git-cliff

Two supported paths, both configured under `changelog:` in the [manifest reference](/cascade/reference/manifest/):

- **Wrap it as a callback.** Point `changelog.workflow` at a reusable workflow that wraps your tool. cascade passes `changelog_base_sha`, `head_sha`, and `repo`; your workflow returns a `changelog` output that cascade uses when it cuts the release.
- **Disable and keep it standalone.** Set `changelog.disabled: true`. Your existing changelog workflow keeps running on its own trigger; cascade stops generating a changelog, and everything else (promotion, release) still works.

## Keep goreleaser

cascade has no dedicated "release callback" that receives `build_name`/`old_version`/`new_version`. Releasing is either cascade's own job or your external tool, configured under `release_build:`:

- **External release tool.** Keep your goreleaser step as a normal build or deploy callback that emits a tag output, then set `release_build.tag` to that `callback.output` reference. cascade defers the tag to your tool's output.
- **Disable and keep goreleaser standalone.** Set `release_build.disabled: true` to turn off cascade's release management and run goreleaser on its own trigger. Promotion keeps the component's normal environment ladder — the component still promotes through it, advancing state and running deploys — but the generated promote workflow emits no release step — no changelog, no release object create/update/prerelease/publish, no release-build dispatch, no publish callback — and no version is stripped or release record written. Per-component overrides are honored: disabling one component leaves its siblings' release flows intact. The disabled promotion runs under the deploy-only handshake: the generated preflight and finalize pass `--require-deploy-only-v1`, and both commands refuse a disabled manifest that omits it. The disabled promotion also refuses the shapes its per-hop graph cannot represent — external deploy lanes, a deploy `rollout` strategy, an operator-wired `environment` or `sha` deploy input, `--force`, and a first promotion into an unrecorded environment while rollback-on-failure is requested; the manifest reference's [Disabled promotion: refusals and pin rules](/cascade/reference/manifest/#disabled-promotion-refusals-and-pin-rules) lists each refusal with the fix. A multi-environment manifest with any disabled component must pin an explicit top-level `cli_version` (the handshake flag postdates the built-in default pin). Upgrade the `cli_version` pin and regenerate the workflows as one unit — an old workflow plus old binary can still publish release records for the disabled component, a regenerated workflow plus an old binary fails preflight on the unknown flag, and an old workflow plus a new binary is refused before any deploy or state write.

Omitting `release_build:` entirely uses cascade's defaults: it creates releases with conventional-commit changelogs.

## Split a monolithic pipeline

A common starting point is one workflow or job that lints, tests, builds, deploys, and tags a release in a single pass, often rebuilding the artifact at every environment. cascade cannot orchestrate that shape directly, so splitting it apart is the main adaptation work of adopting cascade.

cascade calls each stage separately: validate, then build, then deploy, then (at the release boundary) publish. Split your monolith along those seams:

- **Validate** (the lint/test portion) becomes its own callback that cascade runs before build.
- **Build** and **deploy** become separate callbacks. This split is load-bearing, not stylistic: cascade builds the artifact once, on the first environment, and promotes that same SHA-pinned artifact through every later environment, running only deploy there. A build step still living inside deploy would rebuild at every environment and break that guarantee.
- **Publish** (the release-tagging or retag step) becomes its own callback that fires once per build at the release boundary.

To make the build/deploy split:

1. **Extract the build** into its own `workflow_call` workflow that declares its artifact identifier (`artifact_id`, and any tag like `image_tag`) under `on.workflow_call.outputs`. cascade captures `artifact_id` into state and forwards declared outputs to dependent deploys.
2. **Extract the deploy** into its own `workflow_call` workflow that receives that identifier as an input of the same name. With `depends_on: [<build>]`, cascade chains the build's outputs into the deploy automatically.
3. **Stop rebuilding in deploy.** Remove any build steps from the deploy path. The deploy consumes the artifact identifier it is handed; the GitHub Environment gate lives on the job inside this deploy workflow, not on the caller cascade generates.

The result is the same logic you have today, separated along the seams cascade promotes and releases across. See the [Callback contract](/cascade/reference/callbacks/) for full validate, build, deploy, and publish skeletons.

## Choose a topology

Environment count is structural, and positional: the last environment is always the release stage, the second-to-last is the prerelease stage. Pick the shape that matches your project:

| Topology | Environments | Fits |
|----------|---------------|------|
| No-env | `environments` omitted | Libraries and CLIs that release without deploying anywhere. |
| 2-env | `dev`, `prod` | Smallest promotion chain with a prerelease stage. |
| 3-env | `dev`, `staging`, `prod` | The common default. |
| 4-env | `dev`, `staging`, `pre`, `prod` | Adds a dedicated prerelease stage before production. |

`cascade init --topology <name>` scaffolds any of these for you, or use `--envs` for a custom ordered list (for example `--envs staging,production`). See [Add or change environments](/cascade/guides/environments/) once your topology is running and you need to reshape it.

If your repository already has commits before its first dispatch, see
[`initial_build_inventory`](/cascade/reference/manifest/#first-dispatch-with-no-history):
without recorded state, setup anchors on the last commit, so a build whose
sources changed earlier can be skipped on the first run. The opt-in makes that
first dispatch select every configured build instead — trigger matching is not
evaluated against an empty base.

## Adopt read-only first with checks_only

A repository can adopt cascade for review before installing any writer. Set
[`checks_only: true`](/cascade/reference/manifest/#checks_only) alongside at least one
check lane, and `plan`, `generate-workflow`, and `verify` all agree on a reduced,
read-only file set: the enabled checks and nothing else. No orchestrate, promote,
release, state write, or manage-release action is installed, so no release or deployment
credential is needed:

```yaml
 ci:
   config:
     trunk_branch: main
     checks_only: true
     # checks-only needs a CLI that supports the mode: pin a cascade release
     # you have verified includes it (the built-in default pin predates
     # checks_only, and a moving ref like beta tracks a branch, not a
     # verified release). The generated checks fail closed on an
     # incompatible CLI either way.
     cli_version: vX.Y.Z
     drift_check:
       enabled: true
```

The mode has its own contract: write-capable companions (`drift_check.comment`,
`pr_preview.comment`, `reconcile.enabled`), a custom `manifest_key`, an unpinned default
`cli_version`, and the writer-side generate flags are all refused, and `verify` reports
every stranded cascade-marked file if you transition in either direction. Generation roots
the checks at the manifest root and refuses to overwrite a symlink or an unmarked file
(even under `--force`), so a retained callback at a managed path stops the run instead of
being clobbered. Review and remove reported files by hand; cascade never deletes, and
hand-written files are never touched. When the review period ends, unset `checks_only` and
regenerate to install the full pipeline.

## After upgrading: builds without recorded success re-run

After upgrading from v1.2.4 or earlier, the first orchestrate re-runs every build without a recorded success — including path-filtered ones — even when its trigger paths did not change. A healthy build without a record runs once, succeeds, and is recorded; only a build that is actually broken keeps failing each run until it is fixed or removed. The setup log names each one (`baseline unknown - will run on every dispatch until it succeeds`). The details, including how a brand-new repository's first run differs, are in [Builds without recorded success](/cascade/reference/manifest/#builds-without-recorded-success).

---

**Prerequisite:** [Getting Started](/cascade/start/getting-started/) for install and a first pipeline.
**Next:** [Add or change environments](/cascade/guides/environments/).
