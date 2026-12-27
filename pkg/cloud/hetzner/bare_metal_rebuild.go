// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/Obmondo/clusteraid/pkg/config"
)

// RobotServer is a bare-metal server in the Hetzner Robot account.
type RobotServer struct {
	ID   string
	Name string
	IP   string
}

// rebootIntoRescueFn restarts a server into the rescue system. Tests replace it.
var rebootIntoRescueFn = (*Hetzner).rebootIntoRescue

// rescueHostname is what Hetzner's rescue system calls itself.
const rescueHostname = "rescue"

// wipeDisksScript wipes every disk of a server in the rescue system. An old partition's contents would
// show up again in a new one at the same place, so each partition is cleared before its disk. Ceph keeps
// copies of its label 1, 10, 100 and 1000 GiB in.
const wipeDisksScript = `set -u
if [ "$(hostname)" != rescue ]; then echo "not in the rescue system"; exit 1; fi

vgchange -an >/dev/null 2>&1
mdadm --stop --scan >/dev/null 2>&1

clear_device() {
  wipefs -af "$1" >/dev/null 2>&1
  for gib in 0 1 10 100 1000; do
    dd if=/dev/zero of="$1" bs=1M count=10 seek=$((gib * 1024)) oflag=direct conv=notrunc >/dev/null 2>&1
  done
}

disks=$(lsblk -dnro NAME,TYPE | awk '$2 == "disk" && $1 !~ /^(zram|ram|nbd|fd)/ {print $1}')
if [ -z "$disks" ]; then echo "found no disks"; exit 1; fi

for disk in $disks; do
  for part in $(lsblk -nro NAME,TYPE "/dev/$disk" | awk '$2 == "part" {print $1}'); do
    clear_device "/dev/$part"
  done
  clear_device "/dev/$disk"
  blkdiscard -f "/dev/$disk" >/dev/null 2>&1
  blockdev --rereadpt "/dev/$disk" >/dev/null 2>&1
done
udevadm settle >/dev/null 2>&1

for disk in $disks; do
  left=$(wipefs -n "/dev/$disk") || { echo "couldn't check $disk"; exit 1; }
  if [ -n "$left" ]; then echo "$disk still has signatures"; exit 1; fi
done
`

// FindRobotServers looks the servers up in Robot. missing are the ones the account doesn't have.
func (h *Hetzner) FindRobotServers(ids []string) (found []RobotServer, missing []string, err error) {
	for _, id := range ids {
		response, err := h.robotClient.R().Get("/server/" + id)
		if err != nil {
			return nil, nil, fmt.Errorf("getting server %s: %w", id, err)
		}
		if response.StatusCode() == http.StatusNotFound {
			missing = append(missing, id)
			continue
		}
		if response.StatusCode() != http.StatusOK {
			return nil, nil, fmt.Errorf("getting server %s: unexpected status %d", id, response.StatusCode())
		}
		var body GetServerResponseBody
		if err := json.Unmarshal(response.Body(), &body); err != nil {
			return nil, nil, fmt.Errorf("reading Robot's answer about server %s: %w", id, err)
		}
		if body.Server.IP == "" {
			return nil, nil, fmt.Errorf("server %s has no public IPv4 address", id)
		}
		found = append(found, RobotServer{ID: id, Name: body.Server.Name, IP: body.Server.IP})
	}
	return found, missing, nil
}

// StopInRescue restarts every server into the rescue system, also one that still runs, and checks that
// it's there. The disks aren't touched.
func (h *Hetzner) StopInRescue(ctx context.Context, servers []RobotServer) error {
	defer h.sshPool.closeAll()

	keyPair := config.ParsedGeneralConfig.Cloud.Hetzner.SSHKeyPair
	if err := h.CreateHetznerBareMetalSSHKey(ctx, keyPair.Name, keyPair.SSHKeyPairConfig); err != nil {
		return fmt.Errorf("adding the SSH key to Robot: %w", err)
	}
	return onEachServer(servers, func(server RobotServer) error {
		if err := rebootIntoRescueFn(h, ctx, server.ID, server.IP, keyPair.Fingerprint, keyPair.PrivateKey); err != nil {
			return err
		}
		hostname, err := h.runOnServer(ctx, server, "hostname")
		if err != nil {
			return fmt.Errorf("server %s: %w", server.ID, err)
		}
		if strings.TrimSpace(hostname) != rescueHostname {
			return fmt.Errorf("server %s isn't in the rescue system: it's up as %s", server.ID, strings.TrimSpace(hostname))
		}
		return nil
	})
}

// WipeDisks wipes every disk of the servers, which must be in the rescue system.
func (h *Hetzner) WipeDisks(ctx context.Context, servers []RobotServer) error {
	defer h.sshPool.closeAll()
	return onEachServer(servers, func(server RobotServer) error {
		if _, err := h.runOnServer(ctx, server, wipeDisksScript); err != nil {
			return fmt.Errorf("server %s: %w", server.ID, err)
		}
		return nil
	})
}

// FindOSDisks fills in each configured host's OS disks, as a bootstrap picks them.
func (h *Hetzner) FindOSDisks(ctx context.Context) error {
	defer h.sshPool.closeAll()

	hetznerConfig := config.ParsedGeneralConfig.Cloud.Hetzner
	fill := func(hosts []*config.HetznerBareMetalHost, zfsSize int) error {
		for _, host := range hosts {
			plan, err := h.generateStoragePlan(ctx, host, hetznerConfig.SSHKeyPair.PrivateKey,
				hetznerConfig.BareMetal.InstallImage.VG0.Size, zfsSize)
			if err != nil {
				return fmt.Errorf("server %s: %w", host.ServerID, err)
			}
			host.WWNs = collectAndSortWWNs(plan.OS)
		}
		return nil
	}

	if config.ControlPlaneInHetznerBareMetal() {
		if err := fill(hetznerConfig.ControlPlane.BareMetal.BareMetalHosts, hetznerConfig.ControlPlane.BareMetal.ZFS.Size); err != nil {
			return err
		}
	}
	for _, nodeGroup := range hetznerConfig.NodeGroups.BareMetal {
		if err := fill(nodeGroup.BareMetalHosts, nodeGroup.ZFS.Size); err != nil {
			return err
		}
	}
	return nil
}

// runOnServer runs a command over SSH and returns what it printed. A command that fails is an error.
func (h *Hetzner) runOnServer(ctx context.Context, server RobotServer, command string) (string, error) {
	privateKey := config.ParsedGeneralConfig.Cloud.Hetzner.SSHKeyPair.PrivateKey
	connection, err := h.sshPool.getOrOpen(ctx, server.IP, privateKey, "reach server "+server.ID)
	if err != nil {
		return "", fmt.Errorf("connecting over SSH: %w", err)
	}
	stdout, stderr, code, err := connection.Exec(command)
	output := strings.TrimSpace(cmp.Or(strings.TrimSpace(stdout), stderr))
	if output != "" && (err != nil || code != 0) {
		return "", errors.New(output)
	}
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("the command ended with exit code %d", code)
	}
	return stdout, nil
}

// onEachServer runs work on every server at once, and returns every error.
func onEachServer(servers []RobotServer, work func(RobotServer) error) error {
	errs := make([]error, len(servers))
	var wg sync.WaitGroup
	for i, server := range servers {
		wg.Go(func() { errs[i] = work(server) })
	}
	wg.Wait()
	return errors.Join(errs...)
}
