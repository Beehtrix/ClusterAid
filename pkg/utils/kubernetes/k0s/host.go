// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package k0s

import (
	"context"
	"fmt"
	"strings"

	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1"
)

// removeCiliumScript removes what Cilium leaves on the machine : k0s only cleans up its own network.
// Its programs would go on taking the traffic of Services that are gone, and its CNI config would
// make a new cluster's node Ready before its network runs. Other CNIs' configs, like Podman's, which
// Cilium renames while it runs, get their names back. It does nothing on a machine Cilium never ran on.
const removeCiliumScript = `
rm -f /etc/cni/net.d/05-cilium.conflist /opt/cni/bin/cilium-cni /etc/sysctl.d/99-zzz-override_cilium.conf
rm -f /etc/cni/net.d/10-kuberouter.conflist.cilium_bak
for config in /etc/cni/net.d/*.cilium_bak; do
  if [ -e "$config" ]; then mv "$config" "${config%.cilium_bak}"; fi
done

for device in $(ls /sys/class/net); do
  for direction in ingress egress; do
    for pref in $(tc filter show dev "$device" "$direction" 2>/dev/null | sed -n 's/.* pref \([0-9]*\) .* cil_.*/\1/p' | sort -u); do
      tc filter del dev "$device" "$direction" pref "$pref"
    done
  done
done
rm -rf /sys/fs/bpf/cilium /sys/fs/bpf/tc/globals/cilium_*

for link in cilium_host cilium_vxlan; do
  if [ -e "/sys/class/net/$link" ]; then ip link delete "$link"; fi
done
for family in -4 -6; do
  while ip "$family" rule del fwmark 0x200/0xf00 lookup 2004 2>/dev/null; do :; done
  ip "$family" route flush table 2004 2>/dev/null
done

for iptables in iptables ip6tables; do
  if rules=$("$iptables-save" 2>/dev/null) && printf '%s\n' "$rules" | grep -q CILIUM_; then
    printf '%s\n' "$rules" | grep -vE 'CILIUM_|cilium-feeder' | "$iptables-restore"
  fi
done
true
`

// RemoveCilium removes what the Cilium of a cluster that's gone left on this machine.
func RemoveCilium(ctx context.Context) error {
	if err := asRoot(ctx, removeCiliumScript, "sh"); err != nil {
		return fmt.Errorf("removing what Cilium left on this machine: %w", err)
	}
	return nil
}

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
