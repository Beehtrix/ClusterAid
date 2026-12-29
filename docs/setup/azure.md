# Set up a cluster on Azure

This guide takes you from an Azure subscription to a running KubeAid cluster.
It covers both control plane choices:

| Choice | `cloud.azure.aks` | Who runs the control plane | Workers |
|---|---|---|---|
| Self-managed | `false` (default) | You: kubeadm on Azure VMs, created by Cluster API | VM machine deployments on Canonical Ubuntu images |
| AKS | `true` | Azure | AKS agent pools, with Azure's node images and autoscaler |

For what happens under the hood, see [How clusteraid works](../architecture/architecture.md).
Every flag used below is listed in the [CLI reference](../reference/cli-reference.md).

## Contents

1. [Before you start](#before-you-start)
2. [What gets created in your subscription](#what-gets-created-in-your-subscription)
3. [Generate the config](#generate-the-config)
4. [Check the config](#check-the-config)
5. [Bootstrap](#bootstrap)
6. [Check the result](#check-the-result)
7. [Disaster recovery](#disaster-recovery)
8. [Upgrade](#upgrade)
9. [Delete the cluster](#delete-the-cluster)

## Before you start

You need:

- clusteraid, installed as in the [README](../../README.md#installation).
- Docker, running. Bootstrap starts a temporary K3D management cluster in it.
- A Git repository for `kubeaid-config`. On GitHub, `config generate` can
  create it with you and adds its deploy keys. Elsewhere, create it empty
  first. See [Git and SSH keys](git-ssh-keys.md).
- An Azure subscription, its tenant ID and subscription ID:

  ```sh
  az account show --query tenantId -o tsv
  az account show --query id -o tsv
  ```

- A service principal for clusteraid. `config generate` suggests:

  ```sh
  az ad sp create-for-rbac --role Contributor --scopes /subscriptions/<subscription-id>
  ```

  The `appId` it prints is the client ID and the `password` is the client
  secret. Both go into `secrets.yaml`. The secret expires after one year. To
  renew it, run this, put the new `password` in `secrets.yaml` and run
  `clusteraid cluster bootstrap` again:

  ```sh
  az ad sp credential reset --id <client-id> --append
  ```

For a self-managed cluster you also need:

- An RSA key pair to sign the cluster's ServiceAccount tokens, for Workload
  Identity:

  ```sh
  ssh-keygen -t rsa -b 4096 -f ~/.ssh/azure-oidc-issuer -N ""
  ```

- An RSA SSH public key for the VMs, the only type `config generate` takes for
  them. If your Argo CD deploy key is RSA, its public half is used and you
  aren't asked. The keys `config generate` creates are ed25519.

### Service principal permissions

On a self-managed cluster, Crossplane creates role assignments with the
service principal's credentials: Storage Blob Data Owner on the new storage
account for the service principal itself, and Contributor on the subscription for the `capi`
managed identity. Azure only lets a principal create role assignments when it
has Owner or User Access Administrator, which Contributor alone doesn't give.
Grant the service principal one of those on the subscription as well.

On AKS, Crossplane doesn't run, so these role assignments aren't made.

> [!IMPORTANT]
> Use a tenant without another self-managed KubeAid cluster. KubeAid gives the
> role assignments fixed IDs, and Azure wants those to be unique in the whole
> tenant, so a second subscription isn't enough. Before you build a cluster
> again, remove the role assignments the old one left behind, see
> [Delete the cluster](#delete-the-cluster).

AKS clusters need one preview feature registered on the subscription first,
because KubeAid's AKS control plane sets the kube-proxy configuration through
it:

```sh
az feature register --namespace Microsoft.ContainerService \
  --name KubeProxyConfigurationPreview
az feature show --namespace Microsoft.ContainerService \
  --name KubeProxyConfigurationPreview --query properties.state -o tsv
```

This takes a few minutes. Repeat the second command until it prints
`Registered`, then run:

```sh
az provider register --namespace Microsoft.ContainerService
```

### Where the credentials end up

| Shape | Secrets stored in the cluster as Sealed Secrets |
|---|---|
| Self-managed | The client ID and secret, for Crossplane. Cluster API's Azure provider (CAPZ) doesn't use them: it signs in as the `capi` managed identity through Workload Identity |
| AKS | The client secret, which CAPZ uses to sign in as the service principal |

## What gets created in your subscription

Everything lives in a resource group named after the cluster.

| Created by | What | Shape |
|---|---|---|
| Crossplane | The resource group `<cluster>` | Self-managed |
| Crossplane | A storage account (Standard, LRS) with a public `oidc-provider` blob container | Self-managed |
| clusteraid | The OIDC discovery document and JWKS in that container, so Azure AD can check the cluster's ServiceAccount tokens | Self-managed |
| Crossplane | The user-assigned managed identity `capi`, its Contributor role on the subscription, and federated credentials for CAPZ and Azure Service Operator | Self-managed |
| CAPZ | The virtual network, load balancer and VMs | Self-managed |
| CAPZ | An Azure Bastion host (Standard tier) with its own public IP, billed by the hour. No config field turns it off | Self-managed |
| CAPZ | The resource group `<cluster>`, the AKS cluster and its agent pools | AKS |

Crossplane runs on the K3D management cluster first and creates these before
the cluster itself.

## Generate the config

```sh
clusteraid config generate
```

It asks, in this order:

| Question | Notes |
|---|---|
| Cluster name | Lowercase letters, digits and `-`: the name becomes a DNS label. With `--configs-directory`, it's asked after the cloud provider |
| Cloud provider | Pick `azure` |
| Control plane | Self-managed (Azure VMs, kubeadm) or AKS |
| Region (location) | AKS only. The credentials below are asked at this point too, because clusteraid asks Azure which versions AKS has in that region |
| K8s version profile | See [Kubernetes version support](../reference/kubernetes-version-support.md) |
| Is this cluster joining a NetBird mesh? | No, unless you run a NetBird VPN cluster |
| Tenant ID, Subscription ID, Client ID, Client Secret | From the commands above |
| Enable high availability for the control plane? | Self-managed only. Yes gives 3 control plane nodes, no gives 1 |
| Workload-identity OIDC signing key (RSA private key file) | Self-managed only. Its `.pub` must sit next to it |
| AAD service principal object ID | Self-managed only, and only when clusteraid can't look it up through Microsoft Graph. Get it with `az ad sp show --id <client-id> --query id -o tsv` |
| Enable risk exposure monitoring? Enable runtime detection (Tetragon)? | Optional security apps |
| Git host for kubeaid-config, repository, deploy keys | See [Add the deploy keys](#add-the-deploy-keys) |
| VM SSH public key file (RSA) | Self-managed only, and only when the Argo CD deploy key isn't RSA |
| Looks good? | A summary of your answers |
| Do you want Obmondo support? | Optional |
| Bootstrap the cluster now? | After the files are written, unless a key is left to add by hand. Starts on Later |

Backups aren't asked about on Azure. Set them in `general.yaml`, see
[Disaster recovery](#disaster-recovery).

The storage account name is made from the cluster name: its lowercase letters
and digits plus `sa`, cut to 24 characters. Storage account names are unique
across all of Azure, so change `cloud.azure.storageAccount` if the name is
taken.

Some values aren't asked for and get defaults. Change them in `general.yaml`
before you bootstrap:

| Field | Default |
|---|---|
| `cloud.azure.location` | `westeurope`. AKS asks for it |
| `cloud.azure.controlPlane.vmSize` | `Standard_B2s` |
| `cloud.azure.controlPlane.diskSizeGB` | `128` (must be over 100) |
| `cloud.azure.nodeGroups[].vmSize` | `Standard_F4s_v2` |
| `cloud.azure.nodeGroups[].minSize` / `maxSize` | `3` / `6` |

### Add the deploy keys

On GitHub, `config generate` logs in as the clusteraid GitHub App. It shows a
short code: enter it at `github.com/login/device`. Pick or create the
repository, then "Create new keys and add them for me". After the review it
adds both keys to the repository: the Argo CD key read-only, the push key with
write access.

The login lasts only for that run. "Bootstrap now" at the end reuses it;
bootstrap run later asks for a new code.

On GitLab, Gitea or another server, or with `git.disableGitHubApp: true` in
`general.yaml`, `config generate` prints the two public keys at the end. Add
them to the repository as deploy keys yourself, the Argo CD key read-only and
the push key with write access. See [Git and SSH keys](git-ssh-keys.md).

### Example: self-managed

The `cloud` part of `general.yaml`. The `git`, `forkURLs` and `cluster`
sections are the same for every provider.

```yaml
cloud:
  azure:
    tenantID: 11111111-1111-1111-1111-111111111111
    subscriptionID: 22222222-2222-2222-2222-222222222222
    location: westeurope
    storageAccount: acmeprodsa
    aadApplication:
      principalID: 44444444-4444-4444-4444-444444444444
    workloadIdentity:
      openIDProviderSSHKeyPair:
        privateKeyFilePath: /home/ops/.ssh/azure-oidc-issuer
        publicKeyFilePath: /home/ops/.ssh/azure-oidc-issuer.pub
    sshPublicKey: "ssh-rsa AAAA... ops@acme"
    canonicalUbuntuImage:
      offer: ubuntu-26_04-lts
      sku: server
    controlPlane:
      loadBalancerType: Public
      diskSizeGB: 128
      vmSize: Standard_B2s
      replicas: 3
    nodeGroups:
      - name: default
        labels:
          node-role.kubernetes.io/default: ""
          node.cluster.x-k8s.io/nodegroup: default
        minSize: 3
        maxSize: 6
        cpu: 4
        memory: 8
        vmSize: Standard_F4s_v2
        diskSizeGB: 128
```

`cpu` and `memory` tell the cluster autoscaler what one node of the group
offers, so it can scale a group up from zero. clusteraid replaces them with
the VM size's values from Azure each time it reads the config.

And `secrets.yaml`:

```yaml
azure:
  clientID: "33333333-3333-3333-3333-333333333333"
  clientSecret: "<password from az ad sp create-for-rbac>"
```

### Example: AKS

```yaml
cloud:
  azure:
    tenantID: 11111111-1111-1111-1111-111111111111
    subscriptionID: 22222222-2222-2222-2222-222222222222
    location: westeurope
    aks: true
    nodeGroups:
      - name: default
        labels:
          node.cluster.x-k8s.io/nodegroup: default
        minSize: 3
        maxSize: 6
        cpu: 4
        memory: 8
        vmSize: Standard_F4s_v2
        diskSizeGB: 128
```

With `aks: true`, validation refuses `controlPlane`, `sshPublicKey`,
`canonicalUbuntuImage`, `storageAccount`, `workloadIdentity`,
`aadApplication` and `cloud.disasterRecovery`. AKS nodes have no SSH key. To get
a shell on one, start a debug pod and switch to the node's file system:

```sh
kubectl debug node/<node> -it --image=mcr.microsoft.com/azurelinux/busybox:1.36
chroot /host
```

Delete the `node-debugger-...` pod when you're done.

Node groups become agent pools. The first one is the System pool, and AKS's
own autoscaler scales each pool between `minSize` and `maxSize`. Each name
must be 1 to 12 lowercase letters and digits, starting with a letter. AKS
reserves the `kubernetes.io/` label prefix, so leave the `node-role` label
out.

Azure runs the cloud controller, disk drivers and snapshot controller on AKS,
so clusteraid installs none of them.

### Storage

AKS brings its own StorageClasses. The default one creates Azure Standard SSD
disks.

Self-managed clusters get the Azure Disk CSI driver. Add a StorageClass after
bootstrap, before you run anything that needs a PersistentVolumeClaim. Save this
as `storage-class.yaml`:

```yaml
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: managed-csi
  annotations:
    storageclass.kubernetes.io/is-default-class: "true"
provisioner: disk.csi.azure.com
parameters:
  skuName: StandardSSD_LRS
volumeBindingMode: WaitForFirstConsumer
allowVolumeExpansion: true
```

```sh
kubectl apply -f storage-class.yaml
```

## Check the config

```sh
clusteraid config check
```

This runs the checks bootstrap runs first, without creating anything:

- `general.yaml` and `secrets.yaml` parse and pass validation, with
  bootstrap's rules, and the Kubernetes version is supported.
- Azure knows the VM size of every node group, which it asks with the service
  principal.
- Docker is reachable and can run the K3D cluster.
- Argo CD's deploy key can read kubeaid-config. It warns if that key can push
  too.
- The push key, or your SSH agent, can push to kubeaid-config. Nothing is
  pushed.

It lists every result and exits non-zero if any check fails.

## Bootstrap

```sh
clusteraid cluster bootstrap
```

What happens, in order:

1. Access to kubeaid-config is checked again.
2. The K3D management cluster starts in Docker, with Sealed Secrets. The
   cluster's configuration is pushed to kubeaid-config through a pull request
   (see below), then Argo CD is installed.
3. Self-managed only: Crossplane is installed in K3D and creates the resource
   group, storage account and `capi` identity. clusteraid uploads the OIDC
   documents, reads back the identity's client ID, and pushes the updated
   configuration through a second pull request.
4. Argo CD in K3D syncs CAPZ and `capi-cluster`, and CAPZ creates the cluster.
   On AKS, clusteraid installs Cilium with Helm once the control plane is
   up, because the cluster is created without a network plugin.
5. Sealed Secrets and Argo CD are set up on the new cluster, with the same
   Sealed Secrets keys as K3D. On a self-managed cluster, Crossplane is
   installed there too.
6. The pivot: `clusterctl move` moves the Cluster API objects into the new
   cluster, which manages itself from then on.
7. Every Argo CD app is synced.

### Merging the pull request

Bootstrap pushes the branch `kubeaid-<folder>-setup`, where `<folder>` is the
cluster's folder under `k8s/`, and waits for it to reach the default branch. It
may do this more than once in a run. A rerun uses the same branch and its open
pull request.

- On GitHub, it opens the pull request and merges it through the GitHub App
  login, with a merge commit, or a squash merge when the repository allows no
  merge commits.
- When it can't, for example when the branch needs a review, and on GitLab,
  Gitea or another server, it prints a link. Merge the pull request with a
  merge commit, then press ENTER. The CLI checks that its commit is on the
  default branch, and asks again if it isn't.

A squash or rebase merge puts new commits on the default branch. The CLI then
compares the files its commit changed instead, which fails if someone changed
them on the default branch since.

With `--skip-pr-workflow`, bootstrap pushes straight to the default branch and
doesn't wait.

## Check the result

The kubeconfig is at `~/.config/clusteraid/<cluster>/kubeconfigs/main.yaml`,
and bootstrap prints the `export KUBECONFIG=...` line at the end.

```sh
clusteraid cluster status
```

It shows the nodes and whether they're Ready, the Argo CD apps and whether
they're Synced and Healthy (problems first), the cert-manager certificates
and when they expire, and the kubeconfig path. Add `-o json` for JSON.

The K3D cluster isn't needed after the pivot. Delete it with:

```sh
clusteraid cluster delete management
```

## Disaster recovery

Self-managed clusters only. Add a `cloud.disasterRecovery` block to
`general.yaml`:

```yaml
cloud:
  disasterRecovery:
    veleroBackups:
      bucketName: velero-backups
    sealedSecretsBackups:
      bucketName: sealed-secrets-backups
```

Keep these two names: KubeAid's Crossplane composition always creates the
blob containers as `velero-backups` and `sealed-secrets-backups`, while Velero
and the Sealed Secrets backup job use the names from `general.yaml`.

With it, Crossplane also creates the backup storage, bootstrap installs
Velero, and it takes the first backups before it finishes.

To back up the data in your volumes, Velero takes disk snapshots and needs a
`VolumeSnapshotClass` for them. Save this as `velero-snapshot-class.yaml` after
bootstrap:

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata:
  name: velero-snapshots
  labels:
    velero.io/csi-volumesnapshot-class: "true"
driver: disk.csi.azure.com
deletionPolicy: Retain
```

```sh
kubectl apply -f velero-snapshot-class.yaml
```

`clusteraid cluster recover` rebuilds a cluster from them; see
[Rebuild a cluster from its backups](../operations/rebuild-a-cluster.md). AKS
clusters support neither yet.

## Upgrade

> [!IMPORTANT]
> Upgrading a self-managed Azure cluster needs a clusteraid release newer than
> `v0.35.0`.

See [Upgrade a cloud cluster](../operations/upgrade-cloud.md). `cluster
upgrade` refuses AKS clusters: you change `global.kubernetes.version` in
`k8s/<cluster>/argocd-apps/values-capi-cluster.yaml`, merge it and sync the
`capi-cluster` app, as in [EKS and AKS](../operations/upgrade-cloud.md#eks-and-aks).
CAPZ then upgrades the AKS control plane and rolls the agent pools.

## Delete the cluster

```sh
clusteraid cluster delete main
```

It asks before it deletes anything. If the cluster was pivoted, it first moves
the Cluster API objects back into K3D, so K3D has to exist: run
`clusteraid devenv create` first if you deleted it. It then deletes the
`Cluster` object and waits while CAPZ removes the VMs, load balancer,
Bastion host and network, or the AKS cluster. Afterwards it offers to delete the kubeconfig and
the K3D cluster. Use `--yes` to skip the questions.

clusteraid doesn't delete what Crossplane created. Check what's left with:

```sh
az group show --name <cluster>
az resource list --resource-group <cluster> -o table
```

and delete the resource group yourself when it holds nothing you need. The
`capi` identity's Contributor role, and with disaster recovery the `velero`
identity's Storage Blob Data Owner role, are assigned on the subscription,
outside the resource group. Remove them too, or the next self-managed cluster in
this tenant fails on them:

```sh
az role assignment list --scope /subscriptions/<subscription-id> -o table
az role assignment delete --ids <role-assignment-id>
```

Find the ID with `-o json` instead of `-o table`.
