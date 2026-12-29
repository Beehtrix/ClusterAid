# Recovery drill

`clusteraid cluster recover --kind drill` builds a throwaway copy of a cluster beside the live one, restores its
databases there from their backups, reports which came back, and then offers to delete the copy. The live cluster
keeps running and isn't changed.

It works for Hetzner cloud (hcloud) clusters on KubeAid 42.1.0 or newer. It needs Docker on your machine, and a
terminal to ask its questions on.

It restores every Postgres that a rebuild can: Keycloak's and NetBird's, and each app's whose chart takes
kubeaid-addons' restore settings. The other databases are listed as not tested, each with why.

It doesn't run on AWS or Azure yet. On AWS, the copy's servers would have the live cluster's IAM role, which can write
to its backups. On Azure, making the copy would take away the live cluster's access to Azure.

## Databases only, or the apps too

The drill asks whether to start the apps in the copy too. "Databases only" is the default. For the apps it needs:

- A DNS zone that isn't the live cluster's, on Cloudflare under exactly that name. `keycloak.example.com` answers as
  `keycloak.<the copy's zone>`. The drill refuses a live zone, and any zone above or below one.
- A Cloudflare API token for that zone only, with Zone Read and DNS Edit. The drill refuses a live token, and one that
  can see a live zone.

It then renders the live apps and moves their names to the new zone. If a live name, a live bucket or a live token is
still in anything the copy would run, it stops before it creates a server, and says where.

- Only the IPv4 address you run the drill from can open the apps. If it changes, they stop answering.
- The apps' outgoing traffic is blocked, so they send no mail and call no other service. The databases can read their
  backup buckets.
- An app isn't started when it needs cluster-wide rights, kinds of its own, the node's network, files or ports, or a
  database that isn't restored. NetBird is one of them. The plan names each, with why.
- An app's own disks start empty, and its chart's hooks don't run.
- Names stored inside a database don't change, like Keycloak's redirect URLs, so a login can still go to a live name.
- Let's Encrypt signs the certificates. It allows only a few for the same names each week.
- Deleting the drill leaves its DNS records in the copy's zone. Remove them on Cloudflare.

## What the copy is

| | |
|---|---|
| Servers | One control plane and one worker, a load balancer, a network and a disk for each database, all in the live cluster's Hetzner project and all with the drill's own name. Hetzner bills them until the drill is deleted |
| Git | Its own folder and its own branch in `kubeaid-config`. The branch is never merged |
| On your machine | A K3D cluster `mgmt-<drill>` and the folder `drills/<drill>` in the cluster's folder |
| Left out | All backups and alerts. With databases only, also every app, DNS and certificates |

Before it asks anything, the drill checks that the backed-up keys open every SealedSecret in `kubeaid-config`, and that
no log files are missing from the database backups. A real recovery starts with the same checks.

A database that "came back" is one whose Postgres started from the backup. The drill doesn't check the rows: look at
them before you delete it.

## What the copy can reach

- It holds the live Hetzner API token. The copy's servers are made in the live project, and Hetzner tokens cover a
  whole project.
- Its Kubernetes API is on the internet, behind login, and the copy holds the live data. Delete the drill when
  you're done with it.
- It holds keys to each bucket it restores from. The drill asks for keys that can only read it. Without such keys it
  uses the live ones, which can also write, once you type the live cluster's name. If the live keys can't read an app's
  bucket and you have no others, its database is listed and the drill goes on.
- It holds Argo CD's deploy keys, for `kubeaid-config` and for a private KubeAid fork. The drill refuses to start
  when one of them can push. See [Git and SSH keys](../setup/git-ssh-keys.md).

## Deleting it

The drill asks at the end, and also when it fails or you press Ctrl+C. If you keep it, run the same command again on
the same machine: it finds the drill and asks again. It deletes only what carries the drill's name.
