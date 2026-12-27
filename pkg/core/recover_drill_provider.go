// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"fmt"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// drillProviderRefusal says what a copy would share with the live cluster on this provider, or "".
//
// On AWS, KubeAid's capi-cluster chart gives every cluster's nodes one account-wide IAM role, and the live
// cluster's backup roles trust that role. On Azure, KubeAid's workload identity composition gives every
// cluster's Contributor role assignment the same name in the subscription, and setting a cluster up deletes
// that assignment and makes it again.
func drillProviderRefusal() string {
	live := config.ParsedGeneralConfig.Cluster.Name
	if config.AKSEnabled() {
		return fmt.Sprintf("%s is an AKS cluster, which has no backups to test: ClusterAid can't set them up there yet.", live)
	}
	switch globals.CloudProviderName {
	case constants.CloudProviderAWS:
		return fmt.Sprintf("A drill can't run on AWS yet. The copy's servers would have the same IAM role as %[1]s's, "+
			"and with it they could write to %[1]s's backups. It's planned, once KubeAid can give a cluster roles of its own.", live)
	case constants.CloudProviderAzure:
		return fmt.Sprintf("A drill can't run on Azure yet. The copy would use the same role assignment as %[1]s, and making "+
			"or deleting the copy would take it away from %[1]s. It's planned, once KubeAid can give a cluster one of its own.", live)
	}
	return ""
}
