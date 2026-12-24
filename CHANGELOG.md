# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).
Entries from 0.2.1 onward are derived from the conventional-commit history, the
same source the release automation uses to build the notes on each
[GitHub Release](https://github.com/stablekernel/cascade/releases), so this
file and the release notes cover the same set of changes. Each versioned
section below is rolled out of [Unreleased] when its release is cut. The
manifest schema is versioned with a single integer `schema_version`; the
schema-version
compatibility policy is documented in
[versioning and schema compatibility](https://stablekernel.github.io/cascade/reference/versioning/).
A `Migration` section is added to any release that bumps `schema_version`.


## [Unreleased]

### Added

- **orchestrate:** `initial_build_inventory: true` opts the first dispatch
  into an explicit empty baseline (#731). Without recorded state, setup
  anchored change detection on `HEAD~1` (or the initial commit), which answers
  "what changed in the last commit?" — so a first dispatch trailing several
  commits skipped a build whose sources changed in an earlier one. With the
  opt-in and no recorded history for the selected environment, a build's base
  SHA is explicit empty and setup selects every configured build — trigger
  matching is not evaluated against an empty base, so even a build whose
  trigger paths match nothing runs. Repository-wide (never overridden per
  component); deploy bases are never blanked; recorded run state (an aggregate
  SHA or version, a build/deploy entry, a divergence ref, or a previous
  snapshot) is history: the option then has no effect and build selection
  follows the `successful_sha` proof rule (#729), while metadata-only
  bookkeeping (who or when a row was committed, the recorded divergence base)
  is not history — a row carrying only those still counts as having no
  recorded history, so the opt-in still applies to it; a build that succeeds
  can enable its linked deploy on that same dispatch, subject to the deploy's
  existing gates, and its recorded leaf keeps the later no-change skip.
  Omitted or false keeps the #729 selection behavior unchanged. The runtime
  CLI pin must support the option: upgrade the setup CLI and regenerate the
  workflows together.
- **generate:** a `cli_source` manifest field (#679) names the `owner/repo`
  distribution the generated workflows install the cascade CLI from. Action
  mode references that distribution's setup-cli action, binds its `source:`
  input and follows with a fail-closed `Confirm CLI source` step; binary mode
  points the release downloads and the cosign certificate identity at it (dots
  in a custom slug are escaped so the identity matches literally). Unset, every
  generated file is byte-identical to the upstream behavior. The value is validated
  as a literal owner/repo slug and is global — components cannot override it —
  and the fork must carry the pinned `cli_version` ref plus a source-aware
  setup-cli action.

- **generate:** a custom `cli_source` in action mode requires a reviewed,
  immutable action pin (a concrete `cli_version`, `pin_mode: sha`, and the
  matching `cli_version_sha`); a movable ref could resolve to a setup-cli
  action that predates source awareness and silently install the upstream CLI.
  Generation refuses a softer pin, and the emitted workflows verify the pinned
  commit's setup-cli action bytes against the reviewed composite before the
  action runs. A custom distribution's install — action mode, binary mode, and
  a fork's own reconcile companion — runs the strict custom installer: the
  signature bundle must be present, cosign must be available, and keyless
  verification against the source-anchored identity must succeed, with no
  sha256-only fallback (the default installer keeps its documented fallback).
  The setup-cli action ignores any preinstalled cascade, bypasses the cache,
  and publishes the install directory on PATH only after the verified
  executable probe, so a restored or poisoned binary can never satisfy a
  custom source. A fork's own reconcile regeneration stays in own-repo mode
  with the tree's existing install mode, so a pin adoption cannot flip the
  self-install to another distribution.

- **generator:** `checks_only: true` installs a reduced, read-only cascade
  (#732). `plan`, `generate-workflow`, and `verify` all agree on the same
  file set: only the enabled check lanes (`validate_check`, `merge_queue`,
  `pr_preview`, `drift_check`) and nothing else — no orchestrate, promote,
  release, hotfix, rollback, reconcile, state write, or manage-release
  action — so a repo can adopt cascade for review before installing any
  writer, with no release or deployment credential. Validation requires at
  least one enabled lane and refuses the write-capable companions
  (`drift_check.comment`, `pr_preview.comment`, `reconcile.enabled`), a
  custom `manifest_key`, an unpinned default `cli_version` (the checks run the
  pinned CLI, and the mode postdates the built-in pin), and the writer-side
  generate flags — including a writer output path that merely ends in the
  default file name under another directory; `checks_only`
  is top-level only. Generation roots the checks at the manifest root, refuses
  to overwrite a symlink or an unmarked existing file even under `--force`,
  and `--validate-only` exits before rendering anything. `verify` now scans
  cascade-marked
  `.github/actions/*/action.{yaml,yml}` for orphans too (skipping symlinked
  actions directories, which are outside the managed surface), so a transition
  in either direction reports every stranded cascade-owned file instead of
  passing as falsely clean; hand-written files are never deleted. The binary
  install mode's drift repair hint now names `--cli-install=binary`.
  `cascade plan` gained `--cli-install`, matching verify.

- **lint:** `cascade lint --check-callees` fetches every cross-repo callback
  workflow at its ref through the `gh` CLI and fails on any input the
  generated call passes that the callee doesn't declare, or requires that the
  call doesn't pass, since GitHub rejects the run at startup for either. A
  callee it can't read is a warning. The generated Validate Manifest check now
  runs it with the job's token, so a mismatch fails the PR instead of the
  first orchestrate run.

- **generate:** `retries` now applies to promote deploys (#626). A promote
  deploy that declares `inputs` and `retries` replaces its matrix with one job
  per promotion target (`deploy-<name>-to-<env>`, every declared environment
  except the first), each gated on preflight's new `deploy_<name>_envs` output
  and each reading its resolved inputs from the new
  `deploy_<name>_inputs_<env>` outputs, so a retry re-invokes the callback for
  only the environment whose attempt failed. A promote deploy without declared
  inputs, and the prod deployment job, are already single-environment and get
  plain retry ladders, emitted through the same shared shim writer the
  orchestrate generator uses. Every promote result sink now judges the
  effective result across environments and attempts: the rollback gate fires
  only when some environment's ladder is exhausted (never when a retry rescued
  it), `DEPLOY_RESULT_<NAME>` stays a single aggregate value
  (`failure`/`success`/`skipped`) that drives `cascade promote finalize`'s
  pointer gate exactly as the per-job result did, and the GitHub Deployments
  status reflects each ladder's effective result. Manifests that do not use
  `retries` keep byte-identical promote output, including the matrix form and
  its `rollout` handling (`fail_fast`/`max_parallel` do not apply to a deploy
  while `retries` fans it out). Two behavior notes for manifests that adopt
  `retries` on an inputs deploy: the publish marker (the prerelease → release
  advance) is a metadata step, so the fan-out runs no deploy leg for it where
  the matrix previously invoked the callback once with
  `environment="release"` — no recorded state ever depended on that invocation
  (finalize skips the marker for per-deploy rows and preflight plans no
  deploys for it); and a single-environment component (an `environments:`
  override) has no promotion target, so its inputs deploy keeps the matrix
  form there. `run_policy` and `on_failure` remain
  orchestrate-only: promote has no dependency skips to bind `run_policy` to,
  and the `force` dispatch input is promote's continue-past-failure control.

### Changed

- **branch-protection:** BREAKING. `cascade branch-protection` no longer
  recommends, requires, clears or applies branch-protection rules: which
  checks block a merge is the repository owner's decision, made and enforced
  in GitHub. The command now emits an advisory report only — `protection` is
  always `null` and the companion guidance under `operator_todo` is not part
  of any API body — and existing protection rules are never touched.
  `--apply` was removed and exits with an error before any output, file
  write, token lookup or network call; `--token`, `--repo` and `--api-url`
  are accepted but ignored so scripts passing them get the clear refusal
  instead of an unknown-flag error, and no credential is read.

  Migrating from the previous behavior:

  - **Piped the report into a protection PUT**
    (`cascade branch-protection | jq .protection | gh api -X PUT …`): stop.
    The report no longer carries a protection body, so nothing it emits is an
    API body: do not pipe it into a protection PUT. Keep a copy of the
    current rule set before changing anything in GitHub's settings or API,
    and read the result back after.
  - **Used `--apply`** (directly or in a pipeline): remove the flag and the
    `--token`/`--repo`/`--api-url` inputs, review the emitted report, and
    apply the protection policy you choose yourself. cascade performs no
    writes, so no admin token is needed. A run that exits nonzero made no
    request and wrote no file.
  - **Relied on the recommended `Setup`/`Finalize` contexts**: those were
    orchestration jobs, not checks every pull request receives. Which checks
    block a merge is the repository owner's decision.

  Never pipe this command's output into a protection PUT; the report no
  longer carries a protection body.

### Fixed

- **release:** a draft no longer claims "Deployed to <env>" when nothing
  deployed. The generated finalize job runs after successful setup even when
  a required build failed, so its Manage Release step always executed and the
  environment input named the dispatch environment unconditionally — drafting
  "## Status: Deployed to Dev" for a candidate whose only deployment was
  skipped. The environment input is now claimed only on positive deploy
  evidence: at least one deploy ladder effectively succeeded (a rescued retry
  counts) and no deploy failed or was cancelled. A skipped deploy is neither
  evidence nor a veto, so an unrelated deploy whose triggers did not match
  does not block a sibling's claim. Manifests with no deploy callbacks, no
  environments, or no proven deployment keep the `prerelease` placeholder,
  which renders no status line. Retaining the draft and reporting the failure
  are unchanged. (#730)
- **state:** A failed build no longer leaves its attempted SHA behind as a
  successful baseline (#729). The no-environment finalizer advances
  `state.prerelease.sha` on every run — including a run whose build failed —
  and setup's base-SHA ladder treated that aggregate SHA as build proof, so
  the retry of a first failed run skipped the build it never produced. Setup
  now anchors a build only on its own recorded success leaf carrying a
  `successful_sha` marker equal to its `sha` — no deploy or aggregate SHA is
  ever build proof, because a `run_policy: force` deploy ignores its build
  failure (and `always` runs only on effective success or a skipped build, so
  neither proves the build succeeded) and past dependency gates cannot
  retroactively prove historical results. A leaf without proof (a legacy environments writer
  recorded a build leaf's sha without a marker — only when that build
  captured an id — and the legacy no-environment writer recorded only the
  aggregate; a build that never succeeded has no leaf at all) means
  "baseline unknown": the build re-runs on every dispatch until it
  provably succeeds — even if its trigger paths did not change — and a
  log line says so. The marker attests that the revision built;
  it is not proof of where `artifact_id` came from, so quiesce pre-upgrade
  writers before trusting ids. The generated
  Update Manifest step and orchestrate setup ship together: the writer now
  records a per-build success leaf for every build (not only builds with an
  `artifact_id` output), judged on the ladder's effective result so a
  retry-shim rescue records success with the winning attempt's artifact id —
  and a winning attempt that captured no id (or a build that declares no
  output) deletes any stale id rather than pairing it with the new SHA —
  while a failure, cancellation, skipped or missing result leaves the
  previous successful leaf untouched. The env-var key families in the
  finalize step are disjoint (`DEPLOY_RESULT_`, `BUILD_RESULT_`,
  `BUILD_ARTIFACT_`), so a deploy named like a build can no longer emit a
  duplicate key actionlint rejects. The #351 no-change skip survives,
  anchored on the proven leaf; aggregate-only legacy rows re-run per
  unproven build until one succeeds and then re-anchor, so the setup CLI and
  generated workflows must be upgraded together, and an old writer kept
  running against a new manifest keeps re-running its unproven builds
  until quiesced. (#729)
- **promote:** `release_build.disabled: true` now actually turns off release
  management during promotion. The generated promote workflow for a disabled
  component emitted the full release flow — changelog, release object
  create/update/prerelease/publish, release-build dispatch, publish callback —
  byte-identical to an enabled one, and the promotion runtime planned a virtual
  publish at the prerelease-to-prod boundary, stripped the RC suffix, and could
  deploy a stale release marker to prod. A disabled component now promotes over
  its real environment ladder: every version carries through unchanged, no
  release step is generated, no release record is written, and a promotion
  result still carrying release bookkeeping is refused before any state
  mutation. Deploys, state recording and rollback still run, but the disabled
  promotion now refuses the shapes its per-hop graph cannot represent:
  external deploy lanes, a deploy `rollout` strategy (`fail_fast`/
  `max_parallel`), an operator-wired `environment` or `sha` deploy input,
  `--force`, and a first promotion into an environment with no recorded
  revision while rollback-on-failure is requested (dispatch with
  `rollback_on_failure: false`, or seed the environment's state). Each
  refusal names the fix. Enabled (default) output is byte-identical.
- **promote:** A `release_build.disabled` component's promotion now plans and
  executes every hop of a multi-environment promotion at its own revision:
  each hop's deploy receives that hop's source revision, each hop's rollback
  restores that hop's pre-promotion revision, and recorded state reflects
  what each environment actually runs instead of broadcasting one hop's
  success across the plan. Disabled preflight and finalize calls carry a
  `--require-deploy-only-v1` handshake — the preflight proves the config
  disables release management and binds the plan with a digest and binary
  identity the finalize re-verifies before any state write — and both
  commands refuse a disabled manifest that does not acknowledge it. The
  mixed-version matrix: an old workflow plus old binary is unmodified and
  can still publish release records for a disabled component, so upgrade
  promptly; a regenerated workflow plus an old binary fails the preflight
  step on the unknown flag, before any deploy; an old workflow plus a new
  binary is refused at the promote commands, before any deploy or state
  write. Upgrade the `cli_version` pin and regenerate the workflows as one
  unit; do not run a mixed set against a disabled component. Note that an
  unset or `latest` `cli_version` always lands in the old-CLI side of that
  matrix: it resolves to the built-in default pin, which predates the
  handshake flag.
- **config:** generating or validating a multi-environment manifest with a
  `release_build.disabled` component and no explicit `cli_version` is now
  refused, before any file is written. The disabled promote workflow's
  preflight passes `--require-deploy-only-v1`, and the built-in default pin
  that an unset or `latest` value resolves to predates that flag — every
  promotion of the regenerated workflow would fail preflight before any
  deploy. Pin an explicit `cli_version` (a conscious operator choice: the
  validation does not compare against the built-in default, so an explicit
  older version stays accepted and an incompatible one fails closed at
  preflight) or re-enable release management. `checks_only` already required
  the same explicit pin.
- **generate:** with `--own-repo`, a manifest that also enables `reconcile`
  no longer emits an active downstream adopter. The downstream companion
  (`cascade-reconcile-companion.yaml`) kept its name and its listener on the
  generated detector, but its regenerate runs without the own-repo contract,
  so on cascade's own tree it dropped the self-hosted release plumbing
  (source-build install, tag-only mode) and left the managed
  `pin-reconcile.yaml` on stale pins — two writers for one pin bump. In that
  combination the companion is now emitted inert: a read-only no-op with a
  note pointing pin adoption at the dedicated `pin-reconcile.yaml`, the only
  writer. The detector is unchanged and stays fully active. The reverse
  switch back is fail-closed: while the managed `pin-reconcile.yaml` is still
  present, plain `generate-workflow`, `plan`, `verify` and `reconcile` refuse
  with the retirement step named (delete the companion and commit the
  removal) instead of silently restoring the active adopting companion
  beside it — `--force` and `--allow-orphans` do not waive the refusal.
  `cascade verify --own-repo` reports a stale active companion as drift until
  the inert bytes land. Output for every other manifest — including a plain
  downstream tree with `reconcile.enabled` — is byte-identical to the
  previous release. (#749)

- **fleet:** A selective `fleet-e2e` run now reconciles the requested
  repositories with the suites that actually ran. The `repos` selector is
  validated against the fleet roster before the repin job runs: unknown short
  names (matched literally, globs are never expanded), `all` mixed with other
  values, separator-only input and a dependent (`artifact-a`, `artifact-b`)
  without `primary` are rejected with the remedy named, instead of silently
  running a partial lane on a green gate. The aggregate gate now requires the
  plan job to succeed and each lane's plan flag to match its job result
  exactly — a selected lane that reports `skipped` fails the gate instead of
  passing. The plan summary reports the selected repos, resolved matrices and
  the dependents' primary prerequisite. (#733)
- **hotfix:** finalize now records the image a hotfix built (#707). The
  generated finalize step passed no build results, so a hotfix never updated
  `builds.<name>` and the environment kept the artifact from before the
  hotfix. The hotfix rollback lane reads its `image_digest` from there, so a
  rollback after stacked hotfixes redeployed the wrong image. Finalize now
  needs every build job and passes each one's result, and the `artifact_id`
  of each build whose callback declares that output, through a new `cascade hotfix finalize --build-artifact name=artifact_id`
  flag. A successful build whose callback declares no `artifact_id` output
  clears the previous id rather than pairing the pre-hotfix digest with the
  new SHA, matching the generated writer's success-only invariant.
  The rollback lane's `image_tag`, read from the environment's version,
  is unchanged; what it should be is #664.

- **git:** a push the remote refuses (a GH013 rule violation, a protected
  branch) now fails fast whatever digits its output carries. The retry
  classifier treated any "429" in the output as a rate limit, so a temp path
  or a commit hash containing those digits turned a permanent refusal into ten
  retries with backoff (#713). It now matches a 429 only as an HTTP status,
  as the state-write classifiers already did.

- **generate:** a cross-repo callback receives `dry_run` again only when it
  opts in with `supports_dry_run`, as it did before #711. #711 assumed every
  cross-repo callee declares `dry_run`, so a cross-repo build whose workflow
  doesn't declare it (cascade-example-artifact-a's `build-shared.yaml`) got the
  input, and GitHub rejected the fleet's primary orchestrate run at startup
  from v1.2.0-rc.0. Generation still never reads another repository, so its
  output doesn't depend on network access or a callee's current ref;
  `cascade lint --check-callees` checks the assumption against the real callee.

- **generate:** Every lane that calls a deploy callback now goes through a
  required-input check (#710). External-block deploys and the standalone
  rollback workflow pass only `environment`, `sha` and `dry_run`, so a local
  callee that requires any other input (an operator input such as `cluster`,
  or `image_tag` / `image_digest`) now fails `generate-workflow`, naming the
  deploy and the input, instead of generating a call GitHub rejects at
  dispatch. External-block deploys were checked only for the image inputs and
  only when rollback jobs were emitted; the standalone rollback workflow had no
  check. A cross-repo callee is unchanged.

- **generate:** Promote's matrix and per-environment deploy jobs now gate the
  manifest-wired operator inputs on the callee's declared `workflow_call`
  inputs (#706), the way orchestrate's operator-input threading always has:
  an input the local callee does not declare - a literal, a `matrix.*` value,
  or a `${{ vars.* }}` passthrough - is dropped instead of threaded, so a
  promote no longer passes an input GitHub rejects at parse. A cross-repo
  callee is unchanged: the standard-contract fallback seeds every
  manifest-wired input as declared, so its wiring threads exactly as before.
  The byte-identical baseline is unmoved; its manifest wires no deploy
  inputs.

- **generate:** `cascade generate-workflow` now warns about two declared-input
  hazards #706 leaves visible, through the warning channel it already prints
  (#706). A callback that sets `supports_dry_run` while its workflow does not
  declare the `dry_run` input can never receive the dry-run signal - GitHub
  rejects an undeclared input - so a dry-run dispatch runs it exactly like a
  real one; and a deploy callback whose workflow does not declare `sha`
  cannot be keyed to a rollback target: the promote rollback jobs and the
  standalone rollback workflow re-invoke it with the environment alone, and
  it redeploys its own default ref. Both warnings name the callback and its
  workflow and say what to declare; cross-repo callees are skipped because
  their inputs cannot be read (the standard contract assumes they declare
  both). The warnings are advisory - generation proceeds. This also gives
  validate's `supports_dry_run` (parsed via `DryRunSupported`) a generating
  consumer again.

- **generate:** A deploy callback that declares `dry_run` now receives the
  null-safe passthrough on every lane that previously lacked it: promote's
  `rollback-<name>` jobs, the standalone rollback workflow's deploy jobs, and
  promote's external-block deploy jobs (`deploy-<name>` and
  `deploy-<name>-prod`) thread it exactly as the local deploy jobs and the
  hotfix rollback lanes do (#706). Previously only the local deploy jobs
  carried the passthrough, so a callee that declared `dry_run` required passed
  promote's required-input validation (the exemption counts the declared
  passthrough) and then failed the rollback call's dispatch for the missing
  input - and the external-block deploy jobs never threaded it at all. These
  lanes' passthrough renders `false` whenever their jobs actually run - the
  standalone rollback's and the external deploy jobs are gated on
  not-dry-run, and a promote rollback that fires during a dry-run promote
  re-invokes a `supports_dry_run` callback in emulation - so a real rollback
  or deploy still runs. The promote `image_tag`/`image_digest` refusal stays
  rollback-only and unchanged (#664 tracks the rollback image source). The
  byte-identical baseline moved accordingly: its deploy callback stub declares
  `dry_run` and its external-block deploys are cross-repo, so the promote
  rollback jobs (local and external-block alike, via the cross-repo contract),
  the standalone rollback's deploy jobs, and the six external deploy jobs
  (`deploy-<name>` and `-prod` for each external deployable) gain the
  passthrough line.

- **generate:** The last deploy call sites that passed undeclared inputs now
  follow the same declared-inputs rule as every other lane (#706). Orchestrate
  no longer auto-passes `environment` to a callback that does not declare it (a
  local callee there previously got a call GitHub rejects at parse); promote's
  matrix and per-environment deploy paths gate their auto-passed `environment`
  on the callee's declared `workflow_call` inputs instead of threading it
  whenever the manifest does not wire it; and promote's external-block deploy
  jobs (`deploy-<name>` / `deploy-<name>-prod`) gate `environment` and `sha` on
  the callee's declared inputs, so an external block that references a workflow
  living in the primary repo no longer threads inputs that callee does not
  declare. A cross-repo callee keeps the standard-contract fallback on every
  one of these paths, so it receives the same inputs as before - including
  `sha` on the matrix and per-environment paths, which the old local-parse
  lookup (it never read a cross-repo file) silently dropped there. The
  byte-identical baseline moved with the orchestrate half: its build stubs
  declare no `environment` input (image-build declares only os/arch,
  bundle-build only image), so the three orchestrate build jobs lose their
  `environment` line and build-docs loses its whole `with:` block; the two
  deploy jobs keep theirs because their stub declares it.

- **generate:** The promote workflow's single-environment and prod deploy jobs
  (`deploy-<name>` without declared inputs, and `deploy-<name>-prod`) now gate
  the `environment` and `sha` inputs they thread to a deploy callback on the
  callee's declared `workflow_call` inputs (#706), the same rule the promote
  rollback jobs and the promote dry_run pass-through already follow and the
  hotfix lanes set, with the standard cross-repo contract
  (environment/sha/dry_run) as the fallback for a callee whose workflow cannot
  be read locally. Both jobs previously threaded environment and sha
  unconditionally, so a local callee that declared neither - or only some - of
  them produced a reusable-workflow call GitHub rejects at parse. A callee that
  declares none of the contract inputs now gets no `with:` block, one that
  declares only some receives those alone, an unreadable local callee gets no
  `with:` block rather than inputs its callee might reject, and the declared
  `image_tag`/`image_digest` inputs keep their existing preflight sources. The
  retry shims re-invoke the same gated `with:` block, so a retried deploy is
  subject to the same rule. The byte-identical baseline golden moved
  accordingly and deliberately: its deploy callback stub declares
  `environment`, `bundle`, and `dry_run` but not `sha`, so the baseline promote
  workflow no longer passes `sha` to a callee that does not declare it - the
  exact shape the issue called out.

- **generate:** The standalone rollback workflow (`cascade-rollback.yaml`) now
  gates the `environment` and `sha` inputs its deploy jobs thread to a deploy
  callback on the callee's declared `workflow_call` inputs (#706), through the
  same shared `declaredCallbackInputs` helper every other deploy lane uses,
  with the standard cross-repo contract (environment/sha/dry_run) as the
  fallback for a cross-repo callee and no `with:` block for a local callee that
  declares none of the contract inputs. The deploy jobs previously threaded
  environment and sha unconditionally. The baseline golden moved the same way
  as promote's: the stub callee does not declare `sha`, so the rollback deploy
  jobs no longer pass it.

- **generate:** Orchestrate's `dry_run` pass-through now follows the callee's
  declared `workflow_call` inputs rather than the `supports_dry_run` opt-in
  (#706), the same change promote's dry_run pass-through already made: a
  callback that declares `dry_run` receives the null-safe boolean passthrough
  whether or not it opts in, and a callback that does not declare it never
  receives the input - previously a `supports_dry_run` callback whose workflow
  did not declare `dry_run` got a reusable-workflow call GitHub rejects at
  parse. This covers build and validate callbacks too: the shared emission
  (`standardWithInputLines`) serves all three callback types, so a build or
  validate callback that declares `dry_run` receives the passthrough on
  orchestrate exactly as a deploy callback does. `supports_dry_run` keeps only
  its skip role: promote's deploy jobs still run during a dry-run promote
  instead of being skipped when it is set. Orchestrate has no generator-side
  dry-run skip for a callback, so there the field no longer affects emission at
  all, and `validate`'s `supports_dry_run` is now advisory (documented as
  such). A deploy callback that declares `dry_run` required now generates on
  every surface; on orchestrate it previously failed generation unless the
  deploy also opted in, even though the opt-in never made the emitted call
  carry the input. The baseline orchestrate golden gained the passthrough on
  its two deploy jobs because the stub callee declares `dry_run`; on a real
  run the line renders the same `false` a boolean `dry_run` input defaults to.

- **generate:** The promote workflow's rollback jobs no longer thread
  `image_tag` to a deploy callback that declares it (#698). The value they
  threaded was preflight's `changelog_base_sha` - the target environment's
  pre-promote commit SHA - which is not an image tag; on the deploy paths
  `image_tag` carries the promoted artifact's version (preflight's
  `source_image_tag`). Preflight resolves no image tag for the rollback target,
  so a declared `image_tag` is now left out of the rollback `with:` block and
  the rollback redeploys by `sha` alone. Threading the rollback target's real
  image tag needs a new preflight output and remains follow-up work.

- **generate:** Generation now refuses a manifest whose promote rollback jobs
  would call a deploy callback that requires `image_tag` or `image_digest`
  (#698). Since the rollback `with:` block no longer threads `image_tag`, the
  rollback call would omit a required input and fail its dispatch, so
  generation fails instead with an error naming the deploy and the input and
  saying the promote rollback jobs have no source for it yet (#664 tracks
  giving rollback a real image-tag source). The refusal follows the rollback
  jobs' own emission condition - at least one environment and at least one
  deploy, local or external-block - so a manifest with no environments, and a
  callee that declares `image_tag` only as optional, still generates. This is
  a breaking validation change, and a deliberate one: what the rejected
  manifests relied on was a commit SHA being passed as `image_tag`. Make the
  input optional until rollback resolves the rollback target's real image
  tag (#664).

- **generate:** The promote workflow's `rollback-<name>` jobs now gate the
  `environment` and `sha` inputs they thread to a deploy callback on the
  callee's declared `workflow_call` inputs, with the standard cross-repo
  contract (environment/sha) as the fallback for a callee whose workflow cannot
  be read locally (#698). GitHub rejects a reusable-workflow call that passes an
  input the callee does not declare, and the rollback jobs previously threaded
  both unconditionally; a local callee declaring no contract inputs now gets no
  `with:` block and one declaring only some of them receives those alone - the
  same rule the hotfix deploy and rollback lanes follow (#696). The shared
  declared-inputs helper the hotfix generator introduced is now a package-level
  function both generators call, so no call site carries its own copy.

- **generate:** The promote workflow's `dry_run` pass-through now follows the
  callee's declared `workflow_call` inputs rather than `supports_dry_run`, so a
  promote never passes a `dry_run` input GitHub would reject at parse (#698). A
  deploy callback that declares `dry_run` receives the null-safe boolean
  passthrough on every deploy path (matrix, single, and prod), including
  cross-repo callees via the standard contract; `supports_dry_run` keeps its own
  role of keeping a deploy job running (instead of skipped) during a dry-run
  promote. Promote's required-input validation counts the passthrough for a
  callee that declares `dry_run`, mirroring the orchestrate agreement (#684), so
  a callback declaring `dry_run` required passes generation instead of being
  rejected as unprovidable while the emitted `with:` block satisfies it.

- **generate:** The orchestrate and promote generators now group consecutive
  `>>` redirects to the same file into one `{ ...; } >> file` block in the
  generated scripts, so shellcheck's SC2129 (grouped-redirect style) no longer
  fires in the emitted workflows (#700). The orchestrate summary step's header,
  callback rows, and outputs header collapse into a single
  `$GITHUB_STEP_SUMMARY` group, the per-output table-header pair gets its own
  group, and the promote release-data step's `$GITHUB_OUTPUT` writes group per
  branch. Only consecutive redirects to the same file are regrouped - the
  per-output rows and the no-outputs notice keep their single redirects - and
  the written bytes and statement order are unchanged. The dogfooded
  `orchestrate.yaml` and `promote.yaml` are regenerated onto the new style, and
  CI's workflow-lint and the cli-install selftest drop their `-e SC2129`
  exclusions, which existed only to mask this generator style, so the rule is
  now enforced.

- **generate:** Promote's required-input validation is lane-aware: an operator
  input a manifest declares under a deploy's `inputs:` counts as available
  only on the matrix deploy job, the one promote job that threads it. The
  prod deploy job, the rollback job, and the single-environment deploy path
  call the same callback without operator inputs, and GitHub rejects a
  reusable-workflow call that omits a required input (the same shape
  actionlint's `[workflow-call]` check refuses), so a callback declaring an
  operator input `required: true` fails generation with a message naming the
  deploy, the input, and the lane(s) that omit it. The contract inputs
  (`environment`, `sha`, `image_tag`, `image_digest`) remain available on
  every lane, and a required input that is neither a contract input nor
  manifest-declared still fails with the previous message, whose available
  list now includes the manifest-declared inputs.

- **generate:** The hotfix workflow's `deploy-<name>` and `rollback-<name>` jobs
  now thread the full deploy input surface to the configured deploy callback
  instead of only the `environment`/`sha`/`dry_run` contract (#697). Operator
  inputs (`inputs:`/`env_inputs:`) ride a one-entry matrix the context job
  resolves at run time for the target environment (promote's
  `DEFAULT_INPUTS`/`ENV_INPUTS` payload routed through step `env:`, with
  `${{ state.* }}` references resolved at generation time as promote resolves
  them and passthrough expressions such as `${{ vars.x }}` emitted verbatim);
  the deploy lane threads `image_tag`/`image_digest` from the `depends_on`
  builds' declared `workflow_call` outputs (`image_tag` and `artifact_id`);
  and the rollback lane threads the N-1 refs the context job reads from
  manifest state alongside the rollback SHA (`rollback_image_tag` from the
  environment's recorded version, `rollback_image_digest` from the first
  non-empty build `artifact_id`). The cascade-owned input names
  (`environment`, `sha`, `dry_run`, `image_tag`, `image_digest`) always
  thread with the lane's own value - an operator input carrying one of those
  names is dropped rather than overriding the lane's - and values referencing
  `${{ matrix.* }}` or `needs.<job>` (other than `context`), or a passthrough
  with no `inputs:` default, are left out because no hotfix lane can resolve
  them for the run-time target environment. Every line stays gated on the
  inputs the callee declares, so a deploy declaring none of the new surface
  generates byte-identical output. A deploy callback that declares a required
  input a hotfix lane cannot supply now fails `cascade generate-workflow` -
  the hotfix port of promote's required-input validation, evaluated per lane
  (the deploy job and the rollback job both call the callback, so a required
  input must be suppliable on each): `image_tag`/`image_digest` count as
  supplied on the deploy lane only when a `depends_on` build declares the
  matching output (`image_tag`, `artifact_id`), so a required image input with
  no producing build fails with an error naming the deploy, the input, and
  the deploy lane - the rollback lane's manifest-state reads alone do not
  satisfy it. The matrix `include:` guards on `needs.context.result ==
  'success'` and falls back to `[]`: the hotfix file carries both triggers,
  the context job runs only on the merged-pull-request path, and a runner
  that evaluates every job's `strategy` even on the dispatch path (act does,
  before the `if:` gates) would otherwise feed `fromJSON` the skipped job's
  unresolved output and die parsing the matrix; the fallback keeps that path
  evaluable while the merged path - where the context job always succeeded -
  threads the real one-entry matrix unchanged.

- **generate:** The hotfix workflow's `deploy-<name>` and `rollback-<name>` jobs
  now invoke the configured deploy workflow instead of printing the deploy they
  stand in for and succeeding (#678). Each deploy is a reusable-workflow call on
  the merged hotfix commit; each rollback re-invokes the same callback keyed on
  the pre-hotfix SHA the context job resolves from the manifest, on the existing
  failed-deploy gate. Both thread the callback contract's `environment`, `sha`,
  and `dry_run` inputs, each gated on the inputs the callee declares (the same
  rule the hotfix build jobs follow, so a call never passes an input GitHub
  would reject at parse). A green hotfix run therefore deploys the fix;
  previously it cherry-picked, built, and finalized but shipped nothing unless
  the operator ran the deploy workflow by hand. The deploy and rollback caller
  jobs are `uses:` jobs, which cannot carry a job-level `environment:` key, so
  the target environment is threaded as the `environment` input and protection
  rules apply through the `environment:` key the callback declares on its own
  job - the same contract the promote and rollback workflows' deploy calls rely
  on.

- **generate:** A manifest build's `matrix:` now fans the hotfix workflow's
  build job out on the same strategy orchestrate's build job uses, instead of
  the hotfix build running once on the merged hotfix. The hotfix build job
  emits the build's `strategy:` block (sorted dimensions, `max-parallel`,
  `fail-fast`, through the same `writeStrategyBlock` orchestrate uses) and
  threads each declared matrix dimension into the callback's `with:` block as
  `${{ matrix.<key> }}`, ordered after the standard inputs like orchestrate's
  emission, so a matrix build produces one artifact per leg and a
  matrix-keyed build input resolves per leg. A matrix-keyed operator input
  (`inputs:` whose value references `${{ matrix.* }}`) now threads when the
  build declares a matrix, exactly as orchestrate threads it for the same
  manifest; a build that declares no matrix still leaves such inputs out,
  since there is no matrix context to resolve them. Emitted workflows are
  unchanged for builds without `matrix:` (#683).
- **fleet:** The dispatch-suite action now fails fast, before dispatching,
  when the target suite workflow is not active. GitHub silently drops a
  workflow_dispatch against a disabled workflow (the dispatch call succeeds
  but no run is created), so a lane against a workflow GitHub disabled for
  inactivity -- or that someone disabled by hand -- spent its whole recovery
  budget chasing a run that never existed and then died with the opaque
  "Could not recover a ... run" error. The action now reads the workflow's
  state first and fails at once with an error naming the repo and the
  workflow and saying how to re-enable it (`gh workflow enable`). An active
  workflow, and a state lookup that itself fails, dispatch exactly as
  before; no token or permission change.

- **generate:** Required-input validation now agrees with the emitted `with:`
  block instead of a hard-coded standard-input list (#684). A callback that
  marks a declared matrix dimension `required: true` generates, because both
  surfaces thread it as `${{ matrix.<key> }}` (the hotfix lane since the
  matrix fan-out above); a callback that opts into dry-run emulation and
  requires `dry_run` generates, because the passthrough threads it and
  `dry_run` is a reserved dispatch-input name no manifest wiring could
  satisfy; and a manifest input whose value references `${{ matrix.* }}`
  counts when the build declares a matrix (both surfaces fan out and resolve
  it per leg) and still fails without one. Validation counts the exact lines
  `standardWithInputLines` emits, so the validator can no longer disagree
  with emission on which inputs are standard; a required input naming no
  declared dimension, standard line, manifest input, or dependency output
  still fails with the unchanged message.

- **generate:** A zero-environment (release-only) manifest whose callback
  requires the `environment` input now fails generation with the unchanged
  "cannot be provided" message, instead of generating a reusable-workflow
  call that carries no `environment` line and fails the dispatch on real
  GitHub. This is a breaking validation change: manifests that generated
  before are rejected now. The fleet example repositories were scanned for
  the shape in this change and none carries it (the zero-environment
  examples' build callbacks declare only an optional `sha`). A repository
  that hits the new rejection should either declare environments or stop
  requiring `environment` on the callback, matching what the emitted call
  can actually provide.

- **init:** The scaffolded build callback no longer declares the `environment`
  input as required. `cascade init --no-env` scaffolds a release-only
  manifest whose generated build call carries no `environment` line, so the
  scaffold was shipping a shape whose reusable-workflow dispatch fails on
  real GitHub (and which required-input validation rejects once it learns to
  check the shape). The scaffold's build stub declares `environment` as
  optional, which every topology generates and dispatches.

- **generate:** Callbacks that require an operator input the manifest
  passes under that callback's `inputs:` no longer fail generation.
  `validateRequiredInputs` now counts the manifest-wired inputs the
  generator actually threads through the callback's `with:` block
  (computed through the same `operatorInputLines` call, with the same
  standard-input skip set, so only declared inputs whose values really
  render count), instead of rejecting every required input that is neither
  a standard input nor a dependency output. A required input that is
  neither standard, manifest-passed, nor dependency-output still fails with
  the same message, and emitted workflows are unchanged. A manifest input
  whose value references the `matrix` context does not count when the build
  declares no matrix (there is no matrix context to resolve it, and the
  hotfix lane leaves the value out); with a matrix declared it counts, per
  the validation-agreement entry above.

- **generate:** The hotfix workflow's build jobs now pass
  `environment: ${{ needs.context.outputs.target_env }}` to build callbacks
  that declare the standard `environment` input, so a callback declaring it as
  required no longer fails the reusable-workflow dispatch on a merged hotfix.

- **generate:** The hotfix workflow's build jobs now thread a manifest build's
  operator-declared `inputs:` to the callback under the same rules as
  orchestrate: only inputs the callee declares, after the standard
  `environment`/`sha`/`target_env` inputs (which win and are not duplicated),
  with identical value rendering, a stable sorted order, and `{{ state.* }}`
  references resolved at generation time from the manifest state exactly as
  orchestrate resolves them (an unresolved reference fails generation).
  `env_inputs:` remain unthreaded, matching orchestrate's own build callbacks,
  and matrix-keyed inputs are left out of hotfix builds that declare no
  matrix (no matrix context exists to resolve them; a build that declares
  one fans out per the matrix fan-out entry above, and its matrix-keyed
  inputs thread). `needs.*` references other than `needs.context.*` are
  left out too: the hotfix build job's only need is `context`, so such a
  reference renders as a job the build job cannot resolve (actionlint rejects
  it), where on main the input was not passed and the callee's default
  applied.
- **generate:** A required callback input satisfied only by a manifest value
  referencing `needs.<job>.*` (other than `needs.context.*`) no longer counts
  as providable: `validateRequiredInputs` leaves such a value out of the
  manifest-input count, mirroring the hotfix lane's drop of the same
  references, so validation agrees with what hotfix emits and a manifest
  whose hotfix build dispatch would fail at run time for a missing required
  input is rejected at generation. A `needs.context.*` value and a literal
  that merely contains the text still count, and the failure message is
  unchanged.

- **generate:** A dry-run `orchestrate` dispatch (`dry_run: true`) no longer
  mutates real state in the `finalize` job. The `Manage Release` step now
  forwards `dry_run` to `cascade manage-release --dry-run` (whose existing
  `printDryRunPlan` gate previews the plan instead of cutting a real tag and
  release), the `Update Manifest` step previews the state edit and exits before
  its commit/push loop, and the `Dispatch Release Candidate Build` step is
  suppressed so no external release run is triggered. Previously a rehearsal
  dispatch created a real tag and release and committed real state to trunk.
  The `manage-release` composite action gains a `dry_run` input to carry the
  flag; action-mode output is otherwise unchanged.

- **verify:** `cascade verify` (and the generated `cascade-drift-check.yaml`,
  which runs it) always re-planned every generator assuming the default
  `action` `--cli-install` mode, so a repo generated with
  `--cli-install=binary` reported every Setup CLI step as spurious drift,
  permanently, with no way to reconcile it. `verify` now accepts its own
  `--cli-install` flag, threaded through to every generator `Plan` builds, and
  the drift-check generator's emitted `cascade verify` invocation now passes
  `--cli-install=binary` when that is the mode it was generated in. Action-mode
  output is unchanged.

- **release:** A release cut that materializes a git tag now fails closed when the
  tag already exists at a different commit, instead of treating the
  `422 reference already exists` response as an unconditional success. The old
  behavior was a silent no-op that left the tag frozen on the stale commit while
  the cut reported success. A tag already pointing at the target commit stays the
  genuinely idempotent case.

- **orchestrate:** Version derivation now advances the release-candidate counter
  past any tag that already exists at a different commit, so a stalled or
  rolled-back recorded state can no longer mint an rc number already published at
  another commit. A candidate already pointing at the current commit is reused
  unchanged, keeping the no-collision path identical.

- **ci:** The Release workflow's `Test` job now installs the SHA-pinned
  `actionlint` binary before `go test ./...`, matching the unit-test lanes in
  `validate.yaml` and `pr.yaml`. The emitted-workflow enforcement guard
  hard-fails under CI when `actionlint` is absent, so a release-time test run
  without it would fail its `Test` job and publish nothing. The install is
  pinned to the same version the `workflow-lint` job uses, so there is no
  version drift.

- **promote:** A matrix-based promote deploy (a deploy declaring inputs) now
  threads the per-promotion environment and sha to its reusable-workflow
  callback, matching orchestrate. The matrix path previously emitted only the
  declared manifest inputs, so the callback ran with an empty environment while
  the job name referenced `${{ matrix.environment }}`, a key the matrix builder
  never set. environment and sha are added to every matrix entry and passed in
  the `with:` block (sha only when the callback declares it, and neither when the
  manifest already wires it as an explicit input).

- **rollback:** The repository_dispatch dry-run guard now treats a JSON boolean
  `true` from `client_payload` and the string `'true'` from a workflow_dispatch
  input alike. A bare `!= 'true'` compared a boolean against a string, which
  GitHub Actions coerces numerically, so a natural `{"dry_run": true}` payload
  read as not-a-dry-run and a dry-run rollback ran real deploys and wrote
  rolled-back state. Without the trigger the output is unchanged.

- **generate:** A dependent deploy is now gated on the base deploy's effective
  result (the base job or any retry shim succeeded), so a base deploy rescued by
  a retry no longer skips the deploys that depend on it. The condition was
  reading the base job's immutable `result`, frozen at `failure` after a rescued
  attempt, and a deploy-on-deploy dependency also emitted the clause twice.

- **promote:** A dry-run promote no longer creates a real GitHub Deployment, and
  the Deployment's terminal status no longer counts a legitimately skipped deploy
  as a failure or omits the prod deploy result. The native-deployment lifecycle
  steps are gated on a non-dry-run run, and the status expression judges each
  deploy (including its prod job) on success-or-skipped.

- **state:** A single-component (flat) state write on a manifest that carries
  per-component state no longer destroys that state. The flat state map models
  environments only, so parsing a component-scoped manifest lifted
  `state.components` into it as an empty entry keyed `components`; rebuilding the
  whole `state` node from that map then collapsed `state.components` to `{}` and
  silently dropped every recorded component row while the write returned success.
  A finalize invoked without `--component` on such a manifest (a stale
  pre-migration workflow or a manual invocation) could land that loss on trunk.
  The flat write path now treats `components` as a reserved, unowned subtree: it
  is never rebuilt from the flat map and any existing subtree is preserved
  verbatim. A single-component manifest with no `components` subtree emits
  byte-identical output.

- **promote:** Promotion finalize no longer advances the environment pointer
  (`state.<env>.sha` and `state.<env>.version`) when an in-scope deploy
  terminally failed or was cancelled. Previously the pointer advanced to the new
  commit regardless of the deploy result, so with `rollback_on_failure` (the
  default) the auto-rollback job redeployed the environment's prior sha while
  state recorded the new one: state asserted a version the environment was not
  running. Finalize now gates the pointer advance on deploy success, mirroring
  the rollback finalize gate, and holds the pointer at its prior value when any
  in-scope deploy did not succeed, so a re-dispatch re-plans and retries the
  failed deploy. Per-deploy success rows are still recorded individually, so a
  partial success is not lost. A promotion whose deploys all succeed, or that
  advances an environment with no deploys, is unchanged.

- **generate:** A hotfix build callback no longer passes reusable-workflow inputs
  the called workflow does not declare. The hotfix build job unconditionally sent
  `sha` and `target_env` in its `with:` block, but GitHub Actions rejects a
  reusable-workflow call that passes an undeclared `workflow_call` input, so every
  hotfix build failed at parse on real GitHub. Each input is now gated on the
  callback's declared inputs, mirroring the orchestrate path; a callee that
  declares neither gets no `with:` block. Only the hotfix workflow's build `with:`
  block changes, and only where the callee does not declare the input; all other
  generated output is byte-identical.

- **generate:** `on_failure: continue` is now rejected at config validation
  instead of emitting an invalid workflow. cascade emits every callback as a
  reusable-workflow call (`jobs.<id>.uses`), and GitHub Actions forbids
  `continue-on-error` on such a job, so the emitted workflow was rejected at parse
  by real GitHub. Because a tolerated failure cannot be expressed for a
  reusable-workflow-call job, `continue` is refused with a clear message; `abort`
  (the default) is the only supported value. Tolerate a failure inside the
  reusable workflow itself so the callback still concludes successfully. A
  manifest that does not set `on_failure: continue` emits byte-identical output.

### Documentation

- **docs:** The hotfix guide's "Prod is a valid target" bullet said the job
  behind the environment gate was still the placeholder and that approval does
  not run the configured deploy workflow - stale since the hotfix deploy lanes
  began invoking the configured callback (#696). It now says approval runs that
  workflow with the contract `environment`, `sha`, and `dry_run` inputs, each
  passed only when the callee declares it, and that the target environment's
  protection rules apply through the `environment:` key the callback declares
  on its own job (the generated caller is a `uses:` job and cannot carry one).
  The CLI reference's `hotfix` entry carried the same stale placeholder claim;
  it now describes the deploy and rollback jobs invoking the configured
  workflow, the rollback keyed on the environment's pre-hotfix SHA.

- **reference:** The CLI reference's `verify` entry now lists `--cli-install` and
  the reconcile-check and reconcile-companion workflows, and its `manage-release`
  entry now lists `--config` and `--manifest-key`. Three documented surfaces had
  drifted from the CLI: `verify --cli-install` (shipped with the binary-mode
  drift-check threading) never reached the flag table, so a hand-run
  `cascade verify` in a `binary` repository that followed the doc reported every
  Setup CLI step as spurious drift; verify's covered-file enumeration predates
  the reconcile companions, which `generate.Plan` emits and `verify` therefore
  checks; and `manage-release --component`, which the table documents, errors
  without `--config` ("--config is required with --component to resolve the
  component tag grammar"), a flag the table never listed. Maintainer-only flags
  (`--own-repo`, `--tag-only`) stay undocumented by design.

- **reference:** The generated-workflows reference no longer describes the
  orchestrate push trigger as reading `config.trunk_branch` with a default of
  `main`. The field carries no default and is required, so the page now matches
  the manifest reference and what `lint` enforces: a manifest that omits
  `trunk_branch` fails rather than falling back to `main`.

### Maintenance

- **ci:** main was not gofmt-clean: `gofmt -l .` flagged 22 files under the
  go.mod-pinned toolchain, and no CI job could catch it, because
  golangci-lint's default linter set does not include gofmt. A contributor
  whose editor formats on save produced diffs mixed with unrelated
  reformatting. The 22 files are now formatted (whitespace-only, plus two doc
  comments reworded: they spelled an empty-string YAML literal as `''`, and
  gofmt's doc-comment printer unconditionally converts a doubled apostrophe
  into a typographic quote, which would have misquoted the expressions those
  comments document), and the Lint job in validate.yaml and pr.yaml now fails
  when `gofmt -l .` lists anything, so the tree stays formatted.

## [0.16.4] - 2026-07-17

### Fixed

- **generate:** A callback declaring `retries` is now judged on its ladder's
  effective result, so a deploy that fails and is then rescued by a retry no
  longer fails the run or gets denied in recorded state. A GitHub Actions job
  result is immutable: once the base job ended in `failure`, `needs.<job>.result`
  reported `failure` for the rest of the run even after a retry shim redeployed
  the environment successfully. The finalize failure gate, the manifest update,
  the run summary, and the native Deployment status all read that frozen result,
  so a successful retry still went red, and the manifest recorded the
  environment's sha and version while refusing to record the deploy that had in
  fact happened. Those four now ask whether any attempt in the base-plus-retry
  ladder succeeded. A manifest that does not use `retries` emits byte-identical
  output.

- **release:** The stale-draft reaper now sees every release instead of only the
  30 most recent. The release list is paginated by the GitHub API, and the
  listing read a single response without requesting a page size or following the
  `Link` header, so on a repository with more than 30 releases the reaper never
  saw the superseded RC drafts it exists to delete. It was a no-op in exactly the
  case that needs it, and because draft cleanup is best-effort the accumulation
  was silent. The listing now requests 100 per page and follows `rel="next"` to
  the end, with a page bound so a malformed link chain cannot spin, and any
  failure mid-walk is reported instead of returning a truncated list. Draft
  resolution by tag or SHA, which stopped at the first 100 releases, uses the
  same paginated listing. A next-page link is followed only when its scheme and
  host both match the configured API endpoint, since every request carries a
  bearer token.

- **fleet:** The `fleet-e2e` and `suite-bootstrap-pin` version fallbacks that
  resolve a tag by commit SHA now pass `--paginate`. The tags endpoint serves 30
  per page, so the lookup scanned only the newest 30 of the repository's tags and
  resolved an empty version once the repository grew past 30 tags.

- **config:** `trunk_branch` is now enforced as required, matching the manifest
  schema, which has always listed it as required. Omitting it passed `lint` with
  no diagnostics and then generated an orchestrate workflow whose push trigger
  read `branches: []`, an allow-list matching no branch. The workflow was
  accepted by GitHub and reported green while never firing on a trunk push, so a
  pipeline could be adopted, committed, and appear healthy without ever running.
  Manifests that omit it now fail `lint` and `generate-workflow` with a message
  naming the field. No manifest that works today is affected: every manifest that
  sets `trunk_branch` generates byte-identical output, and one that omits it
  could not run at all. There is no default: inferring `main` for a repository
  whose trunk is named otherwise would rebuild the same dead workflow silently.

- **config:** `publish.workflow` and `external[].deploys` are now enforced as
  required, matching the schema. Both were accepted when absent and both then
  vanished from generated output, so a manifest could declare a publish callback
  that never published, or an external repository that coordinated nothing.

- **generate:** Generation of the orchestrate workflow now fails rather than
  emitting an empty trigger filter. A filter that is present but empty matches
  nothing and silently disables the trigger it guards, and GitHub accepts the
  workflow and reports it green forever. The check covers every `branches`,
  `paths`, and `tags` filter (and their `-ignore` forms) in the emitted
  workflow, in both YAML list styles, so an emission site that forgets a length
  guard fails the build instead of shipping a workflow that never runs.

### Documentation

- **docs:** Every manifest example across the documentation now sets
  `trunk_branch`, and the reference table no longer lists it as both required and
  defaulted. Copying a documented example produced a pipeline that never ran. The
  documentation examples are now validated against the published schema by the
  same test that has always guarded the README examples.

- **manifest, callbacks:** `run_policy`, `on_failure`, and `retries` are now
  documented as applying to trunk runs only. The promote generator never emitted
  any of the three, so a promotion ran each deploy once regardless of what the
  manifest declared. A promote-side retry needs a per-environment design, because
  a promote deploy declaring `inputs` compiles to a matrix job whose single
  aggregate result would make a retry redeploy every environment including the
  ones that already succeeded ([#626](https://github.com/stablekernel/cascade/issues/626)).

## [0.16.3] - 2026-07-17

### Added

- **test:** A durable emitted-field guard: a reflection walk over the
  manifest schema forces every string-carrying field to be classified as
  either emitted (with its validated shape, exercised by an adversarial
  hostile-value battery plus a generate-and-reparse round trip) or explicitly
  not emitted with the reason. A new manifest field fails CI until it is
  classified, so an unvalidated splice can no longer ship unnoticed. A new
  e2e scenario (68-emitted-value-shapes) exercises apostrophe workflow names,
  cron and dispatch types, a custom git identity with GPG signing, and a
  `$`-carrying environment_url end to end.

### Fixed

- **generate:** A manifest-level `concurrency.group` is now namespaced per
  workflow instead of being emitted bare onto every cascade workflow. A GitHub
  concurrency group is matched repository-wide rather than per workflow, and a
  group shared by two workflows keeps only the latest queued run and cancels the
  rest, even when `cancel_in_progress` is `false`. Setting one group therefore
  put orchestrate, promote, rollback, release, and external-update on a single
  lane, where a queued promote and a queued release silently cancelled one
  another. Each workflow now composes that group with its own namespace
  (`<group>-orchestrate`, `<group>-promote`, and so on), so the configured
  expression still applies but no two workflows share a key. The external-update
  key keeps its per-component `deploy_name` axis, which an override previously
  discarded, collapsing every upstream component onto one lane. A manifest that
  does not set `concurrency.group` generates byte-identical output

- **generate:** The workflows that mutate durable state (promote, rollback,
  release, and external-update) now always emit `cancel-in-progress: false`,
  matching hotfix. These workflows push environment state, tags, GitHub
  Releases, or a downstream manifest, and cancelling one mid-write leaves that
  state half-applied, so `cancel_in_progress: true` is no longer honored on
  them. It continues to apply to orchestrate, where it still defaults to `true`

- **config:** `concurrency.cancel_in_progress` now distinguishes an omitted
  value from an explicit `false`. Because the field was a plain boolean, a
  manifest that set only `concurrency.group` was indistinguishable from one
  asking for `cancel_in_progress: false`, which silently flipped orchestrate's
  documented default of `true` and made every queued push wait behind the run
  ahead of it. An omitted value now leaves each workflow on its own default. The
  manifest surface is unchanged: the field is still an optional boolean, and a
  value stated explicitly is still read exactly as written, then applied subject
  to the per-workflow pinning above

- **setup-cli:** A transient GitHub API error during CLI install is now
  retried instead of failing the job immediately. GitHub occasionally answers a
  release download with a spurious error for a release that exists and
  downloads fine moments later, and the install gave up after a single attempt,
  so a momentary blip failed the whole workflow. Each download is now attempted
  up to three times with exponential backoff. The budget stays small on
  purpose: a release that is genuinely missing, such as a deleted tag or a
  typo'd version, still fails within seconds rather than hanging, so a pin to a
  tag that no longer exists remains as easy to spot as before. The signature
  bundle fetch is retried on the same budget, so a blip there no longer
  downgrades a signed release to checksum-only verification

- **hotfix:** A hotfix scoped to a component now plans and elevates along that
  component's own environment ladder and computes its version candidate under
  that component's own tag grammar. A component may narrow `environments` to a
  subset of the repo-global ladder, and its generated hotfix workflow is emitted
  from that resolved ladder, offering only the component's own environments as a
  target. The runtime read the repo-global ladder instead, so it expanded the
  elevation chain across global-only environments the component does not have
  and holds no state for: the chain the generated workflow runs died on a
  missing state SHA for an environment that component never deploys to, and the
  component's hotfix lane could not complete. The same read also judged
  target-environment eligibility and first-environment position against the
  wrong ladder, accepting a target the component's own workflow never offers.
  Separately, `hotfix plan` computed its version candidate under the
  repo-global grammar while the finalize that follows it used the component's,
  so for the hyphenated tag prefixes the components guide documents the plan
  could not parse the component's own recorded version at all. A component the
  configuration does not declare is refused rather than silently planned
  against the repo-global ladder, matching what finalize already did.

- **release:** Release notes that exceed GitHub's 125,000-character limit are
  now truncated instead of failing the release. GitHub rejects an oversized
  release body outright rather than shortening it, so creating the release
  failed and the run stopped before recording state. The limit is reachable
  whenever the changelog spans a repository's whole history, which is the case
  for a first release in a repository that already has history, and after a
  state reset. Notes that do not fit are now cut on a whole-entry boundary, so
  no retained entry is severed mid-sentence, and the release carries a marker
  naming the truncation alongside a link to the changes it omits: a comparison
  against the previous tag where one is known, and the tag's commit history
  where it is not. Notes within the limit are published unchanged

- **orchestrate:** A component-scoped orchestration now plans against the
  component's fully resolved config instead of the root config. The generator
  emits a component's orchestrate workflow from the resolved config, so its jobs
  are named and gated on that component's own build and deploy names, while the
  runtime enumerated the root config and emitted its `run_build_*` /
  `run_deploy_*` outputs under root names. Every gate read an absent output and
  evaluated false, so each build and deploy skipped deterministically while the
  orchestration still recorded state and reported success. Under the documented
  multi-component manifest, where no top-level `builds:` or `deploys:` are
  declared at all, this meant no component ever built or deployed anything. The
  component's effective environment ladder now also decides the no-environment
  state key, and its extra paths, strict tag grammar, and changelog refs are
  resolved once at construction rather than re-derived per concern

- **rollback:** Drive a component-scoped rollback from the component's resolved
  configuration. The runtime narrowed only the environment ladder onto the root
  config, so a component overriding `deploys` had its rollback planned against
  the repo-global deploy set: finalize gated the state write on root deploy
  names the component's workflow never runs, and `--deployable` accepted a root
  deployable while rejecting the component's own. The resolved component config
  is now swapped in whole, so every value the generator emitted the component's
  rollback workflow from is the value the runtime plans and gates against

- **rollback:** Refuse an environment-scoped rollback of a hotfix-diverged
  environment. The rollback overwrote the divergence record (`ref: env/<env>`,
  `base_sha`, `patches`) that authorizes the rejoin teardown, so the hotfix's
  integration branch, tags, and release objects leaked forever and the stale
  patches misled the re-promotion containment gate. Rollback now fails fast at
  preflight and directs the operator to rejoin the environment first; a
  rollback-diverged environment can still be rolled back again, and stale
  patches never survive onto a rolled-back version

- **promote:** The promote runtime (preflight, promotion, and finalize) now
  operates on a component's fully resolved config instead of copying only its
  `environments` subset from the root config. Previously a component that
  overrode `deploys:` had its generated deploy jobs gated on deploy names the
  runtime never emitted, so every deploy skipped deterministically while the
  promotion still recorded success; the downgrade gate failed open on
  prefix-tagged component versions (the root grammar cannot parse them); a
  component `prerelease_token` was never stripped at publish; and a
  component-scoped finalize looked up root deploy names in the
  `DEPLOY_RESULT_*` variables the workflow sets from the component's own
  deploys, advancing environment state with no deploy gate at all. As a
  fail-safe, the generated finalize step now forwards preflight's planned
  deploy set (`DEPLOYS_TO_RUN`) and `promote finalize` refuses the state write
  when planned deploys all report skipped or unreported, so a promotion whose
  deploys silently did not run can never record success

- **version:** `next-version --component` now derives its commit scope through
  the same helper as `orchestrate`, so the preview includes the component's
  `extra_paths`/`shared_paths`. Previously a commit touching only a declared
  shared path was invisible to the preview, which reported a lower version
  than the pipeline actually mints. Component tag-lookup failures now surface
  as errors instead of silently previewing from an empty tag namespace

- **config:** Bump `DefaultCLIVersion` to v0.16.2 and remove the test that
  required the const to equal the repository's latest stable tag. The tag is
  cut before the commit that bumps the const can land, so the guard failed on
  main, on every PR, and inside the release's own test job, blocking the very
  release that would have satisfied it. The shape guard (stable `vX.Y.Z` only)
  and the docs-examples sync check remain

- **config:** Shape-validate every manifest value that is spliced into
  emitted GitHub Actions contexts, closing the class of one-off holes found
  field by field in earlier audits. New checks at `cascade lint` and
  generation time: schedule cron expressions (five-field GHA grammar),
  `extra_triggers` repository_dispatch and workflow_run event types,
  tag_grammar prefixes may not begin with a hyphen (top-level AND
  per-component; a leading hyphen reached `git tag -l` argv and failed every
  tag lookup with exit 129), `git.user_name`/`user_email` (double-quoted
  shell splice), `gpg_key_id`/`gpg_key_secret` (GitHub secret-name grammar),
  `environment_url` (http(s), no quotes or whitespace), `notify.*`,
  `trunk_branch` and `external[].ref` (git-ref charset), `manifest_file` and
  `manifest_key`, token expressions, `concurrency.group`, callback workflow
  references (`changelog`, `publish`, `release_build`, external deploys and
  `on_update`), per-callback `secrets:` map names, operator input keys and
  values, `artifact_upload` globs and download names, trigger globs and
  `shared_paths`/`extra_paths`, `cli_version`, `release_build.tag` output
  names, and multiline dispatch-input defaults (previously folded silently or
  broke the document). Shared shape helpers live in
  `internal/config/validate_shapes.go`.

- **config:** Validate every component's resolved configuration with the same
  rules as the top level. Previously a per-component override (a build name,
  an environment, a notify block) bypassed validation entirely and reached
  the generator unchecked; inherited values are still reported once.

- **generate:** Escape emitted free-form scalars instead of splicing them
  raw: `workflow_run` workflow names and paths-filter globs go through YAML
  single-quote escaping (an apostrophe in a workflow display name previously
  emitted an unparseable document), operator input values in orchestrate
  `with:` blocks are single-quoted (a colon or JSON snippet previously
  restructured the mapping), and `environment_url` is emitted in shell single
  quotes so a `$` in a URL query string is no longer silently expanded to an
  empty string on every deploy.

- **git:** Pass `--` before the tag pattern in prefix-scoped `git tag -l`
  lookups as defense in depth beneath the new prefix validation.

- **hotfix:** Report the patch bump (`v1.3.0` -> `v1.3.1`) as the plan's version
  candidate when the target environment holds a published base version, matching
  what finalize actually allocates. Previously `hotfix plan` echoed the current
  published version back in its `Version:` line and in the
  `hotfix_version_candidate` JSON and GHA outputs, because the hotfix segment was
  silently dropped when rendered without a pre-release

## [0.16.2] - 2026-07-17

### Fixed

- **generate:** Treat a release artifact that omits `required:` as required,
  matching the documented default. Previously the unset value silently made
  the artifact optional, so a release with a missing asset warned and
  published instead of failing. Release-artifact names and paths are now also
  validated against the character set the emitted upload shell can carry
  safely, since the path is spliced unquoted so its glob can expand

- **generate:** Route the promote matrix input JSON (`DEFAULT_INPUTS` /
  `ENV_INPUTS`) through the Build Deploy Matrices step `env:` map instead of
  embedding it in a shell single-quote literal, and emit dispatch-input
  defaults as properly escaped YAML single-quoted scalars. An apostrophe in an
  ordinary input value (for example `message: "it's live"`) previously
  generated a promote script that failed shell parsing on every promotion, and
  a crafted value could have executed in the promote job; an apostrophe in a
  `dispatch_inputs` default produced an invalid workflow document

- **promote:** Record only the publishing component's own release marker
  (`version`, `sha`, `released_on`) under `latest_release.components.<name>`.
  Previously a component publish wrote the entire shared release record under
  its own leaf, nesting a stale snapshot of every component's markers there,
  and a component promotion save could synthesize a phantom marker for a
  component that had never released

- **config:** Validate matrix dimension keys and axes at validation time: each
  `matrix.dimensions` key must be a valid GitHub Actions matrix identifier
  (start with a letter or underscore; letters, digits, hyphens, and
  underscores only) and each axis must list at least one value, instead of an
  invalid key or empty axis passing validation and failing at the first
  workflow run; the manifest JSON Schema enforces the same constraints

- **config:** Validate `run_policy`, `on_failure`, and `retries` on the
  `validate` block the same way as builds and deploys: `run_policy` and
  `on_failure` must be one of their documented values and `retries` must stay
  between 0 and 3, instead of out-of-range settings being silently accepted

- **config:** Bump the default `cli_version` pin for generated workflows to
  v0.16.1, and guard the default against lagging the latest stable release

- **hotfix:** Converge the missing tag and release when the hotfix finalize
  job reruns after a partial failure, instead of skipping release creation

- **promote:** Carry recorded component state (previous ring, sibling
  deploys, ref, base SHA, patches, divergence) through component finalize
  instead of overwriting it, and defer rejoin cleanup until the state write
  is durable, so a component promotion cannot drop a sibling component's
  recorded state

- **orchestrate:** Overlay recorded component state into the working state
  map so the base-SHA ladder and finalize read each component's recorded
  rungs instead of rebuilding them from empty for component manifests

- **orchestrate:** Anchor a component-scoped run's changelog base on the
  component's own dimension: the release marker recorded under
  `latest_release.components.<name>`, the component's `environments` override
  when it narrows the shared ladder, and the component's own release tags.
  Previously only the top-level `latest_release` was read, which is always
  empty for component-scoped manifests, so after a component's first publish
  its release notes spanned the repository's full history

- **config:** Reject build, deploy, and environment names whose emitted
  output keys collide because they differ only by hyphen versus underscore,
  at validation time instead of at first workflow run

- **simulate:** Apply the deploy-result gate to the simulated rollback
  preview so it matches the eligibility rules a real rollback enforces

## [0.16.1] - 2026-07-15

### Security

- **setup-cli:** Verify the release archive checksum and the cosign signature
  on checksums.txt before installing the CLI, failing closed on any mismatch
- **setup-cli:** Resolve version `latest` to stable releases only, excluding
  pre-releases and drafts
- **generate:** Randomize heredoc delimiters in generated output writes and
  bind the PR preview comment body through the step environment

### Fixed

- **statewrite:** Read manifest content and the optimistic-lock sha as one
  snapshot so concurrent finalize writes cannot lose an update, and route the
  rollback finalize through the same optimistic-lock write path instead of its
  own unguarded PUT
- **statewrite:** Fail fast with the real cause when the manifest lookup
  returns 404 (file absent or the token lacks repo access) instead of retrying
  into a misleading empty-manifest error
- **statewrite:** Retry transient state-write API failures (rate limits, 5xx,
  transport errors) and fail fast on permanent authorization and not-found
  errors instead of treating every failure the same way
- **git:** Apply the same split to push: retry transient transport and
  rate-limit failures, fail fast on authorization, not-found, and 4xx RPC
  failures
- **git:** Pin repository discovery to the caller-supplied directory with a
  `GIT_CEILING_DIRECTORIES` boundary, so state commits, tag reads, and the
  promote preflight change-detection diff can never resolve into an enclosing
  repository
- **generate:** Emit a state-write shell that refuses unguarded PUTs, fails
  fast on permanent API errors, and retries rate-limited writes
- **generate:** Rebase an absolute manifest path to repo-relative in all
  emitted output so generated workflows are reproducible across checkouts
- **generate:** Correct emitted output keys, branch-case resolution, manifest
  routing, and unresolved state-ref handling
- **generate:** Emit `always()` alone when a forced job has no other conditions
- **generate:** Emit a least-privilege `permissions` block on the
  single-environment release workflow: read-only at the top level with
  `contents: write` scoped to the release and finalize jobs, instead of
  inheriting the repository default
- **triggers:** Evaluate `!` exclusion patterns through one canonical matcher
  in orchestrate change detection and promote preflight; exclusions were
  previously matched as inclusions
- **triggers:** Match the order-dependent semantics of the emitted GitHub
  Actions `paths` filter in CLI change detection, where the last matching
  pattern wins and a later pattern can re-include an excluded path; matching
  was previously order-independent and could mispredict which files trigger a
  build or deploy
- **promote:** Resolve build-linked deploys through their build's triggers in
  promotion change detection instead of reading the deploy's own empty trigger
  list
- **promote:** Gate a deploy with multiple `depends_on` builds on the union of
  all its dependencies' triggers instead of only the first, so a change to any
  linked build promotes the deploy
- **config:** Reject build dependencies on deploy jobs in both resolution legs
- **github:** Paginate workflow-job queries and match deploy job names exactly
- **fleetreconcile:** Fail closed when a run-enumeration page slices short at
  the cursor
- **output:** Surface flush close errors and render outputs in sorted order
- **visualize:** Escape graph labels, keep repo slugs injective, and encode
  theme values
- **ci:** Wire the build-cli workflow_call result to a real job output
- **cli:** Honor `--dry-run`, `--json`, and `--trace` on the orchestrate,
  external, promote, simulate, and reset command trees; the flags were parsed
  but silently ignored, so commands such as `orchestrate finalize --dry-run`
  and `external update --dry-run` could write real state
- **cli:** Honor `--dry-run` on `manage-release` delete and publish,
  `branch-protection --apply`, and `promote finalize`, which previously
  performed real deletions, publishes, protection PUTs, and state writes under
  dry-run; a fail-loud guard at the mutation layer now refuses every external
  mutation under `--dry-run`, so no command can mutate silently
- **cli:** Align the root help text with the compiler positioning
- Surface git and API errors on state and version paths instead of swallowing
  them

### Maintenance

- **ci:** Lint workflows with actionlint and shellcheck, and cover the
  setup-cli install script with hermetic fixture tests
- **ci:** Run the e2e harness tests under the race detector
- **e2e:** Repin act runner image to current upstream digest (#572)
- **docs:** Publish release verification on the security page, add the code of
  conduct, refresh stale install and pin examples, add package documentation,
  and correct the attestation verification flags and manifest anchor links
- **test:** Cover reset deletion, change detection, git write paths, simulate
  what-ifs, and visualize theming

## [0.16.0] - 2026-07-13

### Added

- **simulate:** Preview the multi-env hotfix cherry-pick chain (#571)
- **simulate:** Reformat the human-readable what-if output (#570)

## [0.15.0] - 2026-07-12

### Added

- **config:** Fold environment config into the environments list with explicit roles (#568)
- **config:** Uniform deep-merge for component inheritance (#565)
- **config:** Lint errors on reserved-schema usage (#564)
- **simulate:** Support monorepo component-scoped state (#562)
- **docs:** Make dark the only theme and remove the theme switcher (#560)

### Changed

- **config:** Rename the release block to release_build (#569)
- **config:** Canonicalize tag prefix on tag_grammar.prefix (#567)
- **config:** Rename artifact upload field to artifact_upload (#566)
- **config:** Rename parse-config to lint and reject unknown keys (#563)

### Maintenance

- **docs:** Upgrade to Astro 7 and Starlight 0.41 (#559)

## [0.14.2] - 2026-07-11

### Fixed

- **merge-queue:** Pass --environment to the speculative orchestrate setup (#555)

### Maintenance

- **deps:** Bump github/codeql-action to 4.36.3 (#556)
- **deps:** Bump github/codeql-action/upload-sarif (#512)
- **deps:** Bump dorny/paths-filter from 4.0.1 to 4.0.2 (#513)

## [0.14.1] - 2026-07-11

### Fixed

- **schema:** Allow the user-facing reconcile block in the manifest schema (#554)

### Maintenance

- **e2e:** Assert runtime outcomes instead of emitted script text (#552)

## [0.14.0] - 2026-07-11

### Added

- **coverage:** Gate generated workflow kinds on executing coverage (#546)

### Fixed

- **release:** Cut the git tag on update()'s existing-release branch (#551)
- **generate:** Bind state-write CAS token to the rendered base blob (#550)
- **orchestrate:** Re-derive component leaf onto fresh trunk before first state commit (#549)
- **generate:** Scope hotfix finalize trigger to its own component (#548)
- **hotfix:** Match per-component env branches in finalize trigger (#547)

### Maintenance

- **fleet:** Serialize the remainder lane to lower peak hosted-runner demand (#544)

## [0.13.0] - 2026-07-09

### Added

- **config:** Shared-path change semantics via extra_paths and shared_paths (#540)

### Fixed

- **statewrite:** Retry an empty or errored manifest re-fetch instead of parsing it (#542)
- **config:** Reject merge_group on extra_triggers, pointing at merge_queue.enabled (#539)
- **statewrite:** Raise the state-write retry ceiling with jittered backoff and convergence markers (#538)
- **orchestrate:** Re-apply the component state leaf on a rejected finalize push (#537)
- **statewrite:** Classify the branch-ref-CAS 409 as a conflict so concurrent writes retry (#535)

### Maintenance

- **fleet:** Retry transient lane failures and fix the self-repin version SIGPIPE (#543)

## [0.12.0] - 2026-07-08

### Added

- **promote:** Honor a component's environment-ladder subset at runtime (#530)
- **rollback:** Scope the git-history fallback to the component (#529)
- **hotfix,rollback:** Execute the per-component lifecycle in the harness and prove isolation (#528)
- **hotfix:** Thread the component through the hotfix plan and generated apply lane (#527)
- **generate:** Fan out per-component hotfix and rollback workflows (#526)
- **rollback:** Record per-component rollback state and namespace the rollback ref (#525)
- **promote:** Scope hotfix rejoin cleanup to the component (#524)
- **hotfix:** Record per-component finalize state and scope hotfix tags (#523)
- **hotfix:** Namespace env branches per component and scope orphan detection (#522)
- **release:** Reap rc tags per component using the tag grammar (#521)
- **orchestrate:** Record per-component seed state and read it on promote (#520)
- **e2e:** Execute per-component promote workflows and assert component-scoped state (#519)
- **generate:** Fan out per-component promote workflows with isolated concurrency (#518)
- **promote:** Record per-component finalize state via scoped writes (#517)
- **version:** Derive per-component versions from path-scoped commits and strict tag namespaces (#516)
- **generate:** Fan out per-component orchestrate workflows (#514)
- **state:** Scoped state serializer preserving sibling components on concurrent writes (#508)
- **config:** Parse, validate, and resolve the components model under schema_version 1 (#507)

### Maintenance

- **security:** Bump the Go toolchain to 1.26.5 for GO-2026-5856 (#533)
- **fleet:** Add the monorepo example repo to the fleet roster (#532)
- **generate:** Add absolute byte-identical baseline gate for single-component output (#515)

## [0.11.0] - 2026-07-07

### Added

- Add allow_breaking_changes manifest field to disable the breaking-change gate (#502)

### Fixed

- **fleet:** Only fan out the fleet for rc and dryrun tags (#501)

## [0.10.0] - 2026-07-07

### Added

- Configurable tag_grammar manifest block, wiring, and release-path sinks (#500)
- **taggrammar:** Canonical dependency-free tag grammar spec (#498)

### Changed

- **version,git:** Derive the tag grammar from the canonical spec (#499)

### Maintenance

- **e2e:** Repin act runner image to current upstream digest (#480)

## [0.9.3] - 2026-07-07

### Fixed

- **release:** Run own-repo finalize from the source-built cascade binary (#497)
- **release:** One Release run per tag and no orphan draft on rc cut (#496)

## [0.9.2] - 2026-07-06

### Fixed

- **ci:** Make Release single-flight and idempotent to end double-trigger 422s (#491)

### Maintenance

- Block PR merge on a broken docs-site build

## [0.9.1] - 2026-07-06

### Fixed

- **reconcile:** Generate own self-heal companion with a stable-release install (#489)
- **fleet:** Repin example repos to the rc before fan-out (#488)
- **ci:** Pass the action-pins path to the self-heal own-repo reconcile (#486)
- **ci:** Correct the self-heal companion release-asset pattern (#484)
- **ci:** Pass changed files to the self-heal reconcile check and companion (#482)
- **ci:** Harden the release-cut path (bootstrap pin, dry-run sweep, dispatch target) (#479)

### Maintenance

- **generate:** Assert emit-filter and pin shape, not frozen versions (#487)

## [0.9.0] - 2026-07-06

### Added

- **generate:** Emit the opt-in reconcile companion (#478)
- **cli:** Add the reconcile command (#476)
- **release:** Group the changelog by conventional-commit type (#472)
- **ci:** Bump example-suite bootstrap pins on final release (#468)
- **fleet:** Add shared fleet-repin composite action (#467)
- **fleet:** Add optional cascade_version inputs to dispatch-suite action (#466)

### Changed

- **generate:** Promote the shared pin-reconcile core (#474)
- **fleet:** Dispatch suites with rc inputs and drop parent repin and floor gate (#470)
- **git:** Unify state-push rebase-retry into one dir-aware helper (#463)

### Fixed

- **config:** Harden manifest input validation (#475)
- **release:** Span the final-release changelog since the previous stable tag (#471)
- **fleet:** Install the rc from the cascade repo, not the example repo (#469)
- **release:** Dispatch the release workflow for a candidate tag (#465)
- **fleet:** Fan out on a dispatched Release and fail closed on a no-op (#464)

### Maintenance

- Self-heal action-pin drift on cascade's own repo (#477)
- **configuration:** Document cascade's ownership of generated action pins (#473)
- **contributing:** Require fleet suites to move with generator eligibility changes (#462)

## [0.8.0] - 2026-07-05

### Added

- **ci:** Surface failing-job root cause in the PR failure comment
- **release:** Sign release artifacts and add build provenance (#395)

### Fixed

- **release:** Assert required release assets by presence in auto-promote (#460)
- **ci:** Label the failure-report log region as excerpt not tail
- **release:** Migrate cosign signing to the Sigstore bundle format (#459)
- **ci:** Surface action-pins remediation in the PR failure report
- Batch low-risk hardening (rebase abort, nil guards, injectable clock, rc parsing) (#455)
- **config:** Charset-validate dispatch_input names and choice options (#454)
- **orchestrate:** Retry state-write push on a non-fast-forward trunk (#451)
- **config:** Match trigger globs with slash-native path.Match (#450)
- **git:** Surface git log failures instead of swallowing them as empty range (#448)
- **orchestrate:** Correct trigger glob matching for recursive and single-star patterns (#446)
- **security:** Build with go1.26.4 to clear stdlib advisories (#445)
- **git:** Scope GetLatest* tag lookups to the repo dir (#423)
- **version:** Tolerate prerelease dryrun tags in next-env calc (#420)
- **rollback:** Guard the first environment against rollback (#418)

### Maintenance

- **release:** Drop redundant E2E from the orchestrate build path (#461)
- Bump actions/cache to the node24 v6.1.0 release
- **validate:** Pin govulncheck to an immutable commit (#449)
- **validate:** Extend the vulnerability scan to the e2e module (#447)
- **generate:** Make actionlint normalization test hermetic (#444)
- **deps:** Bump actions/setup-go from 6.4.0 to 6.5.0 (#404)
- **deps:** Bump golangci/golangci-lint-action from 8.0.0 to 9.3.0 (#428)
- **deps:** Bump goreleaser/goreleaser-action from 7.2.2 to 7.2.3 (#429)
- **fleet:** Guard example-suite tooling pins against floor drift (#427)
- **e2e:** Add scheduled act runner image repin (#426)
- **e2e:** Reuse config.TrunkConfig in the scenario harness (#422)
- **hotfix:** Document orphan self-heal, correct stale reserved-shape comments, add callbacks matrix row (#425)
- **configuration:** Add rows for action_pins, pin_mode, release_trigger, validate_check, merge_queue (#424)
- **cli-reference:** Document status, rollback, and graph command families (#421)
- **release:** Sweep accumulated dry-run prerelease tags (#419)

## [0.7.0] - 2026-06-30

### Added

- **branch-protection:** Add --apply flag for direct branch-protection PUT (#416)

### Maintenance

- **branch-protection:** Document --apply mode and admin-token caveat (#417)
- **release:** Cover the auto-promote resolve decision logic (#415)
- **e2e:** Add scenarios 42-44 covering consistency-fix, rollout strategy, and components reserve (#414)

## [0.6.0] - 2026-06-28

### Added

- **status:** Add consistency --fix to delete orphan env branches (#409)
- **release:** Nightly-gated rc-cutting and promotion with a dispatch test vector (#380)
- **fleet:** Add cascade-example-rollback-dispatch to the staged remainder (#379)

### Changed

- Converge artifact action versions and add pin consistency lint (#401)
- **generate:** Source action pins from an embedded manifest (#398)

### Fixed

- **hotfix:** Self-heal orphan env branches during plan (#408)
- **e2e:** Pin act runner image to a Node 24 digest (#399)
- **fleet:** Raise dispatch-suite watch cap 75->180 min (#394)
- **fleet:** Preserve cli_version_sha across state writes and restore the sha-pin repin (#393)
- **fleet:** Repin rewrites stale dryrun refs, not just rc refs (#392)
- **statewrite:** Route orchestrate and external state writes through WriteManifestState (#389)
- **fleet:** Tag-pin the example repos in the repin instead of SHA-pinning (#391)
- **security:** SHA-pin the setup-cli action in generated workflows (#384)
- **version:** Ignore non-version tags in latest-tag discovery (#382)
- **fleet:** Stage the fan-out and add a selective repos input (#378)

### Maintenance

- **fleet:** Retry heavy lane on suite failure (#407)
- **e2e:** Shard scenarios across a retrying matrix (#405)
- **deps:** Scope dependabot to action-pins manifest (#403)
- **deps:** Bump actions/checkout to v7.0.0 and github-script to v9.0.0 (#402)
- **deps:** Bump github.com/moby/moby/api from 1.54.2 to 1.55.0 in /e2e (#271)
- **deps:** Bump github.com/testcontainers/testcontainers-go in /e2e (#269)
- **deps:** Bump actions/download-artifact from 4.3.0 to 8.0.1 (#270)
- **deps:** Bump dorny/paths-filter from 3.0.2 to 4.0.1 (#273)

## [0.5.1] - 2026-06-26

### Fixed

- **statewrite:** Preserve unmodeled manifest config across state writes (#371)
- **fleet:** Raise per-repo suite watch cap to clear the longer 4env run (#368)

## [0.5.0] - 2026-06-26

### Added

- **visualize:** Render the cross-repo flow as per-repo lanes (#362)
- **simulate:** Record build and deploy callbacks as stubbed effects with gating (#360)
- **visualize:** Add theme layer with cascade and bland built-in themes (#359)
- **simulate:** Add rollback, release, and hotfix what-if actions (#355)
- **graph:** Add env and stages render granularities (#356)
- **graph:** Add cascade graph command rendering the pipeline as mermaid (#354)
- **simulate:** Add what-if engine for state diff and effect sequence (#353)
- **visualize:** Pipeline view model, pluggable emitter, and Mermaid emitter (#352)
- **fleet:** Fan out to cascade-example-no-env and cascade-example-callbacks (#345)

### Fixed

- **hotfix:** Fail loudly when a remote env tip diverges from recorded state (#367)
- **statewrite:** Stamp the bot on orchestrate, release, and rollback state writes (#366)
- **statewrite:** Attribute state commits to the bot, not the token owner (#364)
- **reset:** Retry reset push on non-fast-forward, re-applying the baseline (#361)
- **fleet:** Retry repin verify read-back to absorb contents-API lag (#358)
- **orchestrate:** Skip unchanged builds via build-state base ladder (#351)
- **release:** Require --sha only for tag-creating manage-release actions (#346)
- **e2e:** Make act container start and CLI tar-copy deterministic (#342)
- **e2e:** Make hotfix-conflict scenario anchor deterministic (#309)

### Maintenance

- **e2e:** Add emission coverage for triggers, action-pins, breaking-gate (#344)
- **rollback:** Isolate resolution source in e2e + surface it in the rollback workflow (#347)
- **cli:** Cover init, status, and generate-flag CLI gaps (#343)

## [0.4.1] - 2026-06-24

### Fixed

- **generate:** Disable pyflakes in actionlint test for hermeticity (#341)
- **fleet:** Tolerate transient watch API errors with a bounded retry (#340)

## [0.4.0] - 2026-06-24

### Added

- Add notify deploy_name and environment overrides (#267)
- Add fleet run-ledger reconcile gate (#266)

### Fixed

- **generate:** Pass github.token to setup-cli so cold-cache CLI download authenticates (#277)
- **fleet:** Download ledger artifacts per-subdir so multi-job ledgers do not clobber (#276)
- **fleet:** Correct the register-run upload-artifact pin to the real v4.6.2 sha (#275)

## [0.3.0] - 2026-06-24

### Added

- Default release_token to state_token to arm the rc-to-release chain (#258)
- Emit least-privilege top-level workflow permissions (#251)
- Elevate a hotfix commit set across the env chain in the generated workflow (#248)
- Plan multi-commit hotfix elevation across the env chain (#246)
- Add cascade plan command to preview workflow diffs (#243)
- Add repository_dispatch trigger to the rollback workflow (#242)
- Emit native GitHub Deployment objects for promotions (#241)
- Support GitHub App token sources for state and release tokens (#240)
- Emit environments.json from the manifest (#239)
- Emit branch-protection.json from the manifest (#238)
- Complete cascade init starter scaffold (#237)
- Generate an opt-in PR drift-check workflow (#236)
- Detect orphaned generated workflows in cascade verify (#235)
- Reserve release version-override location pointer (#234)
- Reserve telemetry webhook and job-summary fields (#233)
- Reserve gitops deploy target branch and sha-tracking fields (#232)
- Reserve canary and blue-green deploy fields on rollout (#231)
- Add cascade verify command to detect workflow drift (#225)
- Reserve components schema shape for per-component versioning (#222)

### Fixed

- Reap superseded rc tags at publish time (#265)
- Complete hotfix-rejoin cleanup for published releases (#264)
- Retry manifest state writes on contents API 409 conflicts (#261)
- Record every commit of a multi-commit hotfix set per environment (#260)
- Eliminate eventual-consistency race in multi-env hotfix finalize (#259)
- Wire release_token to the trigger-capable state token (#254)

### Maintenance

- **e2e:** Raise TestActRunner_Start deadline to 5m for cold image pulls (#262)
- **docs:** Patch astro, dompurify, and esbuild advisories (#253)
- **deps:** Bump github/codeql-action from 3.36.2 to 4.36.2
- **deps:** Bump github.com/moby/moby/api from 1.54.1 to 1.54.2 in /e2e
- Comment on PR workflow drift via fork-safe workflow_run (#228)
- Use cascade verify for the dogfood workflow drift check (#227)

## [0.2.1] - 2026-06-18

### Fixed

- Hand resolved version-under-test to auto-promote via artifact (#221)
- Repin fleet with normal push and propagate failures (#220)

### Maintenance

- Promote final release when the rc fleet gate is green (#219)
- Repin example fleet to the rc under test before fan-out (#217)
- Gate merges on Integration e2e via always-run gate (#216)

## [0.2.0] - 2026-06-18

This release restructures the orchestrate gate chain so build, deploy, and
promote callbacks run in a deterministic dependency order, adds deploy-on-update
so external-update events can drive a deploy directly, and hardens workflow
generation (deterministic output, cross-repo reusable-workflow resolution, and
stricter callback validation).

### Added

- `cascade rollback` command: re-promotes a prior recorded version for a given
  deployable, reading version history from the manifest state store. (#69)
- GHA artifact passing between build jobs in a single orchestrate run: build and
  deploy callbacks may declare an `artifact:` block with `upload` and `downloads`
  sub-keys; the generator emits `actions/upload-artifact` and
  `actions/download-artifact` steps automatically. (#68)
- Per-deployable version recorded on promote finalize: the manifest state now
  tracks which version of each deployable is live per environment, making
  `cascade status` and rollback reliable. (#67)
- Per-callback `runs_on`, `permissions` (including OIDC `id-token`), and
  `concurrency` on inline-run jobs. (#66)
- `cascade status` subcommands for read-only state inspection: per-environment
  summary, per-deployable detail, and raw JSON output. (#61)
- `strategy.matrix` on build jobs in the orchestrate workflow: build callbacks
  that declare `matrix:` get a GHA `strategy:` block; `max-parallel` and
  `fail-fast` are emitted when non-zero/non-default. (#60)
- `extra_triggers` on the orchestrate workflow: `schedule`, `repository_dispatch`,
  `workflow_run`, and `merge_group` triggers are wired from the manifest. (#57)
- `concurrency` blocks on promote, release, and external-update workflows. (#55)
- `schema_version` field on the manifest (`ci.config.schema_version`). The CLI
  reads it on load and enforces a compatibility contract: a manifest written for
  a newer schema than the CLI understands is rejected (upgrade the CLI), a
  manifest below the supported minimum is rejected (migrate), and a manifest
  that omits the field is accepted with a warning. `parse-config` surfaces
  non-fatal advisories in a new `warnings` field on its JSON output. (#43, #63)
- Versioning documentation describing the schema-version compatibility policy,
  the schema-version to CLI-version matrix, and the deprecation window (now
  published as
  [versioning and schema compatibility](https://stablekernel.github.io/cascade/reference/versioning/)).
- Inline run callbacks: cascade-owned callback jobs may use `run:` / `shell:`
  in place of `uses:` (reusable workflow). The `workflow` XOR `run` constraint
  is enforced at parse time. (#62)
- Frozen v1 manifest schema field shapes: all field names, types, and `omitempty`
  behaviour are frozen for the v1 schema generation. (#45)

### Fixed

- Self-host CI trunk branch corrected from `master` to `main`; orchestrate
  workflow now triggers on `main` pushes. (#58)
- `e2e`: parallel runs no longer silently skip when `orchestrate.yaml` is absent;
  the suite now fails fast with a clear error. (#47)

### Maintenance

- OpenSSF Scorecard hardening: all generated and self-hosting workflows pin
  third-party action refs by SHA and declare least-privilege `permissions`. (#46)
- Merge-queue (`merge_group`) and nightly schedule triggers added to the e2e
  workflow. (#59)
- Dependency bumps: `actions/checkout` v6, `actions/setup-go` v6,
  `actions/upload-artifact` v7, `goreleaser/goreleaser-action` v7,
  `github.com/spf13/cobra` v1.10.2. (#48, #49, #52, #53, #54)

## [0.1.0] - 2026-06-10

Initial release of cascade: a trunk-based CI/CD orchestrator for GitHub Actions.

### Added

- `cascade generate` / `cascade parse-config` CLI: reads a YAML manifest and
  emits a complete set of GitHub Actions workflow files (orchestrate, promote,
  release, hotfix, external-update).
- Manifest-driven configuration: trunk branch, environments, deployables,
  build/deploy/promote/release/rollout/rollback callback wiring, change-detection
  paths, and trigger rules all declared in a single `manifest.yaml`.
- `cascade promote`, `cascade release`, and `cascade finalize` state-machine
  commands for managing the deployment lifecycle.
- `docs/` suite: architecture overview, callback contract, CLI reference,
  configuration reference, and getting-started guide.
- Self-hosted CI: cascade manages its own build, release, e2e, and promote
  workflows using the same manifest.

[Unreleased]: https://github.com/stablekernel/cascade/compare/v0.16.4...HEAD
[0.16.4]: https://github.com/stablekernel/cascade/compare/v0.16.3...v0.16.4
[0.16.3]: https://github.com/stablekernel/cascade/compare/v0.16.2...v0.16.3
[0.16.2]: https://github.com/stablekernel/cascade/compare/v0.16.1...v0.16.2
[0.16.1]: https://github.com/stablekernel/cascade/compare/v0.16.0...v0.16.1
[0.16.0]: https://github.com/stablekernel/cascade/compare/v0.15.0...v0.16.0
[0.15.0]: https://github.com/stablekernel/cascade/compare/v0.14.2...v0.15.0
[0.14.2]: https://github.com/stablekernel/cascade/compare/v0.14.1...v0.14.2
[0.14.1]: https://github.com/stablekernel/cascade/compare/v0.14.0...v0.14.1
[0.14.0]: https://github.com/stablekernel/cascade/compare/v0.13.0...v0.14.0
[0.13.0]: https://github.com/stablekernel/cascade/compare/v0.12.0...v0.13.0
[0.12.0]: https://github.com/stablekernel/cascade/compare/v0.11.0...v0.12.0
[0.11.0]: https://github.com/stablekernel/cascade/compare/v0.10.0...v0.11.0
[0.10.0]: https://github.com/stablekernel/cascade/compare/v0.9.3...v0.10.0
[0.9.3]: https://github.com/stablekernel/cascade/compare/v0.9.2...v0.9.3
[0.9.2]: https://github.com/stablekernel/cascade/compare/v0.9.1...v0.9.2
[0.9.1]: https://github.com/stablekernel/cascade/compare/v0.9.0...v0.9.1
[0.9.0]: https://github.com/stablekernel/cascade/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/stablekernel/cascade/compare/v0.7.0...v0.8.0
[0.7.0]: https://github.com/stablekernel/cascade/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/stablekernel/cascade/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/stablekernel/cascade/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/stablekernel/cascade/compare/v0.4.1...v0.5.0
[0.4.1]: https://github.com/stablekernel/cascade/compare/v0.4.0...v0.4.1
[0.4.0]: https://github.com/stablekernel/cascade/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/stablekernel/cascade/compare/v0.2.1...v0.3.0
[0.2.1]: https://github.com/stablekernel/cascade/compare/v0.2.0...v0.2.1
[0.2.0]: https://github.com/stablekernel/cascade/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/stablekernel/cascade/releases/tag/v0.1.0
