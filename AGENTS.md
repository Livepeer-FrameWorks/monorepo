# FrameWorks Agent Configuration

> Multi-tenant live streaming SaaS. Go microservices + SvelteKit + PostgreSQL/ClickHouse/Kafka.

## Demo Mode vs Seed Data

**These are completely separate systems. Identify which is relevant before acting.**

| Situation                        | System    | Target                                    |
| -------------------------------- | --------- | ----------------------------------------- |
| DB empty, missing data in dev    | Seed Data | `pkg/database/sql/seeds/`                 |
| Build failed, API sandbox broken | Demo Mode | `api_gateway/internal/demo/generators.go` |

## Where to Find Context

| Area                             | Location                                                       |
| -------------------------------- | -------------------------------------------------------------- |
| Architecture, services, ports    | `README.md`                                                    |
| Analytics pipeline, event types  | `docs/architecture/analytics-pipeline.md`                      |
| Artifact processing pipeline     | `docs/architecture/processing-pipeline.md`                     |
| Service events backbone          | `docs/architecture/service-events.md`                          |
| Multiregion topology             | `docs/architecture/multiregion.md`                             |
| Viewer routing algorithm         | `docs/architecture/viewer-routing.md`                          |
| TLS and service identity         | `docs/architecture/tls.md`                                     |
| Agent/wallet/x402/MCP            | `docs/architecture/agent-access.md`                            |
| Multistreaming / push targets    | `docs/architecture/multistreaming.md`                          |
| Lookout incidents & alerting     | `docs/architecture/lookout.md`                                 |
| Bosun outbound webhooks          | `docs/architecture/bosun.md`                                   |
| Public events & webhook contract | `website_docs/src/content/docs/builders/{events,webhooks}.mdx` |
| OS tuning & cluster os update    | `docs/architecture/os-tuning.md`                               |
| UI design system                 | `docs/standards/design-system.md`                              |
| Metrics naming/units             | `docs/standards/metrics.md`                                    |
| Code comments policy             | `docs/standards/code-comments.md`                              |
| Schema migrations & baseline     | `docs/standards/schema-migrations.md`                          |
| Release catalog & upgrade gates  | `cli/internal/releases/catalog.yaml`                           |
| Release notes & operator steps   | `docs/standards/release-notes.md`                              |
| Blog posts                       | `docs/standards/blog-posts.md`                                 |
| Deployment & ops                 | `website_docs/src/content/docs/operators/`                     |
| Dev runtime                      | `docker-compose.yml`                                           |
| Release pipeline                 | `.github/workflows/release.yml`                                |
| Workflows, Svelte 5 patterns     | `CONTRIBUTING.md`                                              |

## Code Style

**Before committing:**

- Go: Run `make lint` to see all violations, `make lint-fix` for auto-fixes
- Frontend: Run `pnpm lint` and `pnpm format`
- Tests: the rules below say which tests a change runs

**Investigate the full failure set before handing off a fix**

- Let independent checks finish after a failure. Collect every failure, blocker, skipped dependent check and final sweep. Investigate while the suite runs. Stop only for safety, an explicit request or a broken prerequisite that prevents useful work.
- Group failures by cause. For each cause, trace the shared code and audit sibling callers, scenarios and lifecycle states, including concurrent runs. Check product behavior, test assumptions and runner health separately. Record the evidence and any unresolved cases.
- Reproduce each confirmed defect with a failing test, cover the affected variants and verify the fixes together. Rerun what failed and what the fixes affect; the complete set runs once, on the combined commit (below). Keep release and test-harness revisions distinct. Do not send the maintainer into another RC cycle for the first failure while other findings are still unexamined.

**Which tests to run**

- Per change, while working and before landing, run only what the change can affect, measured against the merge base with `master` (committed, uncommitted and untracked files):
  - the red/green test of the change;
  - `make test-affected`: the Go unit tests of every package it can affect, dependents in other modules included;
  - `make verify-affected`: the `make verify-prepush` stages it touches, chosen by CI's path filters, on the committed change. It needs Docker for some stages; run it on remotedev when the laptop cannot;
  - on remotedev, when it can change the running platform, the stack scenarios that exercise the changed behaviour, by number, plus the smoke set: `STACK_SCENARIOS=smoke,04,25 make verify-stack`. `python3 scripts/stack/tags.py affected scripts/stack/scenarios` lists the candidates; a Foghorn or Helmsman change reaches most of them, so pick from the list by behaviour and never run the whole list per change;
  - `make ansible-molecule-run` on remotedev for every role it touches.
- Let every selected test finish and collect all failures before fixing. After a fix, rerun only what failed and what the fix affects.
- The complete set is `make test`, `make verify-prepush` (every CI job except Go test; stages in `VERIFY_PREPUSH_STAGES` in the `Makefile`) and `STACK_SCENARIOS=default make verify-stack`. Outside an rc phase it runs once, on the combined commit, before a push. Never run it per change, per review round or per agent.
- Release candidates: a landed fix needs its red/green test plus the tests of the packages it touches, not a full remotedev gate. The rc tag's GitHub CI and release run are the full gate; the rc is then rolled out to staging through the CLI and verified with `STACK_TARGET=staging make verify-stack`. Findings get a red test and a fix and go into the next rc. Remotedev reproduces single scenarios; it is not a pre-tag gate during an rc phase.
- Every bug found in development, CI, remotedev, or staging gets a scenario or focused test that fails on the bug before its fix lands. Record the failing assertion and the green result. Do not schedule nightly runs.
- Remotedev work goes through `scripts/remote-dev.sh run` or `submit`, which queue the job on the host (`--class short` for single-package tests and single scenarios). Never take `/srv/frameworks-dev/cache/.heavy-*.lock` or `.admission.lock` by hand and never wrap a gate in your own polling loop; use `remote-dev.sh queue`, `status` and `attach`. See `docs/development/remote-development.md`.

**Key rules:**

- Go uses tabs (enforced by `gofmt`)
- JS/TS/Svelte uses 2 spaces
- Unused variables: prefix with `_` (e.g., `_unused`)
- CI enforces linting on new code via baseline

## Building & Testing

**Always use the Makefile** - never use manual `go build` commands. See `Makefile` for all targets.

Common targets:

- `make build` - all services
- `make build-bin-<service>` - single service (e.g., `make build-bin-purser`)
- `make test` - run all tests (cached; `GO_TEST_CACHE=0` reruns all, `GO_TEST_COUNT=N` repeats)
- `make test-affected` - unit tests of the packages the current change can affect
- `make verify-affected` - the `verify-prepush` stages the current change can affect
- `make verify` - full verification (tidy, fmt, vet, test, build)

## Release and Migration Versions

`cli/internal/releases/catalog.yaml` is the authority for the next releasable
platform version and its safety metadata (`min_cli_version`, required release
transitions, and rollback restrictions). Keep it aligned with the actual next
tag before adding migrations or version-gated behavior.

- Schema migrations for code and baselines already on `master` target the next
  declared release. Never park them under a later hypothetical version.
- When changing the next release version, update the catalog, migration paths,
  transition `IntroducedIn` values, tests, operator tooling, and canonical docs
  together.
- Tags are shipped history, not a prerequisite for development: before a release,
  the latest tag may be behind exactly one pending catalog version. All unshipped
  migrations must target that version. Once tagged, the pending version becomes
  shipped and code-only work may continue without inventing another version.
- Run `make validate-migrations`; it checks the reachable Git tag, the one pending
  catalog version, immutable shipped migrations, and the embedded migration layout.
- Iterate on schema work with `make verify-schema-migrations`. It proves PostgreSQL's
  latest-tag baseline + pending migrations converges to the current baseline and
  verifies the current Replicated ClickHouse baseline replay on real engines. It is
  a strict subset of `make verify-prepush` (a guard keeps it one), so a gate that
  runs `verify-prepush` never runs it as well.
  ClickHouse release upgrades are cross-host migrations into a fresh Replicated
  destination for the legacy `v0.2.95` cutover; tagged convergence is enforced
  automatically once the latest shipped baseline is already Replicated.

## Prefer Scripts Over Manual Commands

**Always check for existing Makefile targets or `./scripts/` first.** Don't run raw tool invocations when a wrapper exists.

If a command requires multiple flags or is run repeatedly (e.g., `gremlins unleash ./pkg/auth --timeout-coefficient 5 --workers 4`), suggest creating a script:

```bash
# ./scripts/mutation-test.sh
./scripts/mutation-test.sh pkg/auth
```

Scripts provide: discoverable defaults, consistent flags, and documentation via code.

## Code Generation

- `make proto` - safe to run
- GraphQL codegen: use `make graphql-all` (gateway, frontend Houdini, Mac tray, SDK, reference docs); bare `make graphql` regenerates only the gateway and leaves the other consumers of `pkg/graphql/operations/**` stale.
  - Safe to run in your own worktree or workspace, and on `master` when you are the only agent working there.
  - On a `master` checkout that another agent may be editing at the same time, ask the user to run it: gqlgen rewrites `api_gateway/graph/schema.resolvers.go` and generated files across the tree, which can clobber concurrent edits or leave resolvers zeroed.
- After schema changes, run (or have the user run) codegen before editing `api_gateway/graph/schema.resolvers.go`

## Never Edit Generated Code

| Generated (don't edit)           | Source (edit this)                |
| -------------------------------- | --------------------------------- |
| `pkg/proto/*.pb.go`              | `pkg/proto/*.proto`               |
| `api_gateway/graph/generated/*`  | `pkg/graphql/schema.graphql`      |
| `api_gateway/graph/model/*`      | `pkg/graphql/schema.graphql`      |
| `website_application/$houdini/*` | `pkg/graphql/operations/**/*.gql` |

## Service Boundaries

- Each service owns its schema; no cross-service DB reads
- Use `pkg/clients/` for cross-service data
- **All DB queries MUST filter by `tenant_id`** (JWT middleware extracts it)
- Kafka events carry `tenant_id` in headers, not payload

## Git: Read-Only

**Agents never push or tag.** Do not run `git push` (including force pushes),
`git tag` to create, move, or delete a tag, `make release-tag`, `gh release create`,
or any equivalent command or API that publishes a release or changes a remote
ref. Do not request elevated permissions to do so. This applies even when a task
mentions committing, preparing a release candidate, or making a release. Agents
may audit, test, and make local commits when requested, then hand the human
maintainer the release results and the commands they must run themselves.

Never run: `reset`, `checkout <file>`, `clean`, `stash`, `revert`, `cherry-pick`

If changes need undoing, tell the user what to run.

## SOPS Files

For `gitops/secrets/*.env`, do not edit the encrypted file directly and do not improvise custom edit flows.

Use `gitops/scripts/sops-env.sh` only:

- `delete <file> <KEY> [KEY...]`
- `set <file> <KEY> <VALUE>`
- `insert-after <file> <AFTER_KEY> <KEY> <VALUE>`
- `insert-before <file> <BEFORE_KEY> <KEY> <VALUE>`

Required flow:

1. decrypt to a temp plaintext file in the same directory
2. modify the temp plaintext file
3. re-encrypt the temp plaintext file
4. replace the original encrypted file

## Behavioral Guidelines

**Ask, don't assume** - One clarifying question beats speculative changes

**Truth over appeasement** - Be honest about limitations; don't pretend stub services are implemented

**Code comments**: explain current behavior, a non-obvious invariant, or why the code is written this way at this site. Never history, roadmap, inner monologue, or obvious restatement. See `docs/standards/code-comments.md`.

**Avoid destructive commands without asking**: deleting production data, modifying external repos. The no-push/no-tag rule above is absolute, not an action to ask permission for.

## Agent Workflow

**PLAN files** (`PLAN_*.md` in repo root): Working log for non-trivial tasks. Update progress, end with sign-off.

**RFC files** (`docs/rfcs/`): Proposals. If approved and implemented, merge content into canonical docs (`docs/architecture/`, `docs/standards/`, `website_docs/`) and delete the RFC.
