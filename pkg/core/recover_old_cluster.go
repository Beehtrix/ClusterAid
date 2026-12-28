// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	awsCloudProvider "github.com/Obmondo/clusteraid/pkg/cloud/aws"
	"github.com/Obmondo/clusteraid/pkg/cloud/hetzner"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// runningClusterServersFn names the cluster's servers that run on Hetzner. Tests replace it.
var runningClusterServersFn = func(ctx context.Context, cluster string) ([]string, error) {
	provider, ok := globals.CloudProvider.(*hetzner.Hetzner)
	if !ok {
		return nil, errors.New("the cloud provider isn't Hetzner")
	}
	return provider.RunningClusterServers(ctx, cluster)
}

// listedServers is how many servers a refusal names.
const listedServers = 5

// oldEKSClusterFn finds what's left of an EKS cluster. Tests replace it.
var oldEKSClusterFn = awsCloudProvider.FindEKSCluster

// oldClusterChecked is set where the provider says whether the old cluster runs.
func oldClusterChecked() bool {
	return globals.CloudProviderName == constants.CloudProviderHetzner || config.EKSEnabled()
}

// oldServersRefusal says why the rebuild can't start while servers of the old cluster run, or "".
// It checks only on Hetzner cloud and EKS: the rebuild itself stops bare-metal servers.
func oldServersRefusal(ctx context.Context) string {
	if config.EKSEnabled() {
		return oldEKSRefusal(ctx)
	}
	if globals.CloudProviderName != constants.CloudProviderHetzner || config.ControlPlaneInHetznerBareMetal() {
		return ""
	}
	cluster := config.ParsedGeneralConfig.Cluster.Name
	running, err := runningClusterServersFn(ctx, cluster)
	if err != nil {
		return "Couldn't check on Hetzner that the old cluster is off: " + err.Error() + ". Nothing was changed."
	}
	if len(running) == 0 {
		return ""
	}

	return fmt.Sprintf("%s still has %s running on Hetzner: %s. The old and the new cluster would write to the same "+
		"buckets and spoil the backups. Nothing was changed. If the old cluster is gone for good, power them off in the "+
		"Hetzner console, then run recover again. If an earlier recovery made them, delete them there instead. To restore "+
		"databases on the running cluster, use --%s %s.",
		cluster, pluralize(len(running), "server"), firstServers(running), constants.FlagNameKind, recoverKindRestoreInPlace)
}

// oldEKSRefusal is oldServersRefusal on EKS. An EKS control plane can't be switched off, and its name
// is taken until it's deleted.
func oldEKSRefusal(ctx context.Context) string {
	cluster := config.ParsedGeneralConfig.Cluster.Name
	left, err := oldEKSClusterFn(ctx, cluster)
	if err != nil {
		return "Couldn't check on AWS that the old cluster is gone: " + err.Error() + ". Nothing was changed."
	}

	const spoil = "The old and the new cluster would write to the same buckets and spoil the backups. Nothing was changed. "
	inPlace := fmt.Sprintf(" To restore databases on the running cluster, use --%s %s.", constants.FlagNameKind, recoverKindRestoreInPlace)
	if left.ControlPlane != "" {
		return fmt.Sprintf("The EKS cluster %s still exists (%s). %sIf it's broken for good, delete it and its EC2 servers "+
			"in the AWS console, wait until they're gone, then run recover again.%s", cluster, left.ControlPlane, spoil, inPlace)
	}
	if len(left.Workers) > 0 {
		return fmt.Sprintf("The EKS cluster %s is gone, but it still has %s running on EC2: %s. Their pods go on without a "+
			"control plane. %sTerminate them in the AWS console, then run recover again.",
			cluster, pluralize(len(left.Workers), "server"), firstServers(left.Workers), spoil)
	}
	return ""
}

// firstServers names the first few servers, and counts the rest.
func firstServers(names []string) string {
	if len(names) > listedServers {
		names = append(names[:listedServers:listedServers], fmt.Sprintf("and %d more", len(names)-listedServers))
	}
	return strings.Join(names, ", ")
}

// unfinishedRebuild returns the plan of a rebuild that stopped after its recovery settings were
// merged, or nil. The databases' backup folders are raised by then, so only that plan still says
// where the backups are. It refuses the plan once the rebuilt databases have backups of their own:
// following it again would lose what was written since.
func unfinishedRebuild(ctx context.Context, canAsk bool) (*recoveryPlan, string) {
	var plan *recoveryPlan
	var err error
	progress.While(os.Stderr, lookingForUnfinished, func() { plan, err = readUnfinishedPlanFn(ctx, recoverKindDisasterRecovery) })
	if err != nil {
		return nil, "Couldn't check kubeaid-config for an unfinished recovery: " + err.Error() + ". Nothing was changed."
	}
	if plan == nil {
		return nil, ""
	}

	for _, restore := range plan.Databases {
		// A key that was typed in the run before is asked for again.
		inventory, err := readInventoryAsking(ctx, restore.database, restore.NewRevision, canAsk && restore.App != nil)
		if err != nil {
			return nil, "Couldn't read the database backups: " + err.Error() + ". Nothing was changed."
		}
		if inventory.Restorable() {
			return nil, fmt.Sprintf("The recovery planned on %s UTC already brought %s back, and it has new backups since. "+
				"Nothing was changed. Finish that recovery first: merge its last pull request, or remove %s and the "+
				"global.postgresql.recover settings from kubeaid-config in one of your own. Then run recover again.",
				shortTime(plan.Created), restore.Instance, recoveryPlanFile)
		}
	}
	return plan, ""
}
