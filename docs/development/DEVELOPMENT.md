# Development

How to build clusteraid, try a change, and get it through CI. How the code
fits together is in [the architecture doc](../architecture/architecture.md).

## Contents

- [Setup](#setup)
- [Make targets](#make-targets)
- [Try a change](#try-a-change)
- [Add a config field](#add-a-config-field)
- [Add an Argo CD app](#add-an-argo-cd-app)
- [GitHub App (deploy keys and pull requests)](#github-app-deploy-keys-and-pull-requests)
- [What CI runs](#what-ci-runs)
- [Dependency licenses](#dependency-licenses)
- [Releases](#releases)
- [Debugging Cluster API provisioning](#debugging-cluster-api-provisioning)
- [Known problems](#known-problems)

## Setup

- Install [Nix](https://github.com/DeterminateSystems/nix-installer) and
  [direnv](https://direnv.net/). The first time you `cd` into the repository,
  run `direnv allow`; after that every `cd` drops you into a Nix shell with
  the tools this repo uses.
- Docker must be installed and running to bring up a cluster. The unit tests
  don't need it.

The first `make build` is slow. It downloads about 630 MB of Go modules, then
compiles for 5 to 10 minutes. The modules and Go's build cache take about 7 GB
on disk. After that, a build takes seconds.

### Without Nix

`make build` and `make test` need only Go (the version in
[`go.mod`](../../go.mod)) and `make`. The rest is for the other targets and the
commit hooks:

| Tool | For | Install |
|---|---|---|
| golangci-lint, version 2 | `make format`, `make lint`, the hooks | [Install page](https://golangci-lint.run/docs/welcome/install/) |
| addlicense | `make addlicense`, the hooks | `go install github.com/google/addlicense@latest` |
| betterleaks, version 1 | the hooks | `go install github.com/betterleaks/betterleaks@v1` |
| cog | the hooks | [Cocogitto's README](https://github.com/cocogitto/cocogitto#installation) |
| pre-commit | the hooks | [pre-commit.com](https://pre-commit.com/#install) |
| jq | `make check-vulns`, `make fetch-k8s-eol` | Your package manager |

`go install` puts a tool in `$(go env GOPATH)/bin`, which has to be on your
`PATH`. The exact versions CI uses are in
[`ci.yaml`](../../.github/workflows/ci.yaml).

### Commit hooks

The [pre-commit](https://pre-commit.com/) hooks tidy `go.mod`, format, add
license headers, scan for secrets and check the commit message. To turn them
on, once per clone:

```sh
pre-commit install --hook-type pre-commit --hook-type commit-msg
```

## Make targets

| Target | Does |
|---|---|
| `make build` | Builds `./build/clusteraid` |
| `make build-storagectl` | Builds `./build/kubeaid-storagectl` |
| `make format` | Runs `golangci-lint fmt` |
| `make lint` | Runs `golangci-lint run ./...` |
| `make test` | Runs the unit tests and writes `coverage.out` |
| `make coverage` | Runs the tests, then opens the coverage report in a browser |
| `make check-coverage` | Runs the tests, then checks the thresholds in `testcoverage.yaml` |
| `make run-generators` | Regenerates the config reference, the CLI reference and the sample configs |
| `make check-generated` | Fails if the generated files are out of date |
| `make fetch-k8s-eol` | Refreshes the built-in Kubernetes end-of-life data and K3s images |
| `make check-vulns` | Runs govulncheck |
| `make addlicense` | Adds the Apache-2.0 header to Go files that lack it |
| `make check-licenses` | Fails if a runtime dependency has a license that isn't allowed |
| `make license-report` | Prints the license of every runtime dependency |

`make help` lists every target.

## Try a change

Use the smallest of these that shows your change.

### Run one package's tests

They need nothing but Go:

```sh
go test ./pkg/config/parser/...
```

`make test` runs everything. The prompt tests in `e2e/prompt` take a few
minutes of that.

### Generate a config

For a change to the questions or to the files they write:

```sh
make build
./build/clusteraid config generate --configs-directory ./outputs/configs/local/
```

Pick `local-k3d` as the provider. Docker has to be running, but no cluster is
created, and the repository you enter doesn't have to exist. "Create a new key"
writes the key files to `~/.ssh`.

### Bootstrap a local cluster

For a change to bootstrap. The cluster runs in Docker and creates nothing in a
cloud. It needs about 4 GB of memory and a private Git repository of your own,
which clusteraid pushes the cluster's configuration to.
[Local K3D cluster](../setup/local-k3d.md) shows how to set up the repository
and its keys. With the config from the step above:

```sh
./build/clusteraid cluster bootstrap --configs-directory ./outputs/configs/local/
./build/clusteraid cluster delete management --configs-directory ./outputs/configs/local/
```

With `--configs-directory`, everything a run writes (kubeconfigs, logs, the
K3D config, cloned repositories) goes into that directory, next to the
config files. Without it, clusteraid uses `~/.config/clusteraid/<cluster>/`,
or `~/Library/Application Support/clusteraid/<cluster>/` on macOS.

Use `--skip-pr-workflow` to push straight to kubeaid-config's default branch
instead of opening a pull request each time, when the repository is a
throwaway one.

## Add a config field

1. Add the field to the struct in [`pkg/config/general.go`](../../pkg/config/general.go)
   or [`pkg/config/secrets.go`](../../pkg/config/secrets.go), with a `yaml`
   tag and a comment. The comment becomes the field's description in the
   config reference. A new struct goes in one of these files too: the
   generator reads no others.
2. Put a static default in a `default:"..."` tag and simple rules in a
   `validate:"..."` tag. Defaults that depend on other fields go in a
   `hydrate*` function in [`pkg/config/parser`](../../pkg/config/parser),
   called from `parse.go`. Checks across fields go in
   [`pkg/config/parser/validate.go`](../../pkg/config/parser/validate.go).
   When several places need the same yes or no about the config, add a
   function to [`predicates.go`](../../pkg/config/predicates.go).
3. Run `make run-generators` and commit the regenerated
   `docs/reference/config-reference.md` and
   `cmd/kubeaid-core/root/config/templates/`. CI's `check-generated-fresh`
   job fails when you forget.

If `config generate` should ask for the field:

1. Add the question in [`pkg/config/prompt`](../../pkg/config/prompt), and a
   field for the answer to `PromptedConfig` in
   [`pkg/render/config.go`](../../pkg/render/config.go).
2. Write the answer out in
   [`pkg/render/templates`](../../pkg/render/templates).
3. Read it back in [`resume.go`](../../pkg/config/prompt/resume.go). A rerun
   over an existing config writes both files again from `PromptedConfig`, so a
   field it doesn't read back is lost.
4. Update the expected files, and check their diff:

   ```sh
   go test ./pkg/render/ -run TestRenderGoldenParity -update-golden
   ```

5. Extend the tests in [`e2e/prompt`](../../e2e/prompt), which drive the
   prompts in a pseudo-terminal and run with the normal `go test ./...`.

## Add an Argo CD app

The chart must already be in
[KubeAid](https://github.com/Obmondo/kubeaid/tree/master/argocd-helm-charts),
in the KubeAid version the cluster uses.

1. Add the Application template,
   `pkg/core/templates/argocd-apps/templates/<app>.yaml.tmpl`, and its
   values, `pkg/core/templates/argocd-apps/values-<app>.yaml.tmpl`. Copy an
   existing pair, such as `tetragon`. KubeAid's charts wrap the upstream ones,
   so upstream values go under the upstream chart's name.
2. Add both file names to the right list in
   [`pkg/constants/templates.go`](../../pkg/constants/templates.go):
   `CommonNonSecretTemplateNames` for every cluster, or the list for the
   provider or feature (`AWSSpecificNonSecretTemplateNames`,
   `HCloudSpecificNonSecretTemplateNames`, `VulnerabilityScanningTemplateNames`
   and so on). If the app depends on a new option, add a list and append it
   in `getEmbeddedNonSecretTemplateNames` in
   [`pkg/core/templates.go`](../../pkg/core/templates.go). For KubeOne bare
   metal, append it after the call to
   `appendCloudProviderNonSecretTemplateNames`, which starts that provider's
   list again.
3. A secret the app needs goes under `pkg/core/templates/sealed-secrets/<namespace>/`
   and in a `*SecretTemplateNames` list, appended in
   `getEmbeddedSecretTemplateNames`. clusteraid seals those before writing
   them. The `secrets` app is synced before yours, so its namespace has to
   exist by then: add it to `namespacesToBeCreated` in
   [`setup_cluster.go`](../../pkg/core/setup_cluster.go).
4. Values the templates read come from `TemplateValues` in
   `pkg/core/templates.go`.
5. Bootstrap syncs every app it finds, so most need nothing more. For one that
   has to come at a given point, add an `ArgoCDApp*` name in
   [`pkg/constants/constants.go`](../../pkg/constants/constants.go) and a step
   in `orderedApps` in
   [`bootstrap_cluster.go`](../../pkg/core/bootstrap_cluster.go).
6. Test that the templates render and that the right clusters get them.
   [`templates_security_test.go`](../../pkg/core/templates_security_test.go)
   is an example.

## GitHub App (deploy keys and pull requests)

On github.com, [`pkg/utils/githubapp`](../../pkg/utils/githubapp) logs in as
the clusteraid GitHub App with a device code, keeps the token in memory for
the run, and lists repositories, adds deploy keys, and opens and merges pull
requests through the REST API. The `config generate` questions are in
[`pkg/config/prompt/github.go`](../../pkg/config/prompt/github.go), and the
pull request wait in [`pkg/utils/git/pr.go`](../../pkg/utils/git/pr.go). Off
GitHub, with `git.disableGitHubApp: true`, or in a build without the app's
client ID, such as `make build`, clusteraid prints the keys and the pull
request link and waits for ENTER. [GitHub App login](../architecture/github-app-login.md)
has the details.

The unit tests in `pkg/utils/githubapp` run against an `httptest` server, and
[`e2e/prompt/github_test.go`](../../e2e/prompt/github_test.go) drives the
Git step against a fake GitHub, so neither needs a GitHub login.

## What CI runs

On every pull request, [`.github/workflows/ci.yaml`](../../.github/workflows/ci.yaml)
runs these jobs. The lint and Go jobs are skipped when the pull request changes
nothing they check.

| Job | Checks | Run it yourself |
|---|---|---|
| `markdown-lint` | Markdown, with the rules in `.markdownlint-cli2.yaml` | `npx markdownlint-cli2` |
| `yaml-lint` | YAML, with the rules in `.yamllint.yaml` | [`yamllint --strict .`](https://yamllint.readthedocs.io/en/stable/quickstart.html) |
| `commit-message-check` | Every commit follows Conventional Commits (cocogitto) | `cog check origin/main..HEAD` |
| `secret-scan` | No secrets in the pull request's commits (betterleaks) | `betterleaks git --redact --config .betterleaks.toml --log-opts=origin/main..HEAD .` |
| `golangci-lint` | Lint | `make lint` |
| `unit-tests` | All tests, then the coverage thresholds in `testcoverage.yaml` | `make check-coverage` |
| `go-build` | Everything builds with CGO off | `CGO_ENABLED=0 go build ./...` |
| `dependency-licenses` | [Dependency licenses](#dependency-licenses). It also uploads the license report | `make check-licenses` |
| `check-k8s-eol-fresh` | The built-in Kubernetes end-of-life data is current. Allowed to fail (`continue-on-error`) | `make check-k8s-eol` |
| `check-kubeaid-charts` | clusteraid's values render with the charts of the KubeAid release it is built against | `make check-kubeaid-charts` |
| `check-generated-fresh` | The generated files are up to date | `make check-generated` |
| `govulncheck` | Known vulnerable functions in the release binaries | `make check-vulns` |

`npx` comes with [Node.js](https://nodejs.org/). Node.js and yamllint aren't in
the Nix shell. `cog` and `betterleaks` are, or see [Without Nix](#without-nix).

[`e2e-local.yaml`](../../.github/workflows/e2e-local.yaml) bootstraps real K3D
and k0s clusters when a pull request changes `pkg/core`, `pkg/utils/kubernetes`,
`pkg/utils/kernel`, `e2e/local` or `e2e/compose`. It also runs every night and
on every release tag. [e2e/README.md](../../e2e/README.md) describes the tests.

### Fix a failed check

- Formatting: `make format` for Go, `npx markdownlint-cli2 --fix` for Markdown.
- The last commit message: `git commit --amend`.
- An older commit message: `git rebase -i origin/main`, and change `pick` to
  `reword` in front of that commit.
- A missing sign-off: `git rebase --signoff origin/main`.
- A real secret: revoke it first. Then take it out of the commit that added it.
  Deleting it in a new commit isn't enough, because CI scans every commit.
- A made-up secret in a test: put a `betterleaks:allow` comment on its line, in
  the commit that adds the line.

After an amend or a rebase, push with `git push --force-with-lease`.

## Dependency licenses

`make check-licenses` reads the resolved runtime dependencies of
`./cmd/clusteraid` and their license files. It allows Apache-2.0,
BSD-2-Clause, BSD-3-Clause, ISC, MIT and MPL-2.0. A pull request that adds a
dependency under another license fails CI, so check the license before you
build on a new library.

## Releases

Releases are in [release.md](release.md).

## Debugging Cluster API provisioning

When Cluster API doesn't finish creating a cluster:

- Read the logs of the Cluster API pods on the management cluster: the
  operator, the core provider, the kubeadm bootstrap and control plane
  providers, and the infrastructure provider.
- Log in to a control plane node over SSH and read
  `/var/log/cloud-init-output.log`.

## Known problems

- With a build from `make build`, Hetzner bare metal nodes don't get their
  disks set up. They download the `kubeaid-storagectl` release named after the
  build, such as `v0.35.0-53-gd42c9b44`, which doesn't exist. Set
  `kubeaidStoragectl.version` in `general.yaml` to a released version, such as
  `v0.35.0`, before you bootstrap.
- `clusterawsadm bootstrap iam create-cloudformation-stack` fails with "the
  IAM CloudFormation Stack create / update failed and it's currently in a
  `ROLLBACK_COMPLETE` state". There are usually IAM roles or policies left
  over with the same names. Delete them in the AWS console (filter on
  `cluster` or `clusterapi` in that region) and run it again.
