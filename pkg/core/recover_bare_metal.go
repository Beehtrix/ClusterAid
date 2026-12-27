// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	goGit "github.com/go-git/go-git/v5"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/cloud/hetzner"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// bareMetalCloud is what a rebuild on Hetzner bare metal does with the servers.
type bareMetalCloud interface {
	FindRobotServers(ids []string) (found []hetzner.RobotServer, missing []string, err error)
	StopInRescue(ctx context.Context, servers []hetzner.RobotServer) error
	WipeDisks(ctx context.Context, servers []hetzner.RobotServer) error
	FindOSDisks(ctx context.Context) error
}

// bareMetalCloudFn is the Hetzner Robot account. Tests replace it.
var bareMetalCloudFn = func() (bareMetalCloud, error) {
	provider, ok := globals.CloudProvider.(*hetzner.Hetzner)
	if !ok {
		return nil, errors.New("the cloud provider isn't Hetzner")
	}
	return provider, nil
}

// bareMetalServers are the Robot servers a rebuild stops.
type bareMetalServers struct {
	// reinstalled are general.yaml's servers. Their disks are wiped.
	reinstalled []hetzner.RobotServer
	// retired ran the old cluster and aren't in general.yaml any more. Their disks are kept.
	retired []hetzner.RobotServer
}

func (s bareMetalServers) all() []hetzner.RobotServer {
	return slices.Concat(s.reinstalled, s.retired)
}

// bareMetalLayout is what values-capi-cluster.yaml says about the bare-metal servers.
type bareMetalLayout struct {
	Hetzner struct {
		Mode         string `yaml:"mode"`
		ControlPlane struct {
			BareMetal struct {
				Endpoint struct {
					Host string `yaml:"host"`
				} `yaml:"endpoint"`
				Hosts []bareMetalHost `yaml:"bareMetalHosts"`
			} `yaml:"bareMetal"`
		} `yaml:"controlPlane"`
		NodeGroups struct {
			BareMetal []struct {
				Name  string          `yaml:"name"`
				Hosts []bareMetalHost `yaml:"bareMetalHosts"`
			} `yaml:"bareMetal"`
		} `yaml:"nodeGroups"`
	} `yaml:"hetzner"`
}

type bareMetalHost struct {
	ServerID  string   `json:"serverID"  yaml:"serverID"`
	PrivateIP string   `json:"privateIP" yaml:"privateIP"`
	WWNs      []string `json:"wwns"      yaml:"wwns"`
}

func (h bareMetalHost) equal(other bareMetalHost) bool {
	return h.ServerID == other.ServerID && h.PrivateIP == other.PrivateIP && slices.Equal(h.WWNs, other.WWNs)
}

// controlPlaneHosts is the name of the control plane's servers among the node groups'.
const controlPlaneHosts = ""

// hosts lists the servers by node group.
func (l bareMetalLayout) hosts() map[string][]bareMetalHost {
	hosts := map[string][]bareMetalHost{}
	if len(l.Hetzner.ControlPlane.BareMetal.Hosts) > 0 {
		hosts[controlPlaneHosts] = l.Hetzner.ControlPlane.BareMetal.Hosts
	}
	for _, group := range l.Hetzner.NodeGroups.BareMetal {
		hosts[group.Name] = group.Hosts
	}
	return hosts
}

// configuredBareMetalHosts lists general.yaml's servers by node group.
func configuredBareMetalHosts() map[string][]bareMetalHost {
	hetznerConfig := config.ParsedGeneralConfig.Cloud.Hetzner
	convert := func(configured []*config.HetznerBareMetalHost) []bareMetalHost {
		hosts := make([]bareMetalHost, 0, len(configured))
		for _, host := range configured {
			hosts = append(hosts, bareMetalHost{ServerID: host.ServerID, PrivateIP: host.PrivateIP, WWNs: host.WWNs})
		}
		return hosts
	}

	hosts := map[string][]bareMetalHost{}
	if config.ControlPlaneInHetznerBareMetal() && hetznerConfig.ControlPlane.BareMetal != nil {
		hosts[controlPlaneHosts] = convert(hetznerConfig.ControlPlane.BareMetal.BareMetalHosts)
	}
	for _, group := range hetznerConfig.NodeGroups.BareMetal {
		hosts[group.Name] = convert(group.BareMetalHosts)
	}
	return hosts
}

func serverIDs(hosts map[string][]bareMetalHost) []string {
	var ids []string
	for _, group := range slices.Sorted(maps.Keys(hosts)) {
		for _, host := range hosts[group] {
			ids = append(ids, host.ServerID)
		}
	}
	return ids
}

func readBareMetalLayout(clusterDir string) (bareMetalLayout, error) {
	var layout bareMetalLayout
	contents, err := os.ReadFile(path.Join(clusterDir, capiClusterValuesFile))
	if err != nil {
		return layout, fmt.Errorf("reading %s: %w", capiClusterValuesFile, err)
	}
	if err := yaml.Unmarshal(contents, &layout); err != nil {
		return layout, fmt.Errorf("parsing %s: %w", capiClusterValuesFile, err)
	}
	return layout, nil
}

const (
	capiClusterValuesFile  = "argocd-apps/values-capi-cluster.yaml"
	csrApproverValuesFile  = "argocd-apps/values-kubelet-csr-approver.yaml"
	ciliumAppValuesFile    = "argocd-apps/values-cilium.yaml"
	hetznerRobotValuesFile = "argocd-apps/values-hetzner-robot.yaml"
)

// findBareMetalServers looks up in Robot the servers of the old cluster, which kubeaid-config names,
// and the new one's, which general.yaml names. It returns a refusal when the rebuild can't use them.
func findBareMetalServers(layout bareMetalLayout) (bareMetalServers, string) {
	configured, old := configuredBareMetalHosts(), layout.hosts()
	if mode := layout.Hetzner.Mode; mode != hetznerMode() {
		return bareMetalServers{}, fmt.Sprintf("general.yaml says the Hetzner mode is %s, but kubeaid-config says %q. "+
			"Nothing was changed. Set the cluster's own mode in general.yaml, then run recover again.", hetznerMode(), mode)
	}
	if groups, oldGroups := slices.Sorted(maps.Keys(configured)), slices.Sorted(maps.Keys(old)); !slices.Equal(groups, oldGroups) {
		return bareMetalServers{}, "general.yaml and kubeaid-config don't have the same bare-metal node groups. Nothing was " +
			"changed. A rebuild can replace servers, not node groups: name them alike, then run recover again."
	}

	cloud, err := bareMetalCloudFn()
	if err != nil {
		return bareMetalServers{}, "Couldn't check the servers in Hetzner Robot: " + err.Error() + ". Nothing was changed."
	}
	ids := serverIDs(configured)
	reinstalled, missing, err := cloud.FindRobotServers(ids)
	if err != nil {
		return bareMetalServers{}, "Couldn't check the servers in Hetzner Robot: " + err.Error() + ". Nothing was changed."
	}
	if len(missing) > 0 {
		return bareMetalServers{}, fmt.Sprintf("Hetzner Robot doesn't have %s of general.yaml: %s. Nothing was changed. "+
			"Put the replacement's ID in general.yaml, then run recover again.",
			pluralize(len(missing), "server"), strings.Join(missing, ", "))
	}

	// An old server that's no longer in the account is gone.
	replaced := slices.DeleteFunc(serverIDs(old), func(id string) bool { return slices.Contains(ids, id) })
	retired, _, err := cloud.FindRobotServers(replaced)
	if err != nil {
		return bareMetalServers{}, "Couldn't check the old servers in Hetzner Robot: " + err.Error() + ". Nothing was changed."
	}
	return bareMetalServers{reinstalled: reinstalled, retired: retired}, ""
}

// wipeRefusal says why a run mustn't wipe the servers, or "". A cluster that still answers may be fine,
// and with --yes nobody reads which disks are wiped.
func wipeRefusal(ctx context.Context, args RecoverClusterArgs) string {
	cluster := config.ParsedGeneralConfig.Cluster.Name
	if args.Yes {
		return "This recovery wipes the disks of " + cluster + "'s bare-metal servers, so somebody must confirm it. " +
			"Nothing was changed. Run recover in a terminal, without --yes."
	}
	if mainClusterAnswersFn(ctx) {
		return fmt.Sprintf("%s still answers, and this recovery would wipe its servers' disks. Nothing was changed. If it's "+
			"broken for good, power off its control plane servers in Hetzner Robot, then run recover again. To restore "+
			"databases on the running cluster, use --%s %s.", cluster, constants.FlagNameKind, recoverKindRestoreInPlace)
	}
	return ""
}

// prepareServers gets the bare-metal servers ready, if the rebuild has any. It returns what commit 1
// sets, and what this run has changed by then.
func prepareServers(ctx context.Context, servers bareMetalServers, settings clusterFolderChange) (
	commit1 clusterFolderChange, changed, refusal string,
) {
	if len(servers.all()) == 0 {
		return settings, "This run changed no server or database.", ""
	}
	if refusal := prepareBareMetal(ctx, servers); refusal != "" {
		return nil, "", refusal
	}
	return bareMetalSettings(servers, settings),
		"The servers are in the rescue system, with wiped disks. The backups are untouched. Run recover again.", ""
}

// prepareBareMetal stops the old cluster by restarting its servers into the rescue system. Only once
// they're all there does it wipe the disks of the ones the rebuild installs. It returns a refusal when
// the rebuild can't go on.
func prepareBareMetal(ctx context.Context, servers bareMetalServers) string {
	cloud, err := bareMetalCloudFn()
	if err != nil {
		return "Couldn't reach Hetzner Robot: " + err.Error() + ". Nothing was changed."
	}

	progress.While(os.Stderr, "Restarting the servers into the rescue system, which takes a few minutes",
		func() { err = cloud.StopInRescue(ctx, servers.all()) })
	if err != nil {
		return "Couldn't stop every old server: " + err.Error() + ". No disk was wiped, but some servers may be in the " +
			"rescue system now, and a restart brings their old system back. Fix the cause, then run recover again. If a " +
			"server is broken for good, replace it in general.yaml, and take it out of " + capiClusterValuesFile +
			" in kubeaid-config."
	}

	progress.While(os.Stderr, "Wiping the servers' disks", func() { err = cloud.WipeDisks(ctx, servers.reinstalled) })
	if err != nil {
		return "Couldn't wipe every disk: " + err.Error() + ". The other servers' disks may be wiped, and all the servers " +
			"are in the rescue system. The backups are untouched. Fix the cause, then run recover again."
	}

	progress.While(os.Stderr, "Reading the servers' disks", func() { err = cloud.FindOSDisks(ctx) })
	if err != nil {
		return "Couldn't pick the disks for the new system: " + err.Error() + ". The disks are wiped, and the servers are in " +
			"the rescue system. The backups are untouched. Fix the cause, then run recover again."
	}
	return ""
}

// bareMetalSettings adds the servers to commit 1. It changes only the entries that name them.
func bareMetalSettings(servers bareMetalServers, settings clusterFolderChange) clusterFolderChange {
	return func(ctx context.Context, clusterDir, relativeDir string, workTree *goGit.Worktree) error {
		if err := settings(ctx, clusterDir, relativeDir, workTree); err != nil {
			return err
		}
		layout, err := readBareMetalLayout(clusterDir)
		if err != nil {
			return err
		}
		if err := setBareMetalHosts(ctx, clusterDir, layout); err != nil {
			return err
		}
		if err := setBareMetalEndpoint(ctx, clusterDir, layout); err != nil {
			return err
		}
		old, configured := serverIDs(layout.hosts()), serverIDs(configuredBareMetalHosts())
		slices.Sort(old)
		slices.Sort(configured)
		if slices.Equal(old, configured) {
			return nil
		}
		return setBareMetalAddresses(ctx, clusterDir, servers.reinstalled)
	}
}

func setBareMetalHosts(ctx context.Context, clusterDir string, layout bareMetalLayout) error {
	old := layout.hosts()
	for group, hosts := range configuredBareMetalHosts() {
		if slices.EqualFunc(old[group], hosts, bareMetalHost.equal) {
			continue
		}
		list, err := json.Marshal(hosts)
		if err != nil {
			return fmt.Errorf("writing the servers: %w", err)
		}
		position := "controlPlane.bareMetal"
		if group != controlPlaneHosts {
			position = fmt.Sprintf("nodeGroups.bareMetal[] | select(.name == %q)", group)
		}
		for file, root := range map[string]string{capiClusterValuesFile: ".hetzner.", generalConfigCopyFile: ".cloud.hetzner."} {
			if err := yqEditExisting(ctx, path.Join(clusterDir, file),
				fmt.Sprintf("(%s%s | .bareMetalHosts) = %s", root, position, list)); err != nil {
				return err
			}
		}
	}
	return nil
}

// setBareMetalEndpoint writes general.yaml's failover IP, or the control plane's own address.
func setBareMetalEndpoint(ctx context.Context, clusterDir string, layout bareMetalLayout) error {
	if !config.ControlPlaneInHetznerBareMetal() {
		return nil
	}
	endpoint := config.ParsedGeneralConfig.Cloud.Hetzner.ControlPlane.BareMetal.Endpoint
	if endpoint.Host == layout.Hetzner.ControlPlane.BareMetal.Endpoint.Host {
		return nil
	}
	set := fmt.Sprintf(`.host = %q | .isFailoverIP = %t`, endpoint.Host, endpoint.IsFailoverIP)
	for file, expression := range map[string]string{
		capiClusterValuesFile: fmt.Sprintf(`.hetzner.controlPlane.endpoint.host = %q | .hetzner.controlPlane.bareMetal.endpoint |= (%s)`,
			endpoint.Host, set),
		generalConfigCopyFile:  fmt.Sprintf(`.cloud.hetzner.controlPlane.bareMetal.endpoint |= (%s)`, set),
		hetznerRobotValuesFile: fmt.Sprintf(`.failoverIP = %q`, endpoint.Host),
	} {
		if err := yqEditExisting(ctx, path.Join(clusterDir, file), expression); err != nil {
			return err
		}
	}
	return nil
}

// setBareMetalAddresses replaces the single addresses the kubelet certificates and the API server's
// firewall accept with the new servers', so an address that went back to Hetzner loses its access.
// Wider ranges stay.
func setBareMetalAddresses(ctx context.Context, clusterDir string, servers []hetzner.RobotServer) error {
	addresses := make([]string, 0, len(servers))
	for _, server := range servers {
		addresses = append(addresses, server.IP+"/32")
	}
	list, err := json.Marshal(addresses)
	if err != nil {
		return fmt.Errorf("writing the servers' addresses: %w", err)
	}

	const prefixes = `."kubelet-csr-approver".providerIpPrefixes`
	if err := yqEditExisting(ctx, path.Join(clusterDir, csrApproverValuesFile), fmt.Sprintf(
		`with(select(%[1]s); %[1]s = (((%[1]s | split(",") | map(select(test("/32$") | not))) + %[2]s) | join(",")))`,
		prefixes, list)); err != nil {
		return err
	}
	const sources = `.hostNetworkPolicy.apiserverSourceCIDRs`
	return yqEditExisting(ctx, path.Join(clusterDir, ciliumAppValuesFile), fmt.Sprintf(
		`with(select(%[1]s); %[1]s = ((%[1]s | map(select(test("/32$") | not))) + %[2]s))`, sources, list))
}

// yqEditExisting is yqEdit for a file the cluster may not have.
func yqEditExisting(ctx context.Context, file, expression string) error {
	if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return yqEdit(ctx, file, expression)
}

// reinstalledServers counts general.yaml's bare-metal servers, such as "3 control plane, 2 workers".
func reinstalledServers() string {
	if !config.UsingHetznerBareMetal() {
		return ""
	}
	var parts []string
	hosts := configuredBareMetalHosts()
	if controlPlane := len(hosts[controlPlaneHosts]); controlPlane > 0 {
		parts = append(parts, fmt.Sprintf("%d control plane", controlPlane))
	}
	delete(hosts, controlPlaneHosts)
	if workers := len(serverIDs(hosts)); workers > 0 {
		parts = append(parts, pluralize(workers, "worker"))
	}
	return strings.Join(parts, ", ")
}

func serverNames(servers []hetzner.RobotServer) string {
	names := make([]string, 0, len(servers))
	for _, server := range servers {
		name := server.IP
		if server.Name != "" {
			name = server.Name + ", " + server.IP
		}
		names = append(names, fmt.Sprintf("%s (%s)", server.ID, name))
	}
	return strings.Join(names, ", ")
}
