# Set up a cluster on AWS

This guide takes you from an AWS account to a running KubeAid cluster. It
covers both control plane choices:

| Choice | `cloud.aws.eks` | Who runs the control plane | Workers |
|---|---|---|---|
| Self-managed | `false` (default) | You: kubeadm on EC2, created by Cluster API | EC2 machine deployments, on AMIs you build |
| EKS | `true` | AWS | EC2 machine deployments on EKS Amazon Linux 2023 AMIs that Cluster API picks |

For what happens under the hood, see [How clusteraid works](../architecture/architecture.md).
Every flag used below is listed in the [CLI reference](../reference/cli-reference.md).

## Contents

1. [Before you start](#before-you-start)
2. [What gets created in your account](#what-gets-created-in-your-account)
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
- An AWS account and credentials for it.
- An EC2 key pair in the region you'll use, see [EC2 key pair](#ec2-key-pair).
- For a self-managed cluster, two AMIs with Kubernetes in them, see
  [Machine images](#machine-images).

### AWS credentials

Use a profile, and give it the region you'll build the cluster in:

```ini
# ~/.aws/config
[profile acme-prod]
region = eu-west-1
```

```yaml
# secrets.yaml
aws:
  profile: acme-prod
```

`config generate` lists the profiles it finds in `~/.aws` and writes the one
you pick to `secrets.yaml`. Without `aws.profile`, clusteraid uses the AWS
SDK's default chain: `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`, then
`AWS_PROFILE`, then the `[default]` profile.

clusteraid's own AWS calls go to the profile's region or `AWS_REGION`, not to
`cloud.aws.region`. Keep the two the same. With neither set, `config check`
and bootstrap stop with `Missing Region`.

If you put `accessKeyID` and `secretAccessKey` in `secrets.yaml`, or type them
into `config generate`, export them too. clusteraid looks up your instance
types before it reads those keys:

```sh
export AWS_ACCESS_KEY_ID=<access key ID>
export AWS_SECRET_ACCESS_KEY=<secret access key>
export AWS_SESSION_TOKEN=<session token>   # only for temporary credentials
export AWS_REGION=eu-west-1
```

The credentials have to be able to create a CloudFormation stack with IAM
roles and policies in it, and everything Cluster API's AWS provider (CAPA)
creates afterwards: VPC, subnets, NAT gateways, load balancers, EC2 instances
and, for EKS, the EKS control plane. In practice that means an administrator
of the account. CAPA's
[prerequisites page](https://cluster-api-aws.sigs.k8s.io/topics/using-clusterawsadm-to-fulfill-prerequisites)
describes the IAM side.

The credentials also go into the cluster, as a Sealed Secret that CAPA reads:

- On a self-managed cluster they're only used until the pivot. Bootstrap then
  clears them and CAPA switches to the IAM instance profile of the control
  plane nodes.
- On EKS they stay. There are no control plane nodes for CAPA to borrow a
  role from, so CAPA keeps using the stored credentials. Credentials that
  expire, such as SSO session tokens, will stop CAPA from managing the
  cluster once they do.

### EC2 key pair

On a self-managed cluster the key pair can have any name: `config generate`
asks for it. On EKS it has to be called `default`, because Cluster API uses
that name for the bastion host and the workers. Upload your public key under
the name you need:

```sh
export AWS_PROFILE=acme-prod   # not needed if you exported the keys above
aws ec2 import-key-pair --region eu-west-1 --key-name default \
  --public-key-material fileb://~/.ssh/id_ed25519.pub
```

### Machine images

Skip this for EKS. The machines of a self-managed cluster start from an AMI
that already has containerd, kubeadm and kubelet in it, at exactly the version
in `cluster.k8sVersion`, and the AWS CLI. A plain Ubuntu AMI has none of these.
Build your AMIs with the Kubernetes
[image-builder](https://image-builder.sigs.k8s.io/capi/providers/aws), in the
same shell, so that it finds your AWS credentials:

```sh
git clone https://github.com/kubernetes-sigs/image-builder
cd image-builder/images/capi
make deps-ami

cat > k8s.json <<EOF
{
  "kubernetes_semver": "v1.36.5",
  "kubernetes_series": "v1.36",
  "kubernetes_deb_version": "1.36.5-1.1",
  "aws_region": "eu-west-1",
  "ami_regions": "eu-west-1",
  "ami_groups": "",
  "snapshot_groups": ""
}
EOF

PACKER_VAR_FILES=k8s.json make build-ami-ubuntu-2404-arm64   # t4g control plane
PACKER_VAR_FILES=k8s.json make build-ami-ubuntu-2404         # c6i workers
```

Each build prints its AMI ID at the end. The two empty `groups` values keep the
AMIs private to your account. Build new ones for every Kubernetes upgrade.

## What gets created in your account

| Created by | What | Left behind by `cluster delete main` |
|---|---|---|
| clusteraid (`clusterawsadm bootstrap iam create-cloudformation-stack`) | The CloudFormation stack `cluster-api-provider-aws-sigs-k8s-io`, holding the IAM roles, policies and instance profiles CAPA and the nodes use, the EKS roles included | Yes |
| CAPA | A VPC (`10.14.0.0/22`) over up to three availability zones, with subnets, an internet gateway, security groups and one NAT gateway with an Elastic IP per zone, plus a bastion host | No |
| CAPA, self-managed | A network load balancer for the API server, EC2 control plane and worker instances | No |
| CAPA, EKS | The EKS control plane, EC2 worker instances | No |
| clusteraid, only with `cloud.disasterRecovery` | Two S3 buckets, and an IAM role and policy named `velero-<cluster>` and another pair named `sealed-secrets-backuper-<cluster>` | Yes |

The stack is created once per account and reused by every cluster, so
clusteraid never deletes it. It lives in the region of the first cluster, and
its IAM roles have fixed names. Keep all clusters of an account in one region,
and use another account for another region.

With the defaults you pay for three `t4g.medium` control plane nodes (EKS bills
its control plane instead), three `c6i.xlarge` workers, the bastion host, the
load balancer and up to three NAT gateways. A new AWS account may have too low
a vCPU or Elastic IP quota for that; check Service Quotas first.

## Generate the config

```sh
clusteraid config generate
```

It asks, in this order:

| Question | Notes |
|---|---|
| Cluster name | Lowercase letters, digits and `-`: the name becomes a DNS label. With `--configs-directory`, it's asked after the cloud provider |
| Cloud provider | Pick `aws` |
| Control plane | Self-managed (EC2, kubeadm) or EKS |
| Region | EKS only. The credentials below are asked at this point too, because clusteraid asks AWS which versions EKS has in that region |
| K8s version profile | See [Kubernetes version support](../reference/kubernetes-version-support.md) |
| Is this cluster joining a NetBird mesh? | No, unless you run a NetBird VPN cluster |
| AWS profile to use for this cluster | Only when `~/.aws` has more than one. Pick "Enter credentials manually" to type keys instead |
| Access Key ID, Secret Access Key, Session Token | Only when `~/.aws` has no profile, or you picked "Enter credentials manually" |
| Enable high availability for the control plane? | Self-managed only. Yes gives 3 control plane nodes, no gives 1 |
| EC2 key pair name | Self-managed only. An existing key pair in the region |
| Ubuntu 26.04 AMI IDs | Self-managed only, and only when the lookup below fails. Enter the AMIs you built |
| Enable risk exposure monitoring? Enable runtime detection (Tetragon)? | Optional security apps |
| Git host for kubeaid-config, repository, deploy keys | See [Add the deploy keys](#add-the-deploy-keys) |
| Looks good? | A summary of your answers |
| Do you want Obmondo support? | Optional |
| Bootstrap the cluster now? | After the files are written, unless a key is left to add by hand. Starts on Later |

Backups aren't asked about on AWS. Set them in `general.yaml`, see
[Disaster recovery](#disaster-recovery).

For a self-managed cluster, clusteraid looks up the newest plain Ubuntu 26.04
AMIs and writes them to `general.yaml`, one for the control plane and one for
the workers, because each has its own CPU architecture. Answer Later to the last
question, and replace both `ami.id` values with the
[AMIs you built](#machine-images) before you bootstrap.

Some values aren't asked for and get defaults. Change them in `general.yaml`
before you bootstrap:

| Field | Default |
|---|---|
| `cloud.aws.region` | `eu-west-1`. EKS asks for it |
| `cloud.aws.controlPlane.instanceType` | `t4g.medium` (ARM) |
| `cloud.aws.nodeGroups[].instanceType` | `c6i.xlarge` (x86) |
| `cloud.aws.nodeGroups[].minSize` / `maxSize` | `3` / `6` |

An AMI ID only exists in one region. If you change the region, build the AMIs
there, and change the region of your profile or `AWS_REGION` too. If you change
an instance type to a different architecture (ARM `t4g`, `m7g`, ... or x86), use
an AMI of that architecture.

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
  aws:
    region: eu-west-1
    sshKeyName: acme-prod
    controlPlane:
      loadBalancerScheme: internet-facing
      replicas: 3
      instanceType: t4g.medium
      ami:
        id: ami-0123456789abcdef0   # arm64, matches t4g
    nodeGroups:
      - name: default
        labels:
          node-role.kubernetes.io/default: ""
          node.cluster.x-k8s.io/nodegroup: default
        minSize: 3
        maxSize: 6
        cpu: 4
        memory: 8
        instanceType: c6i.xlarge
        rootVolumeSize: 35
        sshKeyName: acme-prod
        ami:
          id: ami-0fedcba9876543210   # amd64, matches c6i
```

`cpu` and `memory` tell the cluster autoscaler what one node of the group
offers, so it can scale a group up from zero. clusteraid replaces them with
the instance type's values from AWS each time it reads the config.

### Example: EKS

```yaml
cloud:
  aws:
    region: eu-west-1
    eks: true
    nodeGroups:
      - name: default
        labels:
          node-role.kubernetes.io/default: ""
          node.cluster.x-k8s.io/nodegroup: default
        minSize: 3
        maxSize: 6
        cpu: 4
        memory: 8
        instanceType: c6i.xlarge
        rootVolumeSize: 35
```

With `eks: true`, validation refuses `controlPlane`, `sshKeyName`, and an
`ami` or `sshKeyName` on a node group. EKS nodes get the
[`default` key pair](#ec2-key-pair), and SSM Session Manager works on them too.
At least one node group is required, because an EKS cluster has no control plane
nodes to run workloads on.

### Storage

EKS clusters get the AWS EBS CSI driver with `gp3` as the default StorageClass.
The driver uses the nodes' IAM role, and the CloudFormation stack doesn't give
that role access to EBS. Attach the policy once per account, after the first
bootstrap has created the stack. Until then volumes stay `Pending`:

```sh
aws iam attach-role-policy \
  --role-name nodes.cluster-api-provider-aws.sigs.k8s.io \
  --policy-arn arn:aws:iam::aws:policy/service-role/AmazonEBSCSIDriverPolicy
```

Self-managed clusters get no storage driver and no StorageClass. Add one, such
as KubeAid's `aws-ebs-csi-driver` chart, before you run anything that needs a
PersistentVolumeClaim.

## Check the config

```sh
clusteraid config check
```

This runs the checks bootstrap runs first, without creating anything:

- `general.yaml` and `secrets.yaml` parse and pass validation, with
  bootstrap's rules, and the Kubernetes version is supported.
- AWS knows the instance type of every node group. This needs working
  credentials and a region, see [AWS credentials](#aws-credentials).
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
2. The CloudFormation stack is created, or updated if it exists.
3. The K3D management cluster starts in Docker, with Sealed Secrets.
4. The cluster's configuration is pushed to a new branch in kubeaid-config,
   and bootstrap waits for it to be merged (see below).
5. Argo CD and CAPA are installed in K3D, Argo CD syncs `capi-cluster`, and
   CAPA creates the VPC, load balancer and instances. On EKS, clusteraid
   installs Cilium with Helm once the control plane is up, because EKS's own
   network plugin is turned off.
6. Sealed Secrets and Argo CD are set up on the new cluster, with the same
   Sealed Secrets keys as K3D.
7. On a self-managed cluster, the stored AWS credentials are cleared and CAPA
   restarts, using the control plane's instance profile from now on.
8. The pivot: `clusterctl move` moves the Cluster API objects into the new
   cluster, which manages itself from then on.
9. Every Argo CD app is synced.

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

Backups are off unless `general.yaml` has a `cloud.disasterRecovery` block
with two bucket names:

```yaml
cloud:
  disasterRecovery:
    veleroBackups:
      bucketName: acme-prod-velero
    sealedSecretsBackups:
      bucketName: acme-prod-sealed-secrets
      region: eu-west-1   # same as cloud.aws.region
```

With it, bootstrap creates the S3 buckets and IAM roles listed above, and
installs Velero and kube2iam. kube2iam gives Velero its IAM role, so no AWS
keys are stored for it. Bootstrap takes the first backups before it finishes.

The Sealed Secrets key backup needs its own access key. Without one in
`secrets.yaml` the backup is off, and `cluster recover` can't rebuild the
cluster:

```yaml
disasterRecovery:
  sealedSecretsBackups:
    accessKeyID: <access key ID>
    secretAccessKey: <secret access key>
```

Use the keys of an IAM user that can list, read and write that bucket and nothing
else.

To back up the data in your volumes, Velero takes EBS snapshots and needs a
`VolumeSnapshotClass` for them. Save this in kubeaid-config as
`k8s/<cluster>/k8s-configs/velero-snapshot-class.yaml` and merge it:

```yaml
apiVersion: snapshot.storage.k8s.io/v1
kind: VolumeSnapshotClass
metadata:
  name: velero-snapshots
  labels:
    velero.io/csi-volumesnapshot-class: "true"
driver: ebs.csi.aws.com
deletionPolicy: Retain
```

Then sync the `k8s-configs` app in Argo CD.

`clusteraid cluster recover` rebuilds a cluster from those backups, EKS clusters
included. See [Rebuild a cluster from its backups](../operations/rebuild-a-cluster.md).

## Upgrade

> [!IMPORTANT]
> Upgrading a self-managed AWS cluster needs a clusteraid release newer than
> `v0.35.0`.

See [Upgrade a cloud cluster](../operations/upgrade-cloud.md). `cluster
upgrade` refuses EKS clusters: you change `global.kubernetes.version` in
`k8s/<cluster>/argocd-apps/values-capi-cluster.yaml`, merge it and sync the
`capi-cluster` app, as in [EKS and AKS](../operations/upgrade-cloud.md#eks-and-aks).
CAPA then upgrades the EKS control plane and rolls the node groups.

## Delete the cluster

```sh
clusteraid cluster delete main
```

It asks before it deletes anything. If the cluster was pivoted, it first moves
the Cluster API objects back into K3D, so K3D has to exist: run
`clusteraid devenv create` first if you deleted it. It then deletes the
`Cluster` object and waits while CAPA removes the instances, load balancer and
VPC. Afterwards it offers to delete the kubeconfig and the K3D cluster. Use
`--yes` to skip the questions.

It doesn't delete the CloudFormation stack, the S3 buckets or the disaster
recovery IAM roles and policies. Delete those in the AWS console if no other
cluster uses them. Nothing deletes the EBS volumes behind your
PersistentVolumeClaims either: delete the claims before the cluster, or the
volumes in the console afterwards.
