# Recover the control plane

Use this when etcd lost its quorum, but the workers and their disks are fine:

```bash
clusteraid cluster recover --kind control-plane
```

It restores etcd from a snapshot of KubeAid's `etcd-backup` chart. Everything in Kubernetes goes back to the time of the snapshot. Disks, and the databases on them, stay as they are.

## What it needs

- A cluster on Hetzner: cloud, bare metal or hybrid. For self-managed clusters on AWS and Azure, follow the [chart's steps](https://github.com/Obmondo/KubeAid/blob/master/argocd-helm-charts/etcd-backup/README.md).
- One control-plane node whose disk survived, and SSH to it as root. The cluster's CA is on that disk. If every control-plane disk is gone, use `--kind disaster-recovery`.
- Keys that can read the bucket with the snapshots. They're used in this run only.
- A terminal: you pick the snapshot and type the cluster's name.

It refuses while etcd still has quorum. Replace the broken node instead.

## What it does

1. Checks every control-plane node over SSH. One that runs but doesn't answer has to be powered off first.
2. Asks for the snapshot, newest first, and the node to restore on. Nothing changes until you type the cluster's name. The plan shows the SSH host key of each server, because the snapshot holds the cluster's secrets. To compare one, open the server's console in Hetzner and run `cat /etc/ssh/ssh_host_*_key.pub | ssh-keygen -lf -`.
3. Builds the restored data next to the old data, so a snapshot that doesn't restore is found out before anything stops.
4. Stops etcd and the API server on every control-plane node, and only then puts the restored data in place. The old data moves to `/var/lib/etcd.before-restore-<time>`.
5. Starts etcd on the first node. The other nodes join it empty and copy its data.
6. Starts the API servers.

If it stops halfway, run the same command again: it carries on, or starts again from the snapshots if the restored data wasn't in place yet.

## Afterwards

- Keep a lost control-plane server off. Started with its old disk, it could bring the old cluster back.
- Look for servers and disks made after the snapshot. The cluster doesn't know them any more.
- Delete the `/var/lib/etcd.before-restore-*` folders once all is well. They hold every Secret.
