# Upgrading a bare-metal (KubeOne) cluster

This covers Kubernetes upgrades for clusters built with the generic
`bare-metal` provider. `general.yaml` holds the target version, and clusteraid
runs its built-in KubeOne; there are no flags to pass and no `kubeone` binary
to run yourself. For clusters built with Cluster API (AWS, Azure, Hetzner,
BYOH), see [Upgrading Cluster API clusters](upgrade-cloud.md).

The provider supports Kubernetes v1.35 and v1.36, with KubeOne v1.14. It is
deprecated and KubeOne stays on v1.14, so that range won't move.

## Steps

1. Set the new Kubernetes version in the cluster's `general.yaml`:

   ```yaml
   cluster:
     name: demo
     k8sVersion: v1.35.2
   ```

   Go up one minor version at a time: kubeadm, and so KubeOne, can't skip a
   minor version. Patch upgrades within a minor version work too.

2. Run the upgrade:

   ```sh
   clusteraid cluster upgrade
   ```

   The provider comes from `general.yaml`, so there's no `bare-metal`
   subcommand or version flag. The run:

   1. Reads the current version from the cluster: the lowest kubelet version
      across the nodes, or the rendered KubeOne manifest in kubeaid-config when
      the cluster can't be reached. It refuses a downgrade, a skipped minor
      version, and NotReady nodes.
   2. Renders `kubeone/kubeone-cluster.yaml` from `general.yaml` again and
      pushes it to kubeaid-config through a pull request. On GitHub the
      clusteraid app opens and merges it; elsewhere you open it, merge it
      (with a merge commit if you can) and press ENTER. `--skip-pr-workflow`
      pushes straight to the default branch.
   3. Checks every host over SSH, as described in
      [Host checks](#host-checks).
   4. Runs `kubeone apply`, which upgrades the control plane and then the
      static workers, one node at a time (drain, upgrade, uncordon).
   5. Waits until every node is Ready at the new kubelet version.

3. To go up more than one minor version, repeat: set the next minor version,
   run the upgrade, and so on until you reach the target.

## Everything in `general.yaml` is applied

The manifest is rendered from the whole of `general.yaml`, so any other
pending change (a host added to a node group, a new SSH port) goes into the
same `kubeone apply`. Keep unrelated edits out of an upgrade if you don't want
that.

## Changes without a new version: `cluster sync`

For changes that don't change the Kubernetes version, such as the bundled Helm
releases (Cilium, for example), addons or a new host in a node group, run:

```sh
clusteraid cluster sync
```

Sync shows what it will do and asks once. Until you answer yes it
changes nothing, not even a pull request. `--yes` (`-y`) skips that question
for unattended runs; the disruptive steps below still ask on their own.

1. It checks the cluster already runs `cluster.k8sVersion`, and refuses if a
   version change is pending: run `cluster upgrade` for that. It also refuses
   while a node is NotReady.
2. It renders and pushes the KubeOne manifest, with the same pull request flow
   (`--skip-pr-workflow` works here too).
3. It runs the [host checks](#host-checks).
4. It runs a plain `kubeone apply`, which reconciles Helm releases and addons,
   joins newly added static workers, renews certificates that are about to
   expire and relabels nodes. It never cordons or drains a node already on the
   right version, so sync doesn't disrupt workloads and can be run again at
   any time.

Kubelet settings (`cloud.bare-metal.kubelet`) need more, because KubeOne only
rewrites kubelet flags while it upgrades a node. Sync connects to every host
over SSH, compares `/var/lib/kubelet/kubeadm-flags.env` with `general.yaml`,
and if they differ shows the change (`--max-pods : 300 → 250`) and asks. On
yes, the apply runs with `--force-upgrade`, and KubeOne cordons, drains and
restarts one node at a time (the single-node check below applies here too). On
no, or with no terminal to ask on (CI), the kubelet changes stay pending and
the plain apply still runs.

## Host checks

Before `kubeone apply`, upgrade and sync connect to every host over SSH and
stop when:

- the host's SSH host key isn't in `cloud.bare-metal.ssh.knownHosts`, or has
  changed. A `general.yaml` from `v0.35.0` or older has no such lines, and a new
  host needs one too. The message prints the line to add, and
  [Troubleshooting](../setup/troubleshooting.md#the-ssh-host-key-of--isnt-in-knownhosts)
  shows how to compare it with the server's own.
- a control-plane host has `/etc/kubernetes/admin.conf` but no
  kube-apiserver listening on port 6443, left by a `kubeadm init` that died
  partway. The message gives the commands to clean it: `kubeadm reset -f`, then
  removing `/etc/kubernetes` and `/var/lib/etcd`.
- `apt-get check` fails, left by an interrupted package install. The message
  gives the `dpkg --configure -a` and `apt --fix-broken install` commands.
- the running kernel's modules are gone from `/lib/modules`, most likely
  because a kernel update replaced them without a reboot, and the CNI can't
  load the network modules it needs. A host whose node isn't Ready stops the
  run. A Ready node only gets a warning to reboot when you can, since it keeps
  the modules it has loaded. An upgrade also stops when no Ready node has a
  kernel with its modules, as on a single-node cluster, because restarting the
  network could take the cluster down. Reboot the host, then run again.

## If a run fails

Run `clusteraid cluster upgrade` again. It picks up where it stopped:

- If the manifest was pushed but the apply failed, kubeaid-config is ahead of
  the cluster. The new run finds the manifest unchanged and goes straight to
  `kubeone apply`, which upgrades the remaining nodes.
- The current version is the lowest kubelet version, so a half-upgraded
  cluster still counts as one minor version below the target.
- On a single-node cluster, check your PodDisruptionBudgets first. See
  [Single-node clusters](#single-node-clusters).

## Single-node clusters

KubeOne drains each node during the upgrade. On a single-node cluster an
evicted pod has nowhere to go, so any PodDisruptionBudget that selects running
pods blocks the drain, even with `maxUnavailable: 1`: the first eviction uses
up the budget, the replacement pod stays Pending on the cordoned node, and
every further eviction is refused.

`cluster upgrade`, and `cluster sync` when you said yes to a kubelet change,
check for this. With exactly one node, the run lists every PDB that selects
pods and asks before it changes anything. On yes, it removes the PDBs, keeps
them removed while the drain runs (Argo CD's self-heal would otherwise put
them back within seconds), and restores them afterwards: Argo CD's own sync
brings back the PDBs it manages, and the run creates the rest again. On no, or
with no terminal to ask on, the upgrade stops and prints the
`kubectl delete pdb` commands to run before you try again.

> [!CAUTION]
> The PDBs that Argo CD doesn't manage only come back when the apply succeeds.
> If it fails or you interrupt it, they stay deleted, and the next run doesn't
> know about them. Save them before you start:
>
> ```sh
> kubectl get pdb -A -o yaml > pdbs.yaml
> ```

## Before and after

- Clusters on v1.33 or older: KubeOne v1.14 can't manage them. Upgrade once by
  hand to v1.34 with a KubeOne v1.13 binary, then use `clusteraid cluster
  upgrade` from there.
- containerd: KubeOne v1.14 moves each node to containerd 2.x while it
  upgrades it. Nothing to do, but expect it in the list of changed packages.
- Afterwards, `kubectl get nodes` should show every node Ready at the new
  version, and `clusteraid cluster status` shows whether the Argo CD apps are
  synced and healthy.
