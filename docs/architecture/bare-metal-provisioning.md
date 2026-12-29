# Bare-metal provisioning

How Hetzner bare-metal nodes get their OS and disk layout. The last
section is a possible improvement; everything before it is how clusteraid
works today.

## Overview

Provisioning runs in two tools across three phases. clusteraid prepares
the servers and picks the OS disks, CAPH (the Cluster API provider for
Hetzner) installs the OS, and the node creates its ZFS pool and Ceph
partitions on first boot.

```mermaid
flowchart LR
  subgraph pre ["1. clusteraid, before CAPH"]
    direction TB
    rescue["Boot servers into rescue"] --> scan["Scan disks,<br/>build the storage plan"]
    scan --> approve["You approve the layout"]
  end

  subgraph caph ["2. CAPH, in the rescue system"]
    direction TB
    install["Run installimage"]:::cli --> os["EFI, /boot and LVM vg0,<br/>RAID-1 on the OS disks"]
  end

  subgraph node ["3. Node, during cloud-init"]
    direction TB
    exec["kubeaid-storagectl<br/>recomputes the plan"] --> storage["ZFS pool and<br/>Ceph partitions"]:::good
  end

  pre -->|"OS disk<br/>WWNs"| caph
  caph -->|"first boot"| node

  classDef cli fill:#eef2ff,stroke:#6366f1,stroke-width:2px,color:#1e1b4b
  classDef good fill:#f0fdf4,stroke:#16a34a,stroke-width:2px,color:#052e16
  classDef default fill:#ffffff,stroke:#94a3b8,color:#0f172a
  classDef group fill:transparent,stroke:#94a3b8
  class pre,caph,node group
```

The storage plan clusteraid builds in the prerequisite phase is mostly
informational. Only the OS disk selection reaches CAPH, through
`rootDeviceHints`. The node recomputes its own ZFS and Ceph plan when
`kubeaid-storagectl` runs.

## OS install

CAPH installs the OS on bare-metal nodes, not clusteraid.

clusteraid renders these values for the capi-cluster chart:

```yaml
bareMetal:
  wipeDisks: <bool>
  installImage:
    imagePath: <Ubuntu image>
    vg0:
      size: <GB>
      rootVolumeSize: <GB>
```

The chart turns that into a `HetznerBareMetalMachineTemplate`. Its
`installImage` block is a normal installimage config: an EFI partition, a
`/boot` partition, an LVM group `vg0` of `vg0.size` GB with a root volume
of `rootVolumeSize` GB, software RAID-1 across the OS disks, and a
post-install script. CAPH boots each host into the Hetzner rescue system
and runs installimage there. If `wipeDisks` is set, it wipes every disk on
the host first.

`vg0` is not the whole disk. installimage only creates the EFI, `/boot` and
`vg0` partitions, so the rest of the disk is left unpartitioned. OS
upgrades reuse this path: `cluster upgrade` points `installImage` at the
image set in `general.yaml`.

> [!WARNING]
> `wipeDisks` and OS upgrades can lose data. An OS upgrade re-images through
> the same installimage path, and with `wipeDisks: true` that secure-erases
> every disk on each node, including the Ceph OSD partitions and the ZFS
> pool. `wipeDisks` defaults to `false`. Set it to `true` only for a first
> install on recycled disks (stale Ceph bluestore data can otherwise block
> OSD provisioning), and set it back to `false` before any OS upgrade.

## Storage (ZFS and Ceph)

The ZFS and Ceph layout is not part of `installImage`. It happens on the
node, after the OS is up.

A `preKubeadmCommand` in the chart (`KubeadmConfig` for node groups,
`KubeadmControlPlane` for the control plane) downloads the
`kubeaid-storagectl` binary from clusteraid's GitHub releases and runs
`kubeaid-storagectl plan execute`. That splits the leftover disk space
into the ZFS pool, named `primary`, and the Ceph partition. It runs during
cloud-init, before containerd is installed, so containerd's data lands on
ZFS.

The storagectl version is pinned by `global.kubeaidStoragectl.version`.
clusteraid sets it to `kubeaidStoragectl.version` from `general.yaml` when
that's set, and to its own release version otherwise; dev builds leave it
empty and the chart falls back to `latest`.

## The storage plan

clusteraid builds a storage plan during the prerequisite phase, but it is
mostly informational. The plan stays in memory and is never written to
`general.yaml`; only the ZFS pool sizes you approved are written back there,
as `zfs.size` on each node group and the control plane. clusteraid uses the
plan for the approval box it shows you, and to label node groups (`disk:
nvme` when the ZFS pool is on NVMe). Every host in a node group must put its
ZFS pool on the same disk types, or the run stops. The ZFS and Ceph
allocations never reach CAPH; the node recomputes its own plan when
`kubeaid-storagectl` runs.

The one part of the plan that does reach CAPH is the OS disk selection.
clusteraid writes the OS disks' WWNs into each `HetznerBareMetalHost`'s
`rootDeviceHints`, so CAPH builds the OS RAID on the right disks.

## How disks are allocated

clusteraid and `kubeaid-storagectl` use the same rules
([`pkg/storageplanner`](../../pkg/storageplanner)):

| Use | Disks | Size |
|---|---|---|
| OS, RAID-1 | Two, the fastest first: NVMe, then SSD, then HDD | `installImage.vg0.size`, 80 GB by default |
| ZFS pool `primary`, a mirror | Two, the fastest first. With a NIC of 5 Gbit/s or more it's the slowest first, which leaves the fast disks to Ceph | `zfs.size`, 220 GB by default |
| Ceph OSD | Every disk with at least 50 GB left | What's left |

The OS and ZFS can share the same two disks. A server with fewer than two
suitable disks stops the run with a list of the disks it found. SATA and NVMe
disks count, and any spinning disk; an SSD on another transport, such as SAS or
USB, is ignored.

Every disk that counts is repartitioned. A ZFS pool already named `primary` is
imported and kept, not created again.

Rook Ceph itself is only installed with three or more bare-metal workers, and
only uses the partitions on `sda`, `sdb`, `nvme0n1` and `nvme1n1`. With
fewer, the Ceph partitions stay unused and a `bare-metal` cluster has no
StorageClass until you add a storage driver.

## clusteraid's prerequisite phase

For bare metal, `ProvisionPrerequisiteInfrastructure` does these things:

1. Registers the SSH key with Hetzner Robot.
2. `BootAllHBMSIntoRescue`: skips each server that already answers SSH.
   For the others it arms the Hetzner rescue system (with the Robot SSH key,
   so clusteraid can log in with the key), hardware-resets the host so it
   boots into rescue, and waits for it to come up.
3. `GenerateStoragePlans`: logs in to each server over SSH, scans its disks,
   builds the storage plan, and shows you the approval box.
4. Labels the node groups.
5. Creates the vSwitch, connects it to the HCloud network in hybrid mode,
   and attaches every bare-metal server to it.

## Why rescue, not a full install

Step 2 only needs the server to answer SSH so step 3 can run `lsblk`. The
Hetzner rescue system does that in 1-2 minutes: a hardware reset into a
ramdisk Debian with `lsblk` already present. It replaces an earlier 8-15
minute Ubuntu install whose only purpose was reachability; CAPH reinstalls
the OS afterwards anyway. Rescue is armed for the next boot only, so the
reset is required.

The scan is read-only: `lsblk` reads disk sizes, WWNs and disk type, so it
doesn't matter whether clusteraid logged in to rescue or to an installed
OS. `GenerateStoragePlans` does the same thing either way, and CAPH still
does the real install afterwards.

The skip check, `isHBMSReachable`, doesn't know which cluster a server
belongs to. A server still running another cluster's OS answers SSH and is
skipped, so the scan runs against whatever is on it. That is harmless,
since `lsblk` reports the disks correctly either way and CAPH reinstalls the
OS anyway.

## Recovering from a `CheckDisk failed` permanent error

CAPH runs a SMART check against every drive listed in
`rootDeviceHints.raid.wwn` before installimage. If any drive reports a
SMART warning, current or historical, the host is marked
`provisioningState: image-installing` with `errorType: permanent error`
and CAPH stops reconciling it. The event looks like:

```text
CheckDisk failed (permanent error): CheckDisk for [0x...] failed:
  0x... (/dev/sda): Please note the following marginal Attributes:
  0x... (/dev/sda): 190 Airflow_Temperature_Cel ... In_the_past 32
```

Look at the `WHEN_FAILED` column:

| Value | Meaning |
|---|---|
| `FAILING_NOW` | The drive is failing now. Don't ignore it: open a Hetzner Robot ticket and have the disk swapped first. |
| `In_the_past` | The drive crossed the threshold once and has since recovered. Safe to ignore on a worker with stateless workloads; think harder on control plane nodes, which hold etcd data. |
| empty or `-` | Informational; no threshold was ever crossed. |

To unblock a host whose only warning is historical, set both annotations
in one call:

```bash
kubectl -n capi-cluster annotate hetznerbaremetalhost <serverID> \
  capi.syself.com/ignore-check-disk=true \
  capi.syself.com/permanent-error- \
  --overwrite
```

- `ignore-check-disk=true` tells CAPH to skip the SMART check on the next
  reconcile.
- `permanent-error-` (the trailing `-` removes the annotation) clears the
  marker CAPH set when it gave up. While it's there, CAPH doesn't reconcile
  the host at all and never reads the `ignore-check-disk` annotation.

Within about 30 seconds the host leaves `permanent-error` and CAPH tries
installimage again.

After Hetzner swaps the disk, remove the ignore annotation so future SMART
problems show up:

```bash
kubectl -n capi-cluster annotate hetznerbaremetalhost <serverID> \
  capi.syself.com/ignore-check-disk- --overwrite
```

Nothing in `general.yaml` or clusteraid's rendering changes either way.
These annotations live only in CAPH's objects, so a clusteraid re-run
doesn't overwrite them.

## Possible improvement

The rescue scan already removed the throwaway install. It still scans each
host over SSH, which needs the rescue boot and reset.

A bigger change would skip scanning: CAPH inspects each
`HetznerBareMetalHost` and lists its disks under `HardwareDetails`, so
clusteraid could read that instead of booting rescue and running `lsblk`.
But `HardwareDetails` is only filled in after the host is registered and
CAPH has run, so clusteraid would have to create the
`HetznerBareMetalHost` objects before building the storage plan, which
reorders the bootstrap. The rescue scan needs none of that, which is why it
came first.
