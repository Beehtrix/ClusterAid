// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/huh"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// etcdBackupGuide has the restore's steps, for clusters whose nodes recover can't reach.
const etcdBackupGuide = "https://github.com/Obmondo/KubeAid/blob/master/argocd-helm-charts/etcd-backup/README.md"

// etcdBucketClientFn reaches the bucket with the snapshots. Tests replace it.
var etcdBucketClientFn = func(backups etcdBackups, keys config.S3Credentials) awsServices.S3API {
	return awsServices.NewS3Client(awsServices.S3Location{
		Endpoint: backups.Endpoint, Region: backups.Region,
		AccessKeyID: keys.AccessKeyID, SecretAccessKey: keys.SecretAccessKey,
	})
}

// controlPlaneRefusal says why etcd can't be restored on this cluster, or "" when it can.
func controlPlaneRefusal() string {
	switch {
	case config.EKSEnabled():
		return "EKS runs this cluster's control plane, etcd included, so there's nothing to restore here. Nothing was changed."
	case config.AKSEnabled():
		return "AKS runs this cluster's control plane, etcd included, so there's nothing to restore here. Nothing was changed."
	}
	switch globals.CloudProviderName {
	case constants.CloudProviderHetzner:
		return ""
	case constants.CloudProviderLocal:
		return "Restoring the control plane doesn't support local clusters. Nothing was changed."
	}
	return fmt.Sprintf("Restoring the control plane works only on Hetzner so far: recover can't reach the control-plane nodes "+
		"of %s clusters. Nothing was changed. To restore etcd by hand, follow %s", globals.CloudProviderName, etcdBackupGuide)
}

// recoverControlPlane brings etcd back from its snapshot after it lost quorum. The workers, their
// disks and kubeaid-config stay as they are.
//
// Once the snapshot is swapped in, a run that stops leaves its plan on the restore node, and the
// next one carries on from it. Before that, the next one starts again.
func recoverControlPlane(ctx context.Context, args RecoverClusterArgs) {
	if args.Yes || !stdinIsTerminal() {
		stopWithoutReport(ctx, "Restoring the control plane rolls the cluster back, so someone has to pick the snapshot and type "+
			"the cluster's name. Nothing was changed. Run recover in a terminal, without --yes.")
		return
	}
	// The kind question has it already.
	if args.Kind != "" {
		fmt.Println(recoverHeading() + "\n")
	}

	lock, refusal := takeRecoveryLock(ctx, recoverKindControlPlane, true)
	defer lock.leave(ctx)
	if refusal != "" {
		stopWithoutReport(ctx, refusal)
		return
	}

	nodes, err := checkControlPlane(ctx)
	defer func() {
		for _, node := range nodes {
			if node.shell != nil {
				_ = node.shell.Close()
			}
		}
	}()
	if err != nil {
		stop(ctx, "Couldn't check the control-plane nodes: "+err.Error()+". Nothing was changed.")
		return
	}
	fmt.Println(ui.RenderBox("Control plane of "+clusterName(), ui.Accent, controlPlaneLines(nodes)...))

	restore, refusal := planEtcdRestore(ctx, nodes)
	if refusal != "" {
		stopWithoutReport(ctx, refusal)
	}
	if restore == nil {
		return
	}

	started := time.Now()
	bar := progress.New("Restoring the control plane")
	defer bar.Finish()
	ctx = progress.WithBar(ctx, bar)

	restore.startsChanging = lock.startsChanging
	if restore.first.plan == nil {
		if stage, err := restore.restoreSnapshot(ctx, bar); err != nil {
			stop(ctx, restore.stoppedReport(stage, err))
			return
		}
	}
	if stage, err := restore.startControlPlane(ctx, bar); err != nil {
		stop(ctx, restore.stoppedReport(stage, err))
		return
	}
	oldData, problems := restore.finish()
	if len(restore.problems) == 0 {
		lock.release(ctx)
	}

	bar.Finish()
	took := time.Since(started)
	showReport(ctx, "", func(string) recoveryReport { return restore.report(nodes, oldData, problems, took) })
}

// checkControlPlane finds the control-plane nodes and looks at each one that answers.
func checkControlPlane(ctx context.Context) (nodes []*controlPlaneNode, err error) {
	progress.While(os.Stderr, "Checking the control-plane nodes over SSH", func() {
		if nodes, err = controlPlaneNodesFn(ctx); err != nil {
			return
		}
		for _, node := range nodes {
			if node.shell == nil {
				continue
			}
			if inspectErr := node.inspect(); inspectErr != nil {
				err = fmt.Errorf("%s: %w", node.name, inspectErr)
				return
			}
		}
	})
	return nodes, err
}

// etcdHasQuorum and etcdHasNoQuorum are the inspection's clear answers. Anything else is unknown.
const (
	etcdHasQuorum   = "yes"
	etcdHasNoQuorum = "no"
)

func (n *controlPlaneNode) usable() bool { return n.shell != nil && n.etcd != nil }

func (n *controlPlaneNode) stateText() string {
	switch {
	case n.off:
		return "✗ off"
	case n.shell == nil:
		return "✗ no answer over SSH"
	case n.etcd == nil:
		return "✗ no control plane on its disk"
	case n.quorum == etcdHasQuorum:
		return "✓ etcd answers"
	}
	return "✓ its disk is fine, etcd has no quorum"
}

func controlPlaneLines(nodes []*controlPlaneNode) []string {
	var rows []scopeRow
	for _, node := range nodes {
		rows = append(rows, scopeRow{node.name, node.stateText()})
	}
	if len(rows) == 0 {
		return []string{"no server found"}
	}
	return renderRows(rows, "", inPlaceBoxWidth)
}

func nodeNames(nodes []*controlPlaneNode, match func(*controlPlaneNode) bool) []string {
	var names []string
	for _, node := range nodes {
		if match(node) {
			names = append(names, node.name)
		}
	}
	return names
}

// unfinishedEtcdRestore returns the node an earlier run restored etcd on without getting to the end,
// or nil. Of two, the later counts.
func unfinishedEtcdRestore(nodes []*controlPlaneNode) *controlPlaneNode {
	var found *controlPlaneNode
	for _, node := range nodes {
		if node.usable() && node.plan != nil && (found == nil || node.plan.ID > found.plan.ID) {
			found = node
		}
	}
	return found
}

// serversRefusal says why the nodes can't be worked on, whatever etcd's state, or "".
func serversRefusal(nodes []*controlPlaneNode) string {
	noAnswer := nodeNames(nodes, func(n *controlPlaneNode) bool { return n.shell == nil })
	if !slices.ContainsFunc(nodes, (*controlPlaneNode).usable) {
		text := "No control-plane node of " + clusterName() + " can be used: the restore needs one whose disk still has the " +
			"cluster's CA and etcd's certificates. Nothing was changed."
		if len(noAnswer) > 0 {
			text += fmt.Sprintf("\n  If the disk of %s is fine, start it, make SSH as root work, and run recover again.",
				strings.Join(noAnswer, " or "))
		}
		return text + "\n  If every control-plane disk is gone, the CA is gone too, and the workers can't join a new control plane. " +
			"Rebuild the whole cluster from its backups: `" +
			clusterCommand("cluster recover --"+constants.FlagNameKind+" "+string(recoverKindDisasterRecovery)) + "`."
	}

	running := nodeNames(nodes, func(n *controlPlaneNode) bool { return n.shell == nil && n.powerKnown && !n.off })
	if len(running) > 0 {
		return fmt.Sprintf("Can't reach %s over SSH, though Hetzner says it runs. Its etcd may still have quorum, or could rejoin with "+
			"old data. Nothing was changed. Make SSH as root work, or power it off in the Hetzner console, then run recover again.",
			strings.Join(running, " and "))
	}
	return ""
}

// quorumRefusal says why etcd isn't restored while it works, or may work, or "".
func quorumRefusal(nodes []*controlPlaneNode) string {
	healthy := nodeNames(nodes, func(n *controlPlaneNode) bool { return n.quorum == etcdHasQuorum })
	if len(healthy) > 0 {
		return fmt.Sprintf("etcd still has quorum (%d of %d members answer). A snapshot restore rolls the whole cluster back. "+
			"Nothing was changed. Replace the broken control-plane node instead: delete its Machine, and Cluster API makes a new one.",
			len(healthy), len(nodes))
	}
	for _, node := range nodes {
		if node.usable() && node.quorum != etcdHasNoQuorum {
			return fmt.Sprintf("Couldn't tell whether etcd on %s still has quorum: %s. An expired certificate can cause this too, "+
				"and needs no restore: check with `kubeadm certs check-expiration` on that node. Nothing was changed.", node.name, node.quorum)
		}
	}
	return ""
}

// planEtcdRestore asks for the snapshot and the node, or carries on with an earlier run, and has
// the operator type the cluster's name. It returns no restore when the run must stop, and says why
// unless the operator cancelled. This run has changed nothing by then.
func planEtcdRestore(ctx context.Context, nodes []*controlPlaneNode) (*etcdRestore, string) {
	if refusal := serversRefusal(nodes); refusal != "" {
		return nil, refusal
	}

	restore, err := carryOnEtcdRestore(nodes)
	if err == nil && restore == nil {
		if refusal := quorumRefusal(nodes); refusal != "" {
			return nil, refusal
		}
		restore, err = pickEtcdRestore(ctx, nodes)
	}
	if err == nil {
		fmt.Println(ui.RenderBox("Restore plan", ui.Accent, restore.planLines(nodes, time.Now())...))
		err = askControlPlaneConfirm(clusterName())
	}
	if errors.Is(err, huh.ErrUserAborted) {
		exitCancelledFn()
		return nil, ""
	}
	if err != nil {
		return nil, "Couldn't plan the restore: " + err.Error() + ". This run changed nothing."
	}
	return restore, ""
}

// carryOnEtcdRestore returns the restore an earlier run didn't finish, or nil to start from a
// snapshot. The choice is the operator's only while the restored etcd doesn't work: once it does,
// starting again would lose what was written since.
func carryOnEtcdRestore(nodes []*controlPlaneNode) (*etcdRestore, error) {
	first := unfinishedEtcdRestore(nodes)
	if first == nil {
		return nil, nil
	}
	if first.quorum != etcdHasQuorum {
		again, err := askChooseAgain()
		if err != nil {
			return nil, err
		}
		if again {
			for _, node := range nodes {
				node.plan, node.back = nil, false
			}
			return nil, nil
		}
	}
	return newEtcdRestore(*first.plan, first, nodes), nil
}

func newEtcdRestore(plan etcdRestorePlan, first *controlPlaneNode, nodes []*controlPlaneNode) *etcdRestore {
	restore := &etcdRestore{plan: plan, first: first}
	for _, node := range nodes {
		if node != first && node.usable() {
			restore.others = append(restore.others, node)
		}
	}
	return restore
}

func pickEtcdRestore(ctx context.Context, nodes []*controlPlaneNode) (*etcdRestore, error) {
	backups, client, points, err := findEtcdSnapshots(ctx)
	if err != nil {
		return nil, err
	}
	picked, err := askEtcdRestorePoint(points)
	if err != nil {
		return nil, err
	}

	usable := slices.DeleteFunc(slices.Clone(nodes), func(n *controlPlaneNode) bool { return !n.usable() })
	first := 0
	if len(usable) > 1 {
		if first, err = askRestoreNode(usable); err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	restore := newEtcdRestore(etcdRestorePlan{
		ID: now.Format("20060102-150405"), Bump: now.UnixMilli(),
		Cluster: clusterName(), Node: usable[first].name, At: points[picked].at(),
	}, usable[first], nodes)
	restore.point, restore.backups, restore.client = points[picked], backups, client
	return restore, nil
}

// findEtcdSnapshots asks where the snapshots are, starting from what kubeaid-config says, until it
// finds some.
func findEtcdSnapshots(ctx context.Context) (etcdBackups, awsServices.S3API, []etcdRestorePoint, error) {
	var backups etcdBackups
	var err error
	progress.While(os.Stderr, readingClusterFolder, func() { backups, err = readEtcdBackupsFn(ctx) })
	if err != nil {
		return backups, nil, nil, err
	}

	keys, problem := config.S3Credentials{}, ""
	for {
		if err := askEtcdBackups(&backups, &keys, problem); err != nil {
			return backups, nil, nil, err
		}
		client := etcdBucketClientFn(backups, keys)
		var points []etcdRestorePoint
		progress.While(os.Stderr, "Reading the etcd snapshots", func() { points, err = readEtcdRestorePoints(ctx, client, backups) })
		if err == nil && len(points) > 0 {
			return backups, client, points, nil
		}
		problem = "No full etcd snapshot in " + backups.Bucket + "/" + backups.folder() + ". Check these, or press Ctrl+C to stop."
		if err != nil {
			problem = "Couldn't read it: " + err.Error()
		}
	}
}

// askRestoreNode returns the index of the node etcd is restored on. Tests replace it.
var askRestoreNode = func(nodes []*controlPlaneNode) (int, error) {
	picked := 0
	err := ui.NewForm(huh.NewGroup(restoreNodeQuestion(nodes, &picked))).Run()
	return picked, err
}

func restoreNodeQuestion(nodes []*controlPlaneNode, picked *int) *huh.Select[int] {
	var options []huh.Option[int]
	for i, node := range nodes {
		options = append(options, huh.NewOption(node.name, i))
	}
	return huh.NewSelect[int]().
		Title("Restore on which control-plane node?").
		Description("The others then join it and copy its data.").
		Options(options...).
		Value(picked)
}

// askControlPlaneConfirm is the confirm before anything changes. Tests replace it.
var askControlPlaneConfirm = func(cluster string) error {
	return ui.NewForm(huh.NewGroup(typedClusterNameInput(cluster, "Type "+cluster+" to start"))).Run()
}

// mustStayOff names the nodes whose etcd the run couldn't stop.
func mustStayOff(nodes []*controlPlaneNode) []string {
	return nodeNames(nodes, func(n *controlPlaneNode) bool { return n.shell == nil })
}

// serverKeyLines shows the SSH host key of each server the restore works on: it copies the cluster's
// secrets there, and nothing but the operator can tell that they're the right servers.
func serverKeyLines(nodes []*controlPlaneNode) []string {
	var lines []string
	for _, node := range nodes {
		if node.usable() && node.fingerprint != "" {
			lines = append(lines, "  "+node.name, "    "+node.fingerprint)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	return slices.Concat([]string{"", "The servers' SSH host keys, to compare if you want to be sure:"}, lines)
}

func (r *etcdRestore) planLines(nodes []*controlPlaneNode, now time.Time) []string {
	field := func(label, value string) string { return inPlaceField(11, label, value) }
	lines := []string{
		field("Back to", fmt.Sprintf("%s UTC (%s)", exactTime(r.plan.At), ago(now.Sub(r.plan.At)))),
		field("You lose", "what changed in Kubernetes after that"),
		field("Stays", "the workers, all disks and the databases on them"),
		field("Down", "the Kubernetes API, until etcd is back. Apps on the workers keep running"),
		"",
		field("Restore on", r.first.name),
	}
	if len(r.others) > 0 {
		lines = append(lines, field("Then join", joinNames(nodeNames(r.others, (*controlPlaneNode).usable))))
	}
	lines = append(lines, field("Old data", "moved aside on each node, never deleted"))
	if off := mustStayOff(nodes); len(off) > 0 {
		lines = append(lines, field("Keep off", ui.Warning(joinNames(off)+": old members that start again could bring the old cluster back")))
	}
	return append(lines, serverKeyLines(nodes)...)
}

// stoppedReport says what state a restore that failed left, and what to do.
func (r *etcdRestore) stoppedReport(stage etcdStage, problem error) string {
	state := ""
	switch stage {
	case etcdUntouched:
		state = "This run stopped nothing and moved no data."
	case etcdStopped:
		state = "etcd and the API server are stopped on some or all control-plane nodes. No data was deleted."
	case etcdSwapped:
		state = "The snapshot is in place on " + r.first.name + ", but etcd isn't running on it yet. The old data is next to it, in " +
			r.first.etcd.dataDir + ".before-restore-" + r.plan.ID + "."
	case etcdRestored:
		state = "etcd is restored on " + r.first.name + ", but the Kubernetes API isn't back yet."
	}
	next := "it starts again from the snapshots."
	if stage >= etcdSwapped {
		next = "it carries on from here."
	}
	return fmt.Sprintf("The control plane isn't back: %s.\n  %s The backups are untouched.\n  Fix the cause, then run `%s` again: %s",
		problem, state, clusterCommand("cluster recover --"+constants.FlagNameKind+" "+string(recoverKindControlPlane)), next)
}

// report is the last screen of a restore.
func (r *etcdRestore) report(
	nodes []*controlPlaneNode, oldData map[*controlPlaneNode][]string, problems []error, took time.Duration,
) recoveryReport {
	report := recoveryReport{
		title:    clusterName() + "'s control plane is back, in " + reportDuration(took),
		complete: len(r.problems) == 0 && r.addressProblem == nil,
		rows:     []scopeRow{{"Back to", exactTime(r.plan.At) + " UTC"}},
	}
	if !report.complete {
		report.title = clusterName() + " has etcd again, but not everything is back"
	}
	for _, node := range nodes {
		problem := r.problems[node]
		switch {
		case problem != nil:
			report.notRestored = append(report.notRestored, scopeRow{node.name, ui.Warning("✗ " + problem.Error())})
		case node.usable():
			report.rows = append(report.rows, scopeRow{node.name, "✓ etcd and the API server run"})
		default:
			report.notRestored = append(report.notRestored, scopeRow{node.name, "Cluster API replaces it, if it knows it"})
		}
	}

	if r.addressProblem != nil {
		report.steps = append(report.steps, ui.Step{
			Text: "Point the API's failover IP to " + r.first.name + " in Hetzner Robot.", Notes: []string{r.addressProblem.Error()},
		})
	}
	if len(r.problems) > 0 {
		report.steps = append(report.steps, ui.Step{
			Text:     "Fix the nodes that didn't come back, then run this again. It carries on with them:",
			Commands: []string{clusterCommand("cluster recover --" + constants.FlagNameKind + " " + string(recoverKindControlPlane))},
		})
	}
	if off := mustStayOff(nodes); len(off) > 0 {
		report.steps = append(report.steps, ui.Step{
			Text: "Keep " + joinNames(off) + " off until Cluster API has replaced it. Never start it with its old disk.",
		})
	}
	report.steps = append(report.steps,
		ui.Step{Text: "See that the nodes get Ready:", Commands: []string{clusterCommand("cluster status")}},
		ui.Step{Text: "Look for servers and disks made after the snapshot: the cluster doesn't know them any more."},
		ui.Step{Text: "Check that new etcd snapshots arrive in the bucket."})

	var kept []string
	for _, node := range nodes {
		for _, dir := range oldData[node] {
			kept = append(kept, node.name+": "+dir)
		}
	}
	if len(kept) > 0 {
		report.steps = append(report.steps, ui.Step{Text: "Once all is well, delete the old etcd data. It holds every Secret.", Notes: kept})
	}
	for _, problem := range problems {
		report.steps = append(report.steps, ui.Step{
			Text: "Delete /var/lib/clusteraid/etcd-restore there yourself. It can hold every Secret.", Notes: []string{problem.Error()},
		})
	}
	return report
}
