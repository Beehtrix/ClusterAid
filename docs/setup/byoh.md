# BYOH cluster

This guide builds a cluster on Ubuntu servers you already run, with the BYOH
(bring your own host) provider. clusteraid installs Platform9's BYOH agent on
each server over SSH, and Cluster API turns the servers into nodes.

BYOH is experimental. It runs a Platform9 `main` build, not a tagged release,
and its config may still change. Don't use it for production clusters yet.

How the provider works inside (agents, pools, rehoming) is explained in
[BYOH provisioning](../architecture/byoh-provisioning.md). This guide only
covers the steps.

## Before you start

On your machine:

- clusteraid is installed (`clusteraid version`).
- Docker is running. Bootstrap starts a K3D management cluster in it.
- You can SSH into every server as root. clusteraid uses the key in
  `cloud.byoh.ssh.privateKeyFilePath`, or your SSH agent when no key file is
  set.
- A `kubeaid-config` repository and its two deploy keys. On GitHub,
  `config generate` logs in as the clusteraid GitHub App and adds the keys
  for you. Elsewhere you add them yourself. See
  [Git and SSH keys](git-ssh-keys.md).

On every server:

- Ubuntu 22.04, 24.04 or 26.04, amd64, all on the same release.
- cgroup v2. Kubernetes v1.35 and newer won't start on cgroup v1.
- `curl` installed.
- A unique host name. BYOH names the node after it.
- It can reach your machine on port 6550, the management cluster's API.
- It can reach the internet: apt, `quay.io` (Kubernetes bundles) and GitHub.
- It isn't already a node of another cluster.

On the network:

- One free IP on the servers' subnet, outside any DHCP range. kube-vip holds it
  as the control plane's virtual IP. It can't change later.

## 1. Pick the Kubernetes version

BYOH can only install the Kubernetes patch versions Platform9 publishes a
bundle for, and the list depends on the Ubuntu release. `config generate`
asks the registry and only offers those versions. When it can't reach the
registry, it says so and offers all current Kubernetes versions. Then pick one
from the list below; `config check` and bootstrap check it. The current list is in
[Kubernetes version support](../reference/kubernetes-version-support.md).

Your KubeAid version (`forkURLs.kubeaid.version`) must also ship the BYOH
controller clusteraid pins. If it doesn't, bootstrap stops once it has cloned
KubeAid, before it waits for the controller.

## 2. Generate the configuration

```sh
clusteraid config generate
```

Pick `byoh (Ubuntu servers you already have, experimental)` as the cloud
provider. After the cluster name, it asks these, with the NetBird mesh question
between the version and the addresses:

| Question | What to answer |
|---|---|
| Ubuntu release on the hosts | The release every server runs |
| K8s version profile | The versions Platform9 has a bundle for on that Ubuntu release. See [Kubernetes version support](../reference/kubernetes-version-support.md) |
| This machine's address, as the hosts see it | An IP or DNS name of this machine that the servers can reach. The default is the address your machine uses for outbound traffic |
| Control-plane host #1, #2, ... | SSH address of each control plane server. Use 1, 3 or 5: an even count is refused |
| Add a worker host? | Yes for each worker, or no for a control-plane-only cluster |
| Worker node-group name | Defaults to `workers` |
| Control-plane virtual IP | The free IP from [Before you start](#before-you-start) |

The security and Git questions come after these. BYOH has no Backups step.

`secrets.yaml` stays empty for BYOH: there are no cloud credentials.

The BYOH part of `general.yaml` looks like this:

```yaml
cloud:
  byoh:
    ssh:
      port: 22
      knownHosts:                   # config generate fills this in
        - "192.0.2.10 ecdsa-sha2-nistp256 AAAA..."
        # one line for each server
    managementCluster:
      apiServerHost: 192.0.2.1      # this machine, as the servers see it
    os:
      version: "24.04"
    controlPlane:
      endpoint:
        host: 192.0.2.100           # free IP, held by kube-vip
        port: 6443
      hosts:
        - address: 192.0.2.10
        - address: 192.0.2.11
        - address: 192.0.2.12
    nodeGroups:
      - name: workers
        labels:
          node-role.kubernetes.io/workers: ""
          node.cluster.x-k8s.io/nodegroup: workers
        hosts:
          - address: 192.0.2.20
```

Edit it before bootstrap if you need:

| Field | Set it when |
|---|---|
| `ssh.privateKeyFilePath` | The root key isn't in your SSH agent |
| A host's `ssh` | That server needs its own key or port |
| A host's `privateAddress` | The server has several networks and the nodes should talk over a different one than the SSH address |
| `controlPlane.replicas` | You want a spare control plane host. See [Upgrading](#upgrading) |
| `kubelet` | You want kubelet tuning, like `maxPods` |
| `installKubernetes: false` | Your servers come from a golden image that already has containerd, kubeadm and kubelet at the cluster's version |

Every field is in the [config reference](../reference/config-reference.md).

## 3. Check the configuration

```sh
clusteraid config check
```

This runs the checks bootstrap runs before it creates anything, and creates
nothing itself:

- `general.yaml` and `secrets.yaml` are valid, with bootstrap's rules. For BYOH
  that includes the Kubernetes version having a Platform9 bundle;
- Docker is reachable and can run the K3D cluster;
- Argo CD's deploy key can read kubeaid-config, with a warning if it can also push;
- clusteraid's push key, or your SSH agent, can push to kubeaid-config. Nothing is pushed;
- every server passes bootstrap's host checks (see [Bootstrap](#4-bootstrap)).
  It SSHes in to check, and changes nothing there.

It exits non-zero when a check fails.

## 4. Bootstrap

```sh
clusteraid cluster bootstrap
```

Before it creates anything, bootstrap SSHes into every server and checks it.
It reports every problem on every server at once:

- the OS isn't Ubuntu, or a different release or architecture than `cloud.byoh.os`;
- cgroup v1;
- the running kernel's modules are gone from `/lib/modules` (see
  [Troubleshooting](troubleshooting.md#its-modules-are-gone-from-libmodules));
- a Kubernetes node already runs there without the BYOH agent;
- `privateAddress` isn't one of the server's addresses;
- no `curl`, or the bundle registry can't be reached;
- something already answers on the control plane virtual IP (not checked once
  a server runs a node, from an earlier run);
- two servers share a host name.

A server whose node is Ready with stale kernel modules only gets a warning.

Then it runs the usual bootstrap (see
[Architecture](../architecture/architecture.md#bootstrap-step-by-step)): it
starts the K3D management cluster, pushes the cluster's configuration to
kubeaid-config through a pull request, installs the BYOH agent on every
server, waits for Cluster API to build the cluster, and pivots.

On GitHub, clusteraid logs in with a device code, then opens and merges the
pull request itself. Elsewhere, or when GitHub won't merge it (a required
review, for example), it shows a link: merge the pull request there, then press
ENTER. Use a merge commit if you can. A squash or rebase merge works too:
clusteraid then compares the files its commit changed, which fails if someone
changed them on the default branch since.

After the pivot every agent is pointed at the new cluster, and the cluster
manages itself. You can then delete the management cluster:

```sh
clusteraid cluster delete management
```

### Keeping Cluster API on your machine

```sh
clusteraid cluster bootstrap --skip-clusterctl-move
```

This skips the pivot. Cluster API stays in the K3D management cluster, and the
agents on the servers keep talking to it. Your machine then has to stay up and
reachable from the servers for as long as the cluster exists: without it, no
node can be replaced, added or removed.

## 5. Check the cluster

Bootstrap prints the kubeconfig path at the end. By default it is
`~/.config/clusteraid/<cluster>/kubeconfigs/main.yaml`.

```sh
clusteraid cluster status
```

It shows the nodes and whether they're `Ready`, the Argo CD apps and whether
they're `Synced` and `Healthy`, the cert-manager certificates and when they
expire, and the kubeconfig path. It exits non-zero only when it can't reach the
cluster.

For the Cluster API side, use kubectl with that kubeconfig (with
`--skip-clusterctl-move`, the management cluster's,
`~/.config/clusteraid/<cluster>/kubeconfigs/management/host.yaml`):

```sh
export KUBECONFIG=~/.config/clusteraid/<cluster>/kubeconfigs/main.yaml
kubectl -n capi-cluster get machines,byohosts
```

Every Machine should be `Running`.

If a server doesn't register, its agent log is
`/var/log/pf9/byoh/byoh-agent.log`. More cases are in
[BYOH provisioning](../architecture/byoh-provisioning.md#troubleshooting).

### Storage

BYOH clusters get the OpenEBS LocalPV provisioner with the StorageClass
`openebs-hostpath`. It isn't the default, so name it in your
PersistentVolumeClaims (`storageClassName: openebs-hostpath`). Volumes are
directories under `/var/openebs/local` on one server: a Pod that uses one can
only run there, and there's no copy elsewhere.

## Adding and removing servers

Edit the hosts in `general.yaml`. For a new server, also add its SSH host key to
`cloud.byoh.ssh.knownHosts`, because clusteraid refuses a server it doesn't know.
`ssh-keyscan <address>` prints the line, and
[Troubleshooting](troubleshooting.md#the-ssh-host-key-of--isnt-in-knownhosts)
shows how to compare it with the server's own. Then run:

```sh
clusteraid cluster sync
```

It lists the servers it will add and remove and asks once (`--yes` skips that
question). New servers get the agent and join their pool. A removed server's
node is deleted, the server is reset, and the agent is purged. `cluster sync`
also removes node groups you took out, and applies `kubelet` changes. A
`kubelet` change replaces every node, one at a time, because BYOH reinstalls a
server to change its kubelet. The details are in
[BYOH provisioning](../architecture/byoh-provisioning.md#adding-and-removing-hosts-kubelet-tuning).

## Upgrading

Set `cluster.k8sVersion` to a newer version Platform9 has a bundle for, then:

```sh
clusteraid config check
clusteraid cluster upgrade
```

BYOH replaces every node: it resets the server and installs the new version on
it, one server at a time. The control plane goes first, then each node group,
and the command waits for each.

A control plane with fewer than 3 nodes needs a spare server: list one more
host under `controlPlane.hosts` than `controlPlane.replicas`. `cluster upgrade`
refuses to start without it. See [Upgrading cloud clusters](../operations/upgrade-cloud.md).

## Deleting the cluster

```sh
clusteraid cluster delete main
```

This needs the K3D management cluster. If you deleted it, create it again
first with `clusteraid devenv create`. clusteraid points the agents back at
it, deletes the cluster, and BYOH resets every server. The agent stays
installed so the servers can be reused. To take a server out for good, run
`dpkg --purge pf9-byohost-agent` on it.

`cluster recover` can't rebuild a BYOH cluster. It can restore the databases of
a running one, with `--kind restore-in-place`.
