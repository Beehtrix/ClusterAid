// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package k0s

import (
	"context"
	"fmt"
	"strings"

	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1"
)

// rootOutputFn returns what a command prints as root. Tests replace it.
var rootOutputFn = func(ctx context.Context, args ...string) (string, error) {
	output, err := rootCommand(ctx, args...).Output()
	return string(output), err
}

// CheckFirewall says when ufw or firewalld keeps the cluster's pods from the API on this machine,
// and how to let them in. Without the API, neither DNS nor ArgoCD ever gets ready.
func CheckFirewall(ctx context.Context, cluster *v1beta1.Cluster) error {
	pods, _ := cluster.Spec.K0s.Config.Dig("spec", "network", "podCIDR").(string)
	if pods == "" {
		pods = podCIDRs[0]
	}

	// kube-router lets its pods through ufw itself.
	if UsesCilium(cluster) {
		// ufw translates its status.
		status, err := rootOutputFn(ctx, "env", "LC_ALL=C", "ufw", "status")
		if err == nil && strings.Contains(status, "Status: active") && !strings.Contains(status, pods) {
			return firewallProblem("ufw", "sudo ufw allow from "+pods)
		}
	}
	// It fails when firewalld isn't running, or isn't there.
	sources, err := rootOutputFn(ctx, "firewall-cmd", "--zone=trusted", "--list-sources")
	if err == nil && !strings.Contains(sources, pods) {
		return firewallProblem("firewalld",
			"sudo firewall-cmd --permanent --zone=trusted --add-source="+pods+" && sudo firewall-cmd --reload")
	}
	return nil
}

func firewallProblem(firewall, command string) error {
	return fmt.Errorf("%s is on, and keeps the cluster's pods from the Kubernetes API on this machine. "+
		"Let them in, then run this again: %s", firewall, command)
}
