# Release

Versions are managed by [cocogitto](https://docs.cocogitto.io/) (`cog`) from Conventional Commit history. A release is produced by running `cog bump`, which derives the next version from commits since the last tag, updates `CHANGELOG.md`, creates a release commit, tags it, and pushes the tag. There is no `version.txt`: the version is the tag, and `goreleaser` injects it into the binaries via `-ldflags` at build time.

## Installing cog

One-time setup on your host. Pick one:

```bash
# Static binary (all platforms), pinned version
curl -fsSL https://github.com/cocogitto/cocogitto/releases/download/7.0.0/cocogitto-7.0.0-x86_64-unknown-linux-musl.tar.gz \
  | tar xz -C /tmp
install -m 755 /tmp/x86_64-unknown-linux-musl/cog ~/bin/cog

# macOS
brew install cocogitto

# Cargo (from source)
cargo install cocogitto
```

Swap `x86_64-unknown-linux-musl` for `aarch64-unknown-linux-gnu` on ARM64 Linux, or `aarch64-apple-darwin` / `x86_64-apple-darwin` on macOS.

## Cutting a release

You need Go, `jq`, push access to `main`, and two Git remotes: `origin` for GitHub and `gitea` for the internal mirror. The last step pushes to both.

From a clean `main` (`cog.toml` refuses any other branch):

```bash
cog bump --auto            # or --patch / --minor / --major / --version X.Y.Z
cog bump --version X.Y.Z-rc.N   # a release candidate
```

A tag with a suffix, like `vX.Y.Z-rc.N`, is published as a pre-release on GitHub and Gitea, so `install.sh` keeps installing the last full release.

`cog` reads `cog.toml` and runs:

1. Pre-bump hooks: `make run-generators` rebuilds the generated files. `make check-k8s-eol` stops the release if the built-in Kubernetes end-of-life data, K3s images or compatibility data are out of date: commit what it refreshed, then bump again. Then `sed` updates the version pin in `flake.nix`. The `nix-update` step that refreshes `vendorHash` is commented out because it takes a few minutes; enable it when installing with Nix has to work for that release.

2. Bump: writes the new version into `CHANGELOG.md`, creates the release commit (`chore(version): vX.Y.Z`), and creates the tag `vX.Y.Z`.

3. Post-bump hooks: push `main` and the tag to both remotes: `origin` (the GitHub repo) and `gitea` (the internal mirror). The GitHub push is what fires `.github/workflows/release.yaml` to build binaries.

Merge commits are skipped when deriving the next version (`ignore_merge_commits = true` in `cog.toml`). `cog bump --auto` does nothing when there is no `feat` or `fix` since the last tag. While the version is below 1.0.0, a breaking change counts as its type does: `feat!` raises the minor version and `fix!` only the patch version. Pass `--minor` when a breaking fix should be easier to notice.

## What CI does on tag push

Three jobs run in parallel from `.github/workflows/release.yaml`:

| Job | Does |
|---|---|
| Security scan (`scan_sourcecode`) | Trivy scans the source tree. Findings are appended to the workflow run summary. |
| Release notes (`create-release`) | Generates release notes with `cog changelog --at <tag>`, tidied by `.github/scripts/release-notes.awk`, then creates the GitHub release via `softprops/action-gh-release`, as a pre-release when the tag has a suffix. |
| Binaries and packages (`build_and_publish_clusteraid_binaries`) | `goreleaser -f .goreleaser-github.yaml` builds `clusteraid` for darwin/linux × amd64/arm64 and `kubeaid-storagectl` for linux × amd64/arm64 (as a bare binary, which bare-metal nodes download), packages the linux builds as `.deb` / `.rpm` / `.apk` / `archlinux` via `nfpms`, and attaches everything to the release. |

The tag also starts `.github/workflows/e2e-local.yaml`, which bootstraps Local K3D and k0s clusters and opens an issue if that fails. The release doesn't wait for it.

The tag pushed to `gitea` runs `.gitea/workflows/release.yaml`: a Trivy scan, and `goreleaser -f .goreleaser-gitea.yaml`, which creates the Gitea release with the `cog changelog` notes and `CHANGELOG.md` attached, and no binaries.
