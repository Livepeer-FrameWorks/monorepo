# Build & Packaging - Multi-Platform Release Pipeline

FrameWorks releases Linux Docker images, Linux service binaries, a signed/notarized macOS CLI, signed/notarized macOS service binaries where supported, a macOS tray app, and a macOS `.pkg` installer.

Current target set:

- Docker images: `linux/amd64`, `linux/arm64`
- CLI: `linux/amd64`, `linux/arm64`, `darwin/arm64`
- Service binaries: `linux/amd64`, `linux/arm64`, plus `darwin/arm64` for services marked `darwin_binary=true` in `.github/release-components.json`

Linux amd64 jobs run on GitHub-hosted `ubuntu-latest`. Linux arm64 image and service-binary jobs run on GitHub-hosted `ubuntu-24.04-arm`. macOS signing/notarization jobs run on the self-hosted `macos-arm64-self-hosted` runner. `darwin/amd64` is not produced.

## Architecture

```
                         release.yml
                              │
        ┌─────────────────────┼──────────────────────┐
        ▼                     ▼                      ▼
  ubuntu-latest        ubuntu-24.04-arm      macos-arm64-self-hosted
  ┌──────────────┐     ┌──────────────┐      ┌────────────────────┐
  │ Docker amd64 │     │ Docker arm64 │      │ CLI darwin/arm64   │
  │ svc linux/64 │     │ svc linux/64 │      │ svc darwin/arm64   │
  │ CLI linux    │     │ webapps arm64│      │ tray app, .pkg     │
  │ webapps amd64│     └──────────────┘      │ codesign/notarize  │
  └──────────────┘                           └────────────────────┘
                              │
                     ┌────────┴────────┐
                     ▼                 ▼
                GitHub Release     Homebrew tap
```

## Runner Setup

**Self-hosted runner:** `macos-arm64-self-hosted`.

Installed software:

- Go, Homebrew, Xcode/XcodeGen, and packaging/notarization tooling
- Docker Desktop for any local Mac-runner container work

Signing certificates are not expected to be preinstalled on disk. Release jobs import them into a temporary keychain from GitHub Secrets via `scripts/ci/setup-signing-keychain.sh` and clean up with `scripts/ci/cleanup-signing-keychain.sh`.

## Build Matrix

### Go Services (`release.yml`)

| Target         | Runner                  | CGO      | Notes                                   |
| -------------- | ----------------------- | -------- | --------------------------------------- |
| `linux/amd64`  | ubuntu-latest           | zig musl | All services                            |
| `linux/arm64`  | ubuntu-24.04-arm        | zig musl | All services, native ARM                |
| `darwin/arm64` | macos-arm64-self-hosted | No       | Services with `darwin_binary=true` only |

### External Media Dependencies

The monorepo release manifest can include external MistServer and Livepeer release assets, but
their build workflows live outside this repository. Treat those upstream workflows as the source
of truth for their runner and compiler details.

### Docker Images

Service and webapp Docker images are built per arch, then `merge-image-manifests` and `merge-webapp-manifests` assemble multi-arch tags for GHCR and Docker Hub. The edge image builds per variant and arch in `build-edge-image`, and `merge-edge-image` assembles its tags. That build has no layer cache. Its own layers take about 20 s, while a `type=gha` cache exported the multi-GB accelerator base layers (418 s for `cuda`), never produced a hit, and evicted other caches at the 10 GB limit.
When multiple binaries share one Dockerfile/context, the component catalog's
optional `docker_cmd` selects the command package passed as `CMD_PACKAGE`.
It must match the component's native `cmd`; release tests enforce this for the
Periscope Query and Metering sibling binaries.

## Code Signing & Notarization

All darwin binaries and the .pkg are signed and notarized on the Mac runner.

**Binary signing:**

```
codesign --sign "$APPLE_DEVELOPER_ID" --timestamp --options runtime <binary>
```

**Notarization:**

```
xcrun notarytool submit <zip> --apple-id ... --team-id ... --password ... --wait
xcrun stapler staple <artifact>
```

**.pkg signing** uses a separate Developer ID Installer certificate:

```
productsign --sign "$APPLE_INSTALLER_ID" unsigned.pkg signed.pkg
```

### Secrets

| Secret                        | Purpose                             |
| ----------------------------- | ----------------------------------- |
| `APPLE_CERTIFICATE_P12`       | Developer ID Application cert       |
| `APPLE_INSTALLER_P12`         | Developer ID Installer cert         |
| `APPLE_CERTIFICATE_PASSWORD`  | Application cert P12 password       |
| `APPLE_INSTALLER_PASSWORD`    | Installer cert P12 password         |
| `APPLE_DEVELOPER_ID`          | Application signing identity string |
| `APPLE_INSTALLER_ID`          | Installer signing identity string   |
| `APPLE_ID`                    | Apple ID email (notarization)       |
| `APPLE_APP_SPECIFIC_PASSWORD` | Notarytool password                 |
| `APPLE_TEAM_ID`               | Developer Team ID                   |

## Distribution Channels

### GitHub Release

Every tagged release publishes:

- `frameworks-cli-v*-{linux-amd64,linux-arm64}.tar.gz`
- `frameworks-cli-v*-darwin-arm64.zip` (primary macOS CLI artifact)
- `frameworks-{service}-v*-{linux-amd64,linux-arm64}.tar.gz`
- `frameworks-{service}-v*-darwin-arm64.zip` for services marked `darwin_binary=true`
- `frameworks-v*.pkg` (macOS installer: CLI + tray app)
- `manifest.yaml` (machine-readable release metadata)
- service and webapp Docker images pushed to GHCR and Docker Hub

### .pkg Installer (`scripts/macos-pkg/`)

Bundles CLI binary (`/usr/local/bin/frameworks`) and tray app (`/Applications/FrameWorks.app`). Built with `pkgbuild` → `productbuild` → `productsign`. Requires macOS 14.0+.

The .pkg does NOT install the edge stack. Edge provisioning is done through the CLI.

### Homebrew Tap (`Livepeer-FrameWorks/homebrew-tap`)

```
brew tap livepeer-frameworks/tap
brew install frameworks-cli          # CLI (macOS + Linux)
brew install --cask frameworks       # Tray app (macOS only)
```

Auto-bumped on each release by `scripts/bump.sh` in the tap repo, triggered from the monorepo's manifest job using `GITOPS_APP_ID` for cross-repo auth.

### Install Script

`scripts/install.sh` — curl-pipe-sh installer for CLI binary. Detects OS and arch and downloads the packaged release asset (`.zip` on macOS, `.tar.gz` on Linux).

### SDK, Player, and StreamCrafter Packages

The SDKs (`@livepeer-frameworks/api` on npm, `livepeer-frameworks` on PyPI, and `github.com/Livepeer-FrameWorks/sdk-go`) share one version, kept in `npm_api/package.json`. The player (`@livepeer-frameworks/player-{core,react,svelte,wc}`) and StreamCrafter (`@livepeer-frameworks/streamcrafter-{core,react,svelte,wc}`) packages version on their own. None of them follows the platform tag. CI never publishes; the owner publishes from a workstation with `scripts/publish-packages.sh`.

Release procedure:

1. `pnpm changeset` describes the change.
2. `pnpm version-packages` bumps the versions and changelogs, and copies the SDK version into `sdk_go` and `sdk_python` (`make sdk-version-sync`).
3. Commit the result and push it to master.
4. Run `scripts/publish-packages.sh` from a clean checkout of that commit.

The script refuses a dirty working tree or a commit that `origin/master` does not contain. It publishes only versions a registry does not have yet, so a re-run after a failure continues where the previous run stopped:

- **Gates.** `make sdk-release-gates` and the playback-verifier test (`TestSDKPlaybackTokensPassThePlaybackVerifier`) run first; a failure publishes nothing. CI runs the same checks in the `sdk` and `generated-contracts` jobs of `ci.yml`.
- **npm.** One `npm login`, then every package builds in dependency order and each new version publishes with `pnpm publish --access public`, which rewrites `workspace:` ranges to real versions. `@livepeer-frameworks/api` publishes first, then the player and StreamCrafter cores, then their wrappers. A core whose `@livepeer-frameworks/api` version is not on npm is refused, because it would not install. The packages carry no provenance attestation, since npm issues those only to CI builds.
- **PyPI.** `sdk_python` is built in the `make sdk-py-venv` environment, checked with `twine check`, and uploaded with `twine upload` using the owner's PyPI credentials.
- **Go.** In a clone under `$TMPDIR`, the release commit is built on top of sdk-go `main`: the `sdk_go/` tree at the release commit plus `testdata/sdk_conformance`, with `replace ../pkg` swapped for the pseudo-version of the released monorepo commit, then `go vet` and `go test`. `git push --atomic` sends `main` and the `v<version>` tag together with the owner's git credentials, so a `main` that moved rejects both. The first release, with no `main` yet, starts from the `git subtree split` history of `sdk_go/`. The pseudo-version resolves only while the monorepo is public, because `pkg` is fetched from it.
- **Tag.** Once npm, PyPI, and the Go mirror serve the SDK version, the script tags the commit `sdk-v<version>` locally and prints the push command. `make verify-api-compat` reads that tag.

`--dry-run` prints the registry state and every publish, push, and tag without running the gates or changing anything. `--only npm|pypi|go` publishes to one registry.

## Deployment Identity Model

A service instance on a node is a `(deploy_mode, artifact_identity)` tuple. `deploy_mode` is `docker` or `native` and is selectable per service per node — a single cluster mixes both freely.

- **Docker mode identity** is `image@sha256:<digest>`. The OCI manifest digest is the source of truth; the tag string is cosmetic.
- **Native mode identity** is `(url, sha256:<checksum>)`. The tarball SHA is what `ansible.builtin.get_url` validates and what Helmsman compares against when applying agent-pulled updates.
- **`platform_version`** (e.g. `v0.2.40`) is the umbrella tag for the release.
- **`service_version`** in `manifest.services[*]` is **artefact provenance**: which release actually produced this component's bytes. It usually equals `platform_version`, but for carried-forward components it stays at the baseline tag — see the next section.

Mixed fleets mean an "unchanged" component is a per-mode statement: `target_identity == installed_identity` for the mode the node runs. Not "same version label."

## Carry-Forward (Source-Hash Decided)

A release that touches one service does not need to rebuild seventeen. The `tools/release-plan/` Go program runs before the build matrix, computes a deterministic source-hash per component, looks up the baseline release's recorded hash, and emits a per-component decision: `build` or `carry_forward`.

### Source-hash recipe (per Go service)

The hash inputs match `tools/release-plan/hash.go`:

| Input                                                                                                                                                                                      | Why                                                                                                |
| ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ | -------------------------------------------------------------------------------------------------- |
| Files in the import closure of `release-components.json:.cmd` for the service, restricted to monorepo-internal packages                                                                    | The actual source compiled into the binary (incl. the committed generated `*.pb.go`)               |
| The exact `.proto` source closure: the `.proto` behind each generated proto package in the import closure, plus their transitive proto imports; **never every `.proto` under `pkg/proto`** | Defense-in-depth on the generated code, without a one-proto edit invalidating every proto consumer |
| `<service>/go.mod` + `go.sum`                                                                                                                                                              | Third-party dependency pins                                                                        |
| `pkg/go.mod` + `pkg/go.sum`                                                                                                                                                                | Required because of `replace github.com/Livepeer-FrameWorks/monorepo/pkg => ../pkg`                |
| `<service>/Dockerfile`                                                                                                                                                                     | Image build is a function of the Dockerfile too                                                    |
| The component's `release-components.json` entry (`cmd`, `docker_cmd`, cgo, darwin_binary flags)                                                                                            | Entrypoints and build flags affect output                                                          |
| `.go-version` (Go toolchain)                                                                                                                                                               | Toolchain bumps invalidate everything                                                              |
| Workflow salt: `sha256(release.yml + tools/release-plan/*.go excluding *_test.go)`                                                                                                         | CI build-logic changes force a full rebuild                                                        |

Test files (`*_test.go`) are excluded; they don't affect the binary. The import closure comes from `go list -deps -json <cmd>`, run from the service's module root, and is the **union across every platform the component ships**: `linux/amd64` and `linux/arm64`, plus `darwin/arm64` when `darwin_binary` is set. This keeps platform-specific files (e.g. `*_darwin.go`) in the hash so a single-platform change can't be carried forward incorrectly. CGO is enabled only for components marked `cgo: true` in `.github/release-components.json`. A file-target `cmd` (`cmd/x/main.go`, which `go list` reports as the synthetic `command-line-arguments` package) still has its entrypoint hashed.

The proto-source closure resolves each generated `pkg/proto/<x>/*.pb.go` in the Go closure back to its `.proto` via the protoc `// source:` header, then follows that proto's `import` statements transitively. Because generated code is committed and CI keeps it in lockstep with source (`make proto` + `git diff --quiet pkg/proto/`), the binary's identity is exactly "what it compiles"; a change to an unrelated proto carries the service forward. Keeping that closure small is the job of the proto layering rules in [`docs/standards/proto-layering.md`](../standards/proto-layering.md), enforced by `TestProtoLayering` in `tools/release-plan`.

### Source-hash recipe (per web interface)

Web interface hashes include the interface context, root pnpm manifests and lockfile, Node toolchain, release workflow salt, GraphQL generation inputs when applicable, and every repository-root build input declared by `extra_hash_paths` in `.github/release-components.json`. The extra paths are required for workspace dependencies such as `npm_player`, `npm_studio`, and shared packages because the interface Dockerfiles compile their source even though it lives outside the interface context. Generated dependency and output directories such as `node_modules`, `build`, `dist`, `.svelte-kit`, and `$houdini` are excluded.

Every external `COPY` input in an interface Dockerfile must be covered by the root inputs, automatic GraphQL inputs, or that interface's `extra_hash_paths`. This prevents a changed SDK from being carried forward inside an older Chartroom or Foredeck bundle.

### Source-hash recipe (edge image)

The single-image edge container (`frameworks-edge`, manifest `services[]` entry `edge`) gets one decision that covers all four variants: `cpu` (linux/amd64 + linux/arm64) and the amd64-only `cuda`, `tensorrt` and `openvino` accelerator images. The `release-plan` job depends on `resolve-mistserver` and passes the pinned `mistserver-release-index.json` as `--mist-index`, so the decision hashes exactly the Mist release the build would bake. The recipe lives in `tools/release-plan/edge.go`:

| Input                                                                                                  | Why                                                                                            |
| ------------------------------------------------------------------------------------------------------ | ---------------------------------------------------------------------------------------------- |
| Every file under `edge/` except the staged `edge/dist/`, with its executable bit                       | `Dockerfile` (CPU base default, S6 overlay version + checksums), `stage-dist.sh`, `rootfs/`    |
| The helmsman decision's `source_hash`                                                                  | The image bakes the helmsman linux tarball                                                     |
| Mist `release_tag`, and per variant + platform the native tarball name + checksum                      | `MIST_VERSION` and the Mist tree baked into `/usr/share/frameworks/dist`                       |
| Per accelerator variant, the Mist base image `ref@digest`                                              | Accelerator variants build `FROM` Mist's runtime image                                         |
| The `caddy` entry in `config/infrastructure.yaml` (version + linux-amd64/linux-arm64 URL and checksum) | The baked Caddy binary and `CADDY_VERSION`                                                     |
| Workflow salt                                                                                          | Covers the `build-edge-image` steps, including the `ubuntu:24.04` CPU base and stage-dist args |

One hash serves every variant because the manifest records one `source_hash` per `services[]` entry, and CLI manifest decoding is strict, so a per-variant hash field would break every released CLI that reads the manifest. The variants share every input except Mist's per-profile artifacts, which all come from the same Mist release. `TestEdgeImageVariantsMatchReleaseWorkflow` keeps the variant list in `edge.go` equal to the `build-edge-image` matrix.

The image bakes no per-tag value. `CONFIG_SCHEMA_VERSION` is not staged into `versions.env`; provisioning sets `FRAMEWORKS_CONFIG_SCHEMA_VERSION` from the release manifest, and every convergence check ignores `config_schema`.

The edge image carries forward only when:

1. its hash equals the baseline `edge` entry's `source_hash`,
2. helmsman itself carries forward, so the baked helmsman bytes and `HELMSMAN_VERSION` are the ones the baseline image contains, and
3. the baseline entry pins every variant with an image and digest in both Docker Hub and GHCR.

On carry-forward, every `build-edge-image` step is skipped. The job itself still runs, because a skipped job would also skip `merge-edge-image` and the manifest. `merge-edge-image` then runs `docker buildx imagetools create` from each variant's baseline `image@digest` to this release's tags, in both registries. The CPU variant also gets the track tag. A single-source `imagetools create` is a carbon copy, and the job fails if a new tag resolves to a digest other than the carried one. It writes no `image-edge.json`: the manifest job emits the carried `edge` entry from the release plan like any other carried service, with the baseline's `service_version`, digests and variants plus `carried_from`. A built edge image records the decision's `source_hash` on its manifest entry, which is what the next release compares against.

The floating inputs a hash cannot see are the same as for the service images. The `ubuntu:24.04` tag and the apt packages installed on top of it are only refreshed when some hashed input changes.

### Baseline resolution

Platform tags are `vX.Y.Z` or lowercase `vX.Y.Z-rcN` (for example,
`v0.3.11-rc1`). Uppercase `-RC1` and dotted `-rc.1` are not release-pipeline
spellings. Run `make release-preflight RELEASE_VERSION=v0.3.11-rc1` after
committing the release inputs and before tagging. The catalog and migration
directories remain on the base `v0.3.11`; its minimum CLI version names an RC,
not the later GA binary, so every RC tagged from that entry accepts its own CLI.
Raising it to a later RC is how a release refuses older CLIs: `v0.3.11` requires
`v0.3.11-rc23`, the first CLI whose YugabyteDB role removes the in-place engine
tree and whose backups resolve `ysql_dump` from the selected release.

Stable and RC tags form one semantic-version lineage. The baseline is always the newest
released tag strictly before the new tag, regardless of channel. This makes the latest RC
the natural baseline for its GA promotion, while preventing an old RC from displacing a
newer stable release when the next RC is built.

`tools/release-plan/baseline.go` records the selected predecessor in the output's
`baseline_lineage` so operators can audit the choice.

Release publication advances `candidate` for every tag, `stable` only for GA tags, and
the legacy `rc` pointer only for RC tags. Pointer updates compare semantic versions and
refuse to move backward. Production clusters track `stable`; staging and release-like
development clusters track `candidate`.

### Atomic BOM carry-forward

When a component carries forward, the new release manifest copies the baseline's **entire component BOM** verbatim — both Docker and native identity blocks together:

```yaml
services:
  - name: bridge
    service_version: v0.2.37
    image: ghcr.io/.../frameworks-bridge:v0.2.37
    digest: sha256:<v0.2.37 digest>
    images:
      dockerhub: { image: ..., digest: ... }
      ghcr: { image: ..., digest: ... }
    source_hash: sha256:<unchanged>
    carried_from: v0.2.37
native_binaries:
  - name: bridge
    source_hash: sha256:<unchanged>
    carried_from: v0.2.37
    artifacts:
      - { arch: linux-amd64, url: <v0.2.37 url>, checksum: sha256:<v0.2.37> }
      - { arch: linux-arm64, ... }
      - { arch: darwin-arm64, ... }
```

For Helmsman and Privateer, which ship as native binaries without a corresponding
`services` entry, `carried_from` identifies the immediately preceding manifest.
The tag in the release asset URL identifies the build. If RC1 built Helmsman and
RC2 and RC3 both reused it, RC3 lists RC2 as the baseline and the CLI publishes
RC1 as the component version. All architectures must agree on that build tag.
This keeps Foghorn from restarting an edge for an unchanged binary. See
[edge deployment](edge-deployment.md) for the rollout checks.

### Notarization caveats (Darwin / `.pkg`)

Darwin binaries are signed and notarized at build time. A carried-forward Darwin binary is safe **within the notarization-cert validity window** of the original build (typically ~90 days). Beyond that, re-stapling (`xcrun stapler staple`) is required even when the binary bytes are identical. The `.pkg` installer is itself a function of the binaries it bundles plus the installer cert; carry it forward only when CLI Darwin + tray app + installer cert + pkg-build script are all unchanged.

### External dependencies

`external_dependencies.mistserver` and `external_dependencies.go-livepeer` are never built by this monorepo's CI — `release.yml` queries the GitHub API for the upstream release tag and records the digest + asset URLs. If the upstream tag is unchanged, the new manifest records the same image digest and native asset checksums; provisioning then naturally no-ops because Docker compares the digest and native installs compare the tarball checksum. Because the platform release pins go-livepeer, `cluster release apply` converges the Livepeer gateway and signer hosts to it after the platform services, and `cluster status` reports a host as current only when its go_service install sentinel names one of the release's go-livepeer artifacts. The installed version is read from the role's `.artifact-version` record, never by executing the go-livepeer binary, which has no `version` subcommand.

## Key Files

- `.github/workflows/release.yml` — image, binary, tray app, `.pkg`, manifest, GitHub release, and Homebrew tap jobs
- `.github/release-components.json` — service/webapp release matrix and `darwin_binary` flags
- `config/infrastructure.yaml` — pinned third-party Docker images (`caddy`, postgres, kafka, ...) with `image + digest + artifacts`
- `tools/release-plan/` — source-hash + baseline + BOM carry-forward decision engine; run as `make release-plan TAG=vX.Y.Z`
- `cli/pkg/provisioner/artifact_resolver.go` — resolves Docker images from the manifest as `image@digest` for first-party services, external deps, and infrastructure entries
- `scripts/macos-pkg/build-pkg.sh` — .pkg build + sign + notarize
- `scripts/macos-pkg/Distribution.xml` — Installer metadata
- `scripts/install.sh` — curl-pipe-sh CLI installer
- `cli/pkg/selfupdate/updater.go` — packaged asset selection and in-place CLI update logic

## Gotchas

- Homebrew tap bump is `continue-on-error: true` — a failed tap update doesn't block the release.
- The macOS CLI zip is the shipped notarized container and the only supported macOS CLI release asset.
- The `GITOPS_APP_ID` variable (not secret) is reused for both gitops and homebrew-tap repo access. The app needs `repositories: homebrew-tap` in the token scope.
- `libsrtp` Homebrew package is called `srtp`, not `libsrtp`.
- `edge/dist/` is build output of `edge/stage-dist.sh` and is gitignored. A local tree
  may hold a dev stub there (for example `MIST_VERSION=stub-0.0.1`). The release build
  stages the pinned helmsman, MistServer and Caddy tarballs into it, and the edge
  release hash excludes it.
