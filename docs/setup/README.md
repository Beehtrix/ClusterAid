# Setup

Everything you need to go from nothing to a running KubeAid cluster.

If you only want to see KubeAid work, follow the
[local K3D guide](local-k3d.md). It needs Docker and a GitHub account, and it
creates nothing in any cloud.

## The path

Every bootstrap, local or cloud, has the same five steps.

1. Install the CLI. See [Installation](../../README.md#installation), and
   check it with `clusteraid version`.
2. Prepare Git access. The CLI pushes generated configuration to your own
   `kubeaid-config` repository, and Argo CD in the cluster reads it back, each
   with its own SSH key. On GitHub, `config generate` adds both keys for you.
   See [Git and SSH keys](git-ssh-keys.md).
3. Generate the configuration:

   ```sh
   clusteraid config generate
   ```

   It asks a series of questions and writes `general.yaml` and `secrets.yaml`.
   When nothing is left to set up by hand, it asks "Bootstrap the cluster
   now?". Pick "Later" to check the config, Docker and both keys first, with
   `clusteraid config check`. That creates nothing.
4. Bootstrap:

   ```sh
   clusteraid cluster bootstrap
   ```

   It pushes the cluster's configuration to a branch of your repository, waits
   until that's merged, then creates the cluster. Argo CD installs the apps.
   See [the pull request](#the-pull-request) for who merges it.
5. Use the cluster. Bootstrap ends with the `export KUBECONFIG=...` line, and
   `clusteraid cluster status` shows the nodes, Argo CD apps and certificates.
   A VPN cluster with a managed Keycloak prints its Keycloak and NetBird steps
   instead; see the [post-bootstrap guide](post-bootstrap.md).

What bootstrap creates the cluster with depends on the provider. In a cloud or
on BYOH hosts it's Cluster API, from a temporary K3D cluster on your machine. On
generic bare metal it's KubeOne. With `local-k3d`, the K3D cluster is your
cluster, and `local-k0s` installs k0s on the Linux machine you run it on.

## Stop, resume or change the answers

Press Ctrl+C in `config generate` to stop. It asks whether to save the answers
so far: type `y`, because Enter alone means no. Run the same command again and
choose "Load existing" to go on from there.

A finished config can be loaded the same way, to change an answer. The files
are written again from the answers when you confirm, so fields you added to
`general.yaml` by hand and that `config generate` doesn't ask about, such as
`cluster.additionalUsers`, are lost. For a small change, edit the file and run
`clusteraid config check` instead.

## With a token from the Obmondo portal

Obmondo customers can fill in the setup form in the portal instead of running
`config generate`. The portal gives a short-lived token and a certname
(`<cluster>.<customer-id>`), and bootstrap downloads the config with them:

```sh
export CLUSTERAID_TOKEN=<token>
export CLUSTERAID_CERTNAME=<cluster>.<customer-id>

clusteraid cluster bootstrap
```

`--token` and `--certname` do the same, but other users of the machine can
read them in the process list. The files land in the same place as with
`config generate`, replacing a config that's already there. To run bootstrap
again without downloading it, for example after you edited `general.yaml`,
unset `CLUSTERAID_TOKEN` and keep the certname.

Back up `secrets.yaml` when bootstrap is done. Its path is printed at the end.

## The pull request

On GitHub, the clusteraid app opens the pull request and merges it. On another
server, or when GitHub won't merge it (a required review, for example),
bootstrap prints a link and waits: merge the pull request there, then press
ENTER. It may ask again later in the run.

Merge with a merge commit if you can. A squash or rebase merge also works: the
CLI then compares the files its commit changed, which fails if someone changed
those files on the default branch since.

## Where files land

| You run | Config files land in | Logs, kubeconfigs and the K3D config land in |
|---|---|---|
| `clusteraid config generate` | `~/.config/clusteraid/<cluster>/configs/` | `~/.config/clusteraid/<cluster>/` |
| `clusteraid config generate --configs-directory <dir>` | `<dir>` | `<dir>` |

On macOS `~/Library/Application Support/clusteraid/` replaces
`~/.config/clusteraid/`. On Linux `$XDG_CONFIG_HOME/clusteraid/` does, when
`XDG_CONFIG_HOME` is set.

`secrets.yaml` holds cloud credentials and tokens. Never commit it to a Git
repository or share it. When it isn't in the configs directory, a command also
looks in `~/.config/clusteraid/<cluster>/configs/`, so a checkout of
`kubeaid-config` works as `--configs-directory`.

Whichever form you use for `config generate`, use the same form for every
later command. A config written with `--configs-directory <dir>` is only
found when the command is given `--configs-directory <dir>` too. Without
`--configs-directory` or `--cluster-name`, a command uses the only cluster
with a saved config if there is exactly one, and stops otherwise.

Each run writes a log file under `logs/`, in the directory from the table's
last column. The terminal shows progress, errors and a few warnings; the full
detail is in the log file. A command that stops before it knows which cluster
it's for logs to `~/.config/clusteraid/logs/` instead.

## Guides

| Target | Guide |
|---|---|
| Local K3D | [local-k3d.md](local-k3d.md) |
| Local k0s, on a Linux machine you keep | [local-k0s.md](local-k0s.md) |
| AWS, with or without EKS | [aws.md](aws.md) |
| Azure, with or without AKS | [azure.md](azure.md) |
| Hetzner: HCloud, bare metal or hybrid | [hetzner.md](hetzner.md). With HCloud, pick "Later" and [change the worker type](hetzner.md#change-the-worker-machine-type) before you bootstrap |
| BYOH, your own Ubuntu hosts (experimental) | [byoh.md](byoh.md) |
| Generic bare metal with KubeOne (deprecated) | No guide. `config generate` covers the required values; see [Upgrade a bare-metal cluster](../operations/upgrade-bare-metal.md) for day 2 |

The [configuration reference](../reference/config-reference.md) lists every
key of `general.yaml` and `secrets.yaml`, and the
[CLI reference](../reference/cli-reference.md) every command and flag.

After a cluster is up:

- [Post-bootstrap guide](post-bootstrap.md) for VPN clusters with a managed Keycloak
- [Troubleshooting](troubleshooting.md) when a bootstrap fails
