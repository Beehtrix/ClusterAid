// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// etcdRestorePlan says what's restored where. It's kept on the restore node until the run is done.
type etcdRestorePlan struct {
	// ID names this restore's data directories, and makes its etcd a cluster of its own.
	ID      string    `json:"id"`
	Cluster string    `json:"cluster"`
	Node    string    `json:"node"`
	At      time.Time `json:"at"`
	// Bump is added to the snapshot's revision, so etcd starts past every revision a client saw
	// before. It's the time of the restore in milliseconds: another restore of the same snapshot
	// has to end up past this one's revisions too.
	Bump int64 `json:"bump"`
}

// variables are what etcd_restore.sh's functions need to know about a node.
func (p etcdRestorePlan) variables(member *etcdMember, etcdbrctlImage string) map[string]string {
	return map[string]string{
		"NAME": member.name, "PEER_URL": member.peerURL, "DATA_DIR": member.dataDir,
		"RESTORED_DIR": member.dataDir + ".restored-" + p.ID, "ASIDE_DIR": member.dataDir + ".before-restore-" + p.ID,
		"TOKEN": "restore-" + p.ID, "BUMP": strconv.FormatInt(p.Bump, 10),
		"ETCD_IMAGE": member.image, "ETCDBRCTL_IMAGE": etcdbrctlImage,
	}
}

// etcdRestore brings etcd back on one node, and has the others join it.
type etcdRestore struct {
	plan etcdRestorePlan
	// first is the node etcd is restored on, and others are the rest that can be used again.
	first  *controlPlaneNode
	others []*controlPlaneNode

	// The snapshot, unless an earlier run restored it already.
	point   etcdRestorePoint
	backups etcdBackups
	client  awsServices.S3API

	// startsChanging is called before the first change to the control plane.
	startsChanging func()

	// problems says why a node didn't come back.
	problems map[*controlPlaneNode]error
	// addressProblem is why the API's address may not lead to a node that works.
	addressProblem error
}

// etcdStage is how far a restore got, for the report when it stops.
type etcdStage int

const (
	etcdUntouched etcdStage = iota
	etcdStopped
	etcdSwapped
	etcdRestored
)

func (r *etcdRestore) nodes() []*controlPlaneNode {
	return append([]*controlPlaneNode{r.first}, r.others...)
}

func (r *etcdRestore) on(node *controlPlaneNode, function string) (string, error) {
	output, err := node.shell.run(function, r.plan.variables(node.etcd, r.backups.Image), nil)
	if err != nil {
		return "", fmt.Errorf("%s: %w", node.name, err)
	}
	return output, nil
}

// restoreSnapshot builds the restored data next to the old, stops every member, and swaps the data.
// A snapshot that can't be restored is found out before anything stops.
func (r *etcdRestore) restoreSnapshot(ctx context.Context, bar *progress.Bar) (etcdStage, error) {
	bar.Describe("Restoring the snapshot next to the old data")
	for _, node := range r.nodes() {
		if _, err := r.on(node, "forget_earlier_run"); err != nil {
			return etcdUntouched, err
		}
	}
	for i, snapshot := range r.point.snapshots() {
		bar.Caption(fmt.Sprintf("copying snapshot %d of %d to %s", i+1, len(r.point.deltas)+1, r.first.name))
		if err := r.copySnapshot(ctx, snapshot); err != nil {
			return etcdUntouched, err
		}
	}
	bar.Caption("")
	for _, function := range []string{"get_tools", "build"} {
		if _, err := r.on(r.first, function); err != nil {
			return etcdUntouched, err
		}
	}

	r.startsChanging()
	bar.Describe("Stopping etcd on every control-plane node")
	for _, node := range r.nodes() {
		if _, err := r.on(node, "stop_control_plane"); err != nil {
			return etcdStopped, err
		}
		bar.Substep("Stopped etcd on " + node.name)
	}

	plan, err := json.Marshal(r.plan)
	if err != nil {
		return etcdStopped, fmt.Errorf("writing the plan: %w", err)
	}
	if _, err := r.first.shell.run("receive", map[string]string{"FILE": "plan.json"}, strings.NewReader(string(plan))); err != nil {
		return etcdStopped, fmt.Errorf("%s: %w", r.first.name, err)
	}
	if _, err := r.on(r.first, "swap_in"); err != nil {
		return etcdStopped, err
	}
	return etcdSwapped, nil
}

func (r *etcdRestore) copySnapshot(ctx context.Context, snapshot etcdSnapshot) error {
	name, content, err := openEtcdSnapshot(ctx, r.client, r.backups.Bucket, snapshot)
	if err != nil {
		return err
	}
	defer content.Close()
	if _, err := r.first.shell.run("receive", map[string]string{"FILE": "snapshots/etcd/v2/" + name}, content); err != nil {
		return fmt.Errorf("copying %s to %s: %w", snapshot.name, r.first.name, err)
	}
	return nil
}

// startControlPlane starts the restored etcd, has the other nodes join it, and then starts the API
// servers. A node that fails is left out, and the others go on without it.
func (r *etcdRestore) startControlPlane(ctx context.Context, bar *progress.Bar) (etcdStage, error) {
	r.startsChanging()
	bar.Describe("Starting the restored etcd on " + r.first.name)
	if _, err := r.on(r.first, "start_restored"); err != nil {
		return etcdSwapped, err
	}

	r.problems = map[*controlPlaneNode]error{}
	for _, node := range r.others {
		if node.back {
			continue
		}
		bar.Describe("Joining " + node.name + " to the restored etcd")
		if err := r.join(node); err != nil {
			r.problems[node] = err
		}
	}

	bar.Describe("Starting the API servers")
	if _, err := r.on(r.first, "start_api_server"); err != nil {
		return etcdRestored, err
	}
	var addresses []string
	for _, node := range r.nodes() {
		if r.problems[node] != nil {
			continue
		}
		if node != r.first && !node.back {
			if _, err := r.on(node, "start_api_server"); err != nil {
				r.problems[node] = err
				continue
			}
		}
		if node.address != "" {
			addresses = append(addresses, node.address)
		}
	}
	r.addressProblem = keepAPIAddressFn(ctx, addresses)
	return etcdRestored, nil
}

// join starts a node's etcd again as an empty member that copies its data from the restored one.
func (r *etcdRestore) join(node *controlPlaneNode) error {
	members, err := r.members()
	if err != nil {
		return err
	}
	id, learner := members.find(*node.etcd)
	// An earlier run joined it. Stopping a member that votes could cost the restored etcd its quorum.
	if id != "" && !learner {
		_, err := r.on(node, "wait_for_quorum")
		return err
	}

	for _, function := range []string{"stop_control_plane", "move_aside"} {
		if _, err := r.on(node, function); err != nil {
			return err
		}
	}
	if id == "" {
		// Run on the restored member, about this one.
		if _, err := r.first.shell.run("add_learner", r.plan.variables(node.etcd, r.backups.Image), nil); err != nil {
			return fmt.Errorf("adding it to the restored etcd: %w", err)
		}
		if members, err = r.members(); err != nil {
			return err
		}
		id, _ = members.find(*node.etcd)
	}

	manifest, err := node.etcd.joiningManifest(members.initialCluster(*node.etcd))
	if err != nil {
		return err
	}
	if _, err := node.shell.run("start_joining", nil, strings.NewReader(manifest)); err != nil {
		return err
	}
	if _, err := r.first.shell.run("promote", map[string]string{"MEMBER": id}, nil); err != nil {
		return fmt.Errorf("its etcd doesn't catch up: %w", err)
	}
	_, err = r.on(node, "wait_for_quorum")
	return err
}

func (r *etcdRestore) members() (etcdMemberList, error) {
	var members etcdMemberList
	output, err := r.on(r.first, "members")
	if err != nil {
		return members, err
	}
	if err := json.Unmarshal([]byte(output), &members); err != nil {
		return members, fmt.Errorf("reading etcd's members: %w", err)
	}
	return members, nil
}

// finish cleans up the nodes that are back. The plan stays while a node isn't, so a later run
// carries on. It returns where the old data is, by node, and why something is left.
func (r *etcdRestore) finish() (oldData map[*controlPlaneNode][]string, problems []error) {
	oldData = map[*controlPlaneNode][]string{}
	// The first node goes last: its plan is what a later run carries on from.
	for _, node := range append(append([]*controlPlaneNode{}, r.others...), r.first) {
		if r.problems[node] != nil {
			continue
		}
		if kept, err := r.on(node, "old_data"); err == nil {
			oldData[node] = strings.Fields(kept)
		}
		function := "finish"
		if len(r.problems) > 0 {
			function = "clear_snapshots"
		}
		if _, err := r.on(node, function); err != nil {
			problems = append(problems, err)
		}
	}
	return oldData, problems
}
