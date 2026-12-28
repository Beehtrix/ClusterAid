# Copyright 2026 Obmondo
# SPDX-License-Identifier: Apache-2.0

# What `cluster recover --kind control-plane` runs on the control-plane nodes: one of the functions
# below per SSH command, with the variables they need set above this text. Each can run again after
# it stopped halfway. Nothing here deletes an etcd data directory that etcd ever ran on.

set -euo pipefail
umask 077
export PATH=$PATH:/usr/local/sbin:/usr/local/bin

WORK=/var/lib/clusteraid/etcd-restore
OFF=$WORK/manifests
MANIFESTS=/etc/kubernetes/manifests
PKI=/etc/kubernetes/pki
PODS="etcd kube-apiserver kube-controller-manager kube-scheduler"
CRI=unix:///run/containerd/containerd.sock
ETCD_CLIENT="https://127.0.0.1:2379"
export ETCDCTL_ENDPOINTS=$ETCD_CLIENT ETCDCTL_CACERT=$PKI/etcd/ca.crt
export ETCDCTL_CERT=$PKI/etcd/healthcheck-client.crt ETCDCTL_KEY=$PKI/etcd/healthcheck-client.key

fail() {
  echo "$*" >&2
  exit 1
}

# health says yes, no or unknown to "does etcd have quorum, as this node sees it?". etcd answers
# /health only after a read that needs quorum. What isn't clearly a no is unknown.
health() {
  local answer code=0
  answer=$(curl --silent --max-time 6 --cacert "$ETCDCTL_CACERT" --cert "$ETCDCTL_CERT" --key "$ETCDCTL_KEY" \
    "$ETCD_CLIENT/health") || code=$?
  case "$code:$answer" in
  0:*'"health":"true"'*) echo yes ;;
  0:*'"health":"false"'* | 7:* | 28:*) echo no ;;
  *) echo "unknown (curl exit $code)" ;;
  esac
}

# steady_health gives a member that's electing a leader the time to finish.
steady_health() {
  local answer
  for _ in 1 2 3; do
    answer=$(health)
    [ "$answer" = no ] || break
    sleep 4
  done
  echo "$answer"
}

# inspect only reads.
inspect() {
  local file missing="" manifest=""
  for file in ca.crt ca.key sa.key etcd/ca.crt etcd/ca.key etcd/peer.key etcd/server.key etcd/healthcheck-client.key; do
    [ -s "$PKI/$file" ] || missing="$missing $file"
  done
  for file in "$WORK/etcd.yaml.before" "$OFF/etcd.yaml" "$MANIFESTS/etcd.yaml"; do
    [ ! -s "$file" ] || manifest=$file
  done
  echo "missing=$missing"
  [ -z "$manifest" ] || echo "manifest=$(base64 -w0 <"$manifest")"
  [ ! -s "$WORK/plan.json" ] || echo "plan=$(base64 -w0 <"$WORK/plan.json")"
  [ ! -e "$WORK/restored" ] || echo "restored=yes"
  [ ! -e "$WORK/back" ] || echo "back=yes"
  [ -n "$missing" ] || echo "quorum=$(steady_health)"
}

# receive writes standard input to $FILE under the work folder, whole or not at all.
receive() {
  mkdir -p "$(dirname "$WORK/$FILE")"
  cat >"$WORK/$FILE.part"
  mv -f "$WORK/$FILE.part" "$WORK/$FILE"
}

# take_from_image copies the programs $2... out of the image $1. containerd 2.3 remembers a mount's
# folder after the unmount and refuses to use it again, so each mount gets a new one.
take_from_image() {
  local image=$1 mounted program folder found
  shift
  mkdir -p "$WORK/bin"
  mounted=$(mktemp -d "$WORK/image.XXXXXX")
  ctr -n k8s.io images mount "$image" "$mounted" >/dev/null 2>&1 || {
    ctr -n k8s.io images pull "$image" >/dev/null
    ctr -n k8s.io images mount "$image" "$mounted" >/dev/null
  }
  for program in "$@"; do
    found=""
    for folder in "" /usr/local/bin /usr/bin /bin; do
      [ ! -f "$mounted$folder/$program" ] || found=$mounted$folder/$program
    done
    [ -z "$found" ] || install -m 0700 "$found" "$WORK/bin/$program"
  done
  ctr -n k8s.io images unmount --rm "$mounted" >/dev/null
  rmdir "$mounted"
  for program in "$@"; do
    [ -x "$WORK/bin/$program" ] || fail "the image $image has no $program"
  done
}

get_tools() {
  take_from_image "$ETCDBRCTL_IMAGE" etcdbrctl
  take_from_image "$ETCD_IMAGE" etcdctl etcdutl
}

# clear_snapshots deletes the snapshot's copy on this node. It holds every Secret of the cluster.
clear_snapshots() {
  rm -rf "$WORK/snapshots" "$WORK/unpacked" "$WORK/tmp"
}

# forget_earlier_run is for a run that starts from the snapshot again. A .restored directory never
# had an etcd running on it.
forget_earlier_run() {
  rm -rf "$DATA_DIR".restored-*
  rm -f "$WORK/plan.json" "$WORK/restored" "$WORK/back"
  clear_snapshots
}

# build makes the new data directory next to the old one, which it doesn't touch. etcdbrctl puts
# the deltas on top of the full snapshot. etcdutl then raises the revision: a watcher that saw
# later revisions than the snapshot's would otherwise wait for them, and go on with stale data.
build() {
  [ ! -d "$RESTORED_DIR" ] || return 0
  rm -rf "$WORK/unpacked" "$WORK/tmp" "$RESTORED_DIR.part"
  # etcdbrctl looks for a local store under $HOME.
  HOME=$WORK "$WORK/bin/etcdbrctl" restore --storage-provider=Local --store-container=snapshots --store-prefix=etcd \
    --data-dir="$WORK/unpacked" --restoration-temp-snapshots-dir="$WORK/tmp" \
    --name="$NAME" --initial-cluster="$NAME=$PEER_URL" --initial-advertise-peer-urls="$PEER_URL" >"$WORK/build.log" 2>&1 ||
    fail "etcdbrctl couldn't restore the snapshot: $(tail -n 3 "$WORK/build.log")"
  # It exits 0 when it finds no snapshot, too.
  [ -s "$WORK/unpacked/member/snap/db" ] || fail "etcdbrctl restored nothing: $(tail -n 3 "$WORK/build.log")"
  "$WORK/bin/etcdutl" snapshot restore "$WORK/unpacked/member/snap/db" --skip-hash-check \
    --name="$NAME" --initial-cluster="$NAME=$PEER_URL" --initial-advertise-peer-urls="$PEER_URL" \
    --initial-cluster-token="$TOKEN" --data-dir="$RESTORED_DIR.part" \
    --bump-revision="$BUMP" --mark-compacted >>"$WORK/build.log" 2>&1 ||
    fail "etcdutl couldn't raise the revision: $(tail -n 3 "$WORK/build.log")"
  rm -rf "$WORK/unpacked" "$WORK/tmp"
  mv "$RESTORED_DIR.part" "$RESTORED_DIR"
}

running() {
  local pod
  for pod in $PODS; do
    crictl --runtime-endpoint "$CRI" ps --quiet --name "^$pod\$" --label io.kubernetes.pod.namespace=kube-system || return 1
  done
}

# stop_control_plane takes the static pods' manifests away, so the kubelet stops them, and waits
# until none runs.
stop_control_plane() {
  local pod left attempt
  mkdir -p "$OFF"
  [ ! -s "$MANIFESTS/etcd.yaml" ] || cp -p "$MANIFESTS/etcd.yaml" "$WORK/etcd.yaml.before"
  for pod in $PODS; do
    [ ! -f "$MANIFESTS/$pod.yaml" ] || mv -f "$MANIFESTS/$pod.yaml" "$OFF/$pod.yaml"
  done
  for attempt in $(seq 1 60); do
    left=$(running) || fail "couldn't list the running containers"
    [ -n "$left" ] || return 0
    # A kubelet that doesn't run stops nothing.
    # shellcheck disable=SC2086
    [ "$attempt" -lt 30 ] || crictl --runtime-endpoint "$CRI" stop $left >/dev/null 2>&1 || true
    sleep 2
  done
  fail "etcd or the API server still runs"
}

# swap_in puts the restored data directory in the old one's place, and keeps the old one. From here
# on, a later run carries on instead of starting from the snapshot again.
swap_in() {
  [ -d "$RESTORED_DIR" ] || fail "the restored data directory $RESTORED_DIR isn't there"
  if [ -d "$DATA_DIR" ]; then
    [ ! -e "$ASIDE_DIR" ] || fail "$ASIDE_DIR is there already"
    mv "$DATA_DIR" "$ASIDE_DIR"
  fi
  mv "$RESTORED_DIR" "$DATA_DIR"
  touch "$WORK/restored"
}

# move_aside makes room for a member that starts empty, and keeps its old data.
move_aside() {
  [ ! -e "$ASIDE_DIR" ] || return 0
  if [ -d "$DATA_DIR" ]; then
    mv "$DATA_DIR" "$ASIDE_DIR"
  fi
  mkdir -p "$ASIDE_DIR"
}

start() {
  systemctl is-active --quiet kubelet || systemctl start kubelet
  [ ! -f "$OFF/$1.yaml" ] || mv -f "$OFF/$1.yaml" "$MANIFESTS/$1.yaml"
}

wait_for_quorum() {
  for _ in $(seq 1 90); do
    [ "$(health)" != yes ] || return 0
    sleep 2
  done
  fail "etcd doesn't answer: see crictl ps -a and crictl logs on this node"
}

# start_restored starts the restored member. Keys that came from delta snapshots lost their lease,
# so the addresses of API servers that are gone would stay in the kubernetes Service. Each running
# API server writes its own again.
start_restored() {
  start etcd
  wait_for_quorum
  "$WORK/bin/etcdctl" del --prefix /registry/masterleases/ >/dev/null
}

members() {
  "$WORK/bin/etcdctl" member list --write-out=json
}

# A learner doesn't count for quorum, so a node that fails to join can't stop the restored etcd.
add_learner() {
  "$WORK/bin/etcdctl" member add "$NAME" --learner --peer-urls="$PEER_URL" >/dev/null
}

promote() {
  local problem=""
  for _ in $(seq 1 90); do
    problem=$("$WORK/bin/etcdctl" member promote "$MEMBER" 2>&1 >/dev/null) && return 0
    sleep 2
  done
  fail "$problem"
}

# start_joining starts etcd with the manifest from standard input.
start_joining() {
  mkdir -p "$OFF"
  cat >"$WORK/etcd.yaml.part"
  if [ -f "$OFF/etcd.yaml" ]; then
    mv -f "$WORK/etcd.yaml.part" "$OFF/etcd.yaml"
  fi
  rm -f "$WORK/etcd.yaml.part"
  start etcd
}

start_api_server() {
  local pod port
  for pod in $PODS; do
    start "$pod"
  done
  port=$(sed -n 's/.*--secure-port=\([0-9]*\).*/\1/p' "$MANIFESTS/kube-apiserver.yaml")
  for _ in $(seq 1 90); do
    if [ "$(curl --silent --insecure --max-time 5 --cert "$PKI/apiserver-kubelet-client.crt" \
      --key "$PKI/apiserver-kubelet-client.key" "https://127.0.0.1:${port:-6443}/readyz")" = ok ]; then
      touch "$WORK/back"
      return 0
    fi
    sleep 2
  done
  fail "the API server doesn't get ready: see crictl ps -a and crictl logs on this node"
}

# finish deletes what the restore put on this node, the snapshot's copy with every Secret in it
# first. The old data directory stays.
finish() {
  local mounted
  forget_earlier_run
  rm -rf "$WORK/bin"
  for mounted in "$WORK"/image.*; do
    [ ! -d "$mounted" ] || ctr -n k8s.io images unmount --rm "$mounted" >/dev/null 2>&1 || true
    [ ! -d "$mounted" ] || rmdir "$mounted" 2>/dev/null || true
  done
  rm -f "$WORK/etcd.yaml.before" "$WORK/build.log"
}

# old_data lists the data directories the restores on this node moved aside.
old_data() {
  local dir
  for dir in "$DATA_DIR".before-restore-*; do
    [ ! -d "$dir/member" ] || echo "$dir"
  done
}
