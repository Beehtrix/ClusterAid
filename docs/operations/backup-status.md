# `backup status`

`clusteraid backup status` reports the health of CNPG (PostgreSQL) and Velero
(volume) backups, as the in-cluster
[backup-exporter](https://github.com/Obmondo/backup-exporter) sees them. It
only reads: nothing changes on the cluster or in Git. For nodes, Argo CD apps
and certificates, use `clusteraid cluster status` instead.

## Usage

```sh
clusteraid backup status          # report for people
clusteraid backup status -o json  # the exporter's response, unchanged
```

- It uses your current kubeconfig, like kubectl. If `kubectl get svc -n
  obmondo` works, so does this.
- It finds the exporter by itself, looking first in `obmondo`, where
  kubeaid-agent installs it, and then in every namespace. There's nothing to
  configure, and `general.yaml` isn't read.
- It reaches the exporter through a port-forward, the same way
  `kubectl port-forward` does, so it also works through NetBird's
  clusterProxy. You need the rights `kubectl port-forward` needs in the
  exporter's namespace.
- It exits `0` whenever it can report, however unhealthy the backups are. A
  non-zero exit means it couldn't fetch the report.

## Output

```
collected 2h 57m ago: cnpg | velero

Operator errors:
  cnpg: s3_list_failed

NAMESPACE    RESOURCE       TYPE           STREAM    METHOD            LATEST AGE   STATUS
demo         demo-pgsql     cnpg_cluster   logical   CronJob           none         collector_error (cronjob_not_found)
demo         demo-pgsql     cnpg_cluster   wal       Barman            4h 9m        healthy
demo         demo-uploads   pvc            volume    PodVolumeBackup   14h 57m      healthy
monitoring   obs-postgres   cnpg_cluster   logical   cronjob           3d 2h        exceeds_rpo
monitoring   prom-data      pvc            volume    CSISnapshot       14h 57m      healthy
4 resources: 2 healthy, 1 exceeds_rpo, 1 collector_error
```

| Part | Meaning |
|---|---|
| `collected ... ago` | How long ago the exporter last looked. One age when the collectors agree, one per collector when they don't (`collected: velero 5m ago \| cnpg never`) |
| `Operator errors` | Failures that belong to no single resource, such as Velero not being able to list its bucket. Treat the rows below them with less trust |
| Rows | One per backup stream, sorted by namespace, then resource. A CNPG cluster has a `logical` row and a `wal` row |
| `STREAM`, `METHOD` | What is backed up, and what takes the backup. `METHOD` is where to look when a row fails: `CronJob` for CNPG's logical dump, `Barman` for its WAL archive (the barman-cloud plugin in the Cluster resource), Velero's `PodVolumeBackup` or `CSISnapshot`. The `METHOD` column is left out when no row has one |
| `LATEST AGE` | Age of the newest backup, `none` when there is none, `-` when the exporter published nothing to measure |
| `STATUS` | `healthy`, `exceeds_rpo`, `no_backup`, `collector_error` (reason in brackets) or `unknown` |
| Summary line | Counts resources, not rows. A resource whose streams disagree counts once, under its worst status |

Every row has its namespace, so `clusteraid backup status | grep -v healthy`
gives whole lines.

## When it can't report

| Situation | What you see |
|---|---|
| backup-exporter not installed | "no backup-exporter service found ... is kubeaid-agent's kubeaid-backup-exporter enabled?" |
| Its pod isn't Running and Ready | "no ready pod behind service `<namespace>/<name>`" |
| Two exporters, neither in `obmondo` | Every `namespace/name` found, rather than a guess at which to use |
| The connection never comes up | A timeout after 15s, naming the pod |
