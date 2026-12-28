// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/cloud/hetzner"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// fakeRobot is a Robot account that records what's done to its servers, in order.
type fakeRobot struct {
	servers  map[string]string
	did      []string
	stopErr  error
	wipeErr  error
	disksErr error
}

func (r *fakeRobot) FindRobotServers(ids []string) (found []hetzner.RobotServer, missing []string, err error) {
	for _, id := range ids {
		ip, ok := r.servers[id]
		if !ok {
			missing = append(missing, id)
			continue
		}
		found = append(found, hetzner.RobotServer{ID: id, Name: "node-" + id, IP: ip})
	}
	return found, missing, nil
}

func robotIDs(servers []hetzner.RobotServer) string {
	ids := []string{}
	for _, server := range servers {
		ids = append(ids, server.ID)
	}
	return strings.Join(ids, " ")
}

func (r *fakeRobot) StopInRescue(_ context.Context, servers []hetzner.RobotServer) error {
	r.did = append(r.did, "rescue "+robotIDs(servers))
	return r.stopErr
}

func (r *fakeRobot) WipeDisks(_ context.Context, servers []hetzner.RobotServer) error {
	r.did = append(r.did, "wipe "+robotIDs(servers))
	return r.wipeErr
}

func (r *fakeRobot) FindOSDisks(context.Context) error {
	r.did = append(r.did, "disks")
	if r.disksErr != nil {
		return r.disksErr
	}
	for _, host := range config.ParsedGeneralConfig.Cloud.Hetzner.ControlPlane.BareMetal.BareMetalHosts {
		host.WWNs = []string{"eui.new-" + host.ServerID}
	}
	return nil
}

const oldBareMetalValues = `hetzner:
  mode: bare-metal
  bareMetal:
    wipeDisks: false
  controlPlane:
    endpoint:
      host: "192.0.2.1"
    bareMetal:
      endpoint:
        isFailoverIP: true
        host: 192.0.2.1
      bareMetalHosts:
        - serverID: "1"
          privateIP: 10.0.1.1
          wwns:
            - eui.old-1
        - serverID: "2"
          privateIP: 10.0.1.2
          wwns:
            - eui.old-2
      zfs:
        size: 220
  nodeGroups:
    hcloud: []
    bareMetal:
      - name: storage
        labels: {}
        bareMetalHosts:
          - serverID: "9"
            privateIP: 10.0.1.9
            wwns:
              - eui.old-9
`

// useBareMetal makes the test cluster a bare-metal one: server 2 of kubeaid-config is replaced by 3 in
// general.yaml.
func useBareMetal(t *testing.T) (*fakeRobot, bareMetalLayout) {
	t.Helper()
	config.ParsedGeneralConfig.Cloud.Hetzner = &config.HetznerConfig{
		Mode: constants.HetznerModeBareMetal,
		ControlPlane: config.HetznerControlPlane{BareMetal: &config.HetznerBareMetalControlPlane{
			Endpoint: config.HetznerBareMetalControlPlaneEndpoint{IsFailoverIP: true, Host: "192.0.2.1"},
			BareMetalHosts: []*config.HetznerBareMetalHost{
				{ServerID: "1", PrivateIP: "10.0.1.1"}, {ServerID: "3", PrivateIP: "10.0.1.3"},
			},
		}},
		NodeGroups: config.HetznerNodeGroups{BareMetal: []*config.HetznerBareMetalNodeGroup{{
			NodeGroup:      config.NodeGroup{Name: "storage"},
			BareMetalHosts: []*config.HetznerBareMetalHost{{ServerID: "9", PrivateIP: "10.0.1.9", WWNs: []string{"eui.old-9"}}},
		}}},
	}
	robot := &fakeRobot{servers: map[string]string{"1": "198.51.100.1", "2": "198.51.100.2", "3": "198.51.100.3", "9": "198.51.100.9"}}
	bareMetalCloudFn = func() (bareMetalCloud, error) { return robot, nil }

	layout, err := readBareMetalLayout(writeValuesFiles(t, map[string]string{"values-capi-cluster.yaml": oldBareMetalValues}))
	require.NoError(t, err)
	readClusterFolderFn = func(context.Context) (clusterFolder, error) { return clusterFolder{bareMetal: layout}, nil }
	return robot, layout
}

func rebuildAsking(t *testing.T, messages *[]string) string {
	t.Helper()
	return runStopping(t, messages, func() {
		RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery)})
	})
}

// useBareMetalWithoutDatabases runs recover on a bare-metal cluster and records the commits among what
// happens to the servers.
func useBareMetalWithoutDatabases(t *testing.T) (*[]string, *[]BootstrapClusterArgs, *fakeRobot) {
	t.Helper()
	messages, bootstraps, _ := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	config.ParsedGeneralConfig.Cluster.Type = constants.ClusterTypeWorkload
	config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups = nil
	robot, _ := useBareMetal(t)
	savedAnswers := mainClusterAnswersFn
	t.Cleanup(func() { mainClusterAnswersFn = savedAnswers })
	mainClusterAnswersFn = func(context.Context) bool { return false }
	runningClusterServersFn = func(context.Context, string) ([]string, error) {
		t.Fatal("bare metal has no Hetzner cloud account to ask")
		return nil, nil
	}
	commitToKubeAidConfigFn = func(_ context.Context, _ bool, message string, _ clusterFolderChange) error {
		robot.did = append(robot.did, message)
		return nil
	}
	return messages, bootstraps, robot
}

func TestRecoverBareMetalStopsTheOldServersFirst(t *testing.T) {
	messages, bootstraps, robot := useBareMetalWithoutDatabases(t)
	askTypedClusterName = func(string) error {
		robot.did = append(robot.did, "confirmed")
		return nil
	}

	assert.Empty(t, rebuildAsking(t, messages))

	assert.Equal(t, []string{"confirmed", "rescue 1 3 9 2", "wipe 1 3 9", "disks", "recovery settings"}, robot.did)
	require.Len(t, *bootstraps, 1)
	(*bootstraps)[0].AfterAppsUp(context.Background())
	assert.Equal(t, "back to normal after the recovery", robot.did[len(robot.did)-1], "the plan is removed again")
}

func TestRecoverBareMetalStops(t *testing.T) {
	testCases := []struct {
		name    string
		breakIt func(*fakeRobot)
		did     []string
		want    []string
	}{
		{
			"a server doesn't stop", func(r *fakeRobot) { r.stopErr = errors.New("server 2: timed out") },
			[]string{"rescue 1 3 9 2"},
			[]string{"server 2: timed out", "No disk was wiped"},
		},
		{
			"a disk isn't wiped", func(r *fakeRobot) { r.wipeErr = errors.New("server 1: busy") },
			[]string{"rescue 1 3 9 2", "wipe 1 3 9"},
			[]string{"server 1: busy", "The backups are untouched"},
		},
		{
			"no disks for the system", func(r *fakeRobot) { r.disksErr = errors.New("one disk") },
			[]string{"rescue 1 3 9 2", "wipe 1 3 9", "disks"},
			[]string{"one disk", "The disks are wiped"},
		},
		{
			"Robot doesn't have a server", func(r *fakeRobot) { delete(r.servers, "3") },
			nil,
			[]string{"doesn't have 1 server of general.yaml: 3", "Nothing was changed"},
		},
		{
			"the node groups differ",
			func(*fakeRobot) { config.ParsedGeneralConfig.Cloud.Hetzner.NodeGroups.BareMetal[0].Name = "other" },
			nil,
			[]string{"the same bare-metal node groups", "Nothing was changed"},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			messages, bootstraps, robot := useBareMetalWithoutDatabases(t)
			testCase.breakIt(robot)
			askTypedClusterName = func(string) error { return nil }

			report := rebuildAsking(t, messages)

			for _, want := range testCase.want {
				assert.Contains(t, report, want)
			}
			assert.Equal(t, testCase.did, robot.did)
			assert.Empty(t, *bootstraps)
		})
	}
}

// Without a question, a mistyped command would wipe a cluster that's fine.
func TestBareMetalServersInUseAreNotWiped(t *testing.T) {
	saved := mainClusterAnswersFn
	t.Cleanup(func() { mainClusterAnswersFn = saved })

	mainClusterAnswersFn = func(context.Context) bool { return true }
	assert.Contains(t, wipeRefusal(context.Background()), "still answers")

	mainClusterAnswersFn = func(context.Context) bool { return false }
	assert.Empty(t, wipeRefusal(context.Background()))

	// --yes doesn't skip typing the cluster's name.
	messages, bootstraps, robot := useBareMetalWithoutDatabases(t)
	askTypedClusterName = func(string) error { return huh.ErrUserAborted }
	stubCancel(t)
	got := runStopping(t, messages, func() {
		RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery), Yes: true})
	})
	assert.Contains(t, got, "Nothing was changed")
	assert.Empty(t, robot.did)
	assert.Empty(t, *bootstraps)
}

// Once the settings are merged, the servers may run the new cluster.
func TestRecoverBareMetalCarriesOnWithoutTouchingTheServers(t *testing.T) {
	messages, bootstraps, robot := useBareMetalWithoutDatabases(t)
	askTypedClusterName = func(string) error { return nil }
	readUnfinishedPlanFn = func(_ context.Context, kind recoverKind) (*recoveryPlan, error) {
		return &recoveryPlan{Cluster: "demo-cluster", Kind: string(kind)}, nil
	}

	assert.Empty(t, rebuildAsking(t, messages))

	assert.Equal(t, []string{"recovery settings"}, robot.did)
	assert.Len(t, *bootstraps, 1)
}

func TestOldServersGoneFromRobot(t *testing.T) {
	setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	robot, layout := useBareMetal(t)
	delete(robot.servers, "2")

	servers, refusal := findBareMetalServers(layout)
	assert.Empty(t, refusal)
	assert.Equal(t, "1 3 9", robotIDs(servers.reinstalled))
	assert.Empty(t, servers.retired)
}

func TestBareMetalScreens(t *testing.T) {
	setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	_, layout := useBareMetal(t)
	scope := newRecoveryScope(nil, nil, clusterFolder{bareMetal: layout})
	var refusal string
	scope.bareMetal, refusal = findBareMetalServers(layout)
	require.Empty(t, refusal)

	overview := strings.Join(scope.overviewLines(ui.BoxContentWidth()), "\n")
	t.Log("\n" + overview)
	assert.Contains(t, overview, "its bare-metal servers are stopped once you confirm")
	assert.Contains(t, overview, "reinstalled: 2 control plane, 1 worker")
	assert.NotContains(t, overview, "no servers running")

	box := strings.Join(scope.planLines(recoveryPlan{}, false, mustUTC(t, "2026-12-23T20:41:07Z"), 60), "\n")
	t.Log("\n" + box)
	flat := strings.Join(strings.Fields(box), " ")
	assert.Contains(t, flat, "Every disk is wiped on 1 (node-1, 198.51.100.1), 3 (node-3, 198.51.100.3), 9 (node-9, 198.51.100.9)")
	assert.Contains(t, flat, "but keep their disks: 2 (node-2, 198.51.100.2). Cancel or wipe them")
	assert.Contains(t, flat, "The servers are installed")
	assertFitsScreen(t, box)
	assert.Contains(t, rebuildWarning(), "wipes the disks")
}

func TestBareMetalSettings(t *testing.T) {
	setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	robot, _ := useBareMetal(t)
	controlPlane := config.ParsedGeneralConfig.Cloud.Hetzner.ControlPlane.BareMetal
	controlPlane.Endpoint.Host = "192.0.2.7"
	require.NoError(t, robot.FindOSDisks(t.Context()))

	clusterDir := writeValuesFiles(t, map[string]string{
		"values-capi-cluster.yaml":         oldBareMetalValues,
		"values-hetzner-robot.yaml":        "failoverIP: 192.0.2.1\n",
		"values-kubelet-csr-approver.yaml": "kubelet-csr-approver:\n  providerIpPrefixes: \"10.0.1.0/24,198.51.100.1/32,198.51.100.2/32\"\n",
		"values-cilium.yaml":               "hostNetworkPolicy:\n  enabled: true\n  apiserverSourceCIDRs:\n    - 203.0.113.0/24\n    - 198.51.100.2/32\n",
	})
	general := "cloud:\n  hetzner:\n    controlPlane:\n      bareMetal:\n        endpoint:\n          isFailoverIP: true\n          host: 192.0.2.1\n" +
		"        bareMetalHosts:\n          - serverID: \"2\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(clusterDir, generalConfigCopyFile), []byte(general), 0o600))

	servers, _, err := robot.FindRobotServers([]string{"1", "3", "9"})
	require.NoError(t, err)
	change := bareMetalSettings(bareMetalServers{reinstalled: servers}, recoverySettings(recoveryPlan{Cluster: "demo-cluster"}))
	require.NoError(t, change(t.Context(), clusterDir, "", nil))

	read := func(name string) string {
		contents, err := os.ReadFile(filepath.Join(clusterDir, name))
		require.NoError(t, err)
		return string(contents)
	}
	capi := read(capiClusterValuesFile)
	t.Log("\n" + capi)
	layout, err := readBareMetalLayout(clusterDir)
	require.NoError(t, err)
	assert.True(t, slices.EqualFunc(layout.hosts()[controlPlaneHosts], []bareMetalHost{
		{"1", "10.0.1.1", []string{"eui.new-1"}}, {"3", "10.0.1.3", []string{"eui.new-3"}},
	}, bareMetalHost.equal))
	assert.Equal(t, "192.0.2.7", layout.Hetzner.ControlPlane.BareMetal.Endpoint.Host)
	assert.Contains(t, capi, "wipeDisks: false", "a wipe setting in git could erase the disks in a later upgrade")
	assert.Contains(t, capi, "eui.old-9", "a server that stays keeps its entry")
	assert.Contains(t, capi, "size: 220")

	assert.Contains(t, read(hetznerRobotValuesFile), "192.0.2.7")
	assert.Contains(t, read(csrApproverValuesFile), `"10.0.1.0/24,198.51.100.1/32,198.51.100.3/32,198.51.100.9/32"`)
	var cilium struct {
		HostNetworkPolicy struct {
			Sources []string `yaml:"apiserverSourceCIDRs"`
		} `yaml:"hostNetworkPolicy"`
	}
	require.NoError(t, yaml.Unmarshal([]byte(read(ciliumAppValuesFile)), &cilium))
	assert.Equal(t, []string{"203.0.113.0/24", "198.51.100.1/32", "198.51.100.3/32", "198.51.100.9/32"}, cilium.HostNetworkPolicy.Sources)
	assert.Contains(t, read(generalConfigCopyFile), "192.0.2.7")
	assert.NotContains(t, read(generalConfigCopyFile), `"2"`)
	assert.FileExists(t, filepath.Join(clusterDir, recoveryPlanFile), "a rerun must know that the servers were stopped")
}
