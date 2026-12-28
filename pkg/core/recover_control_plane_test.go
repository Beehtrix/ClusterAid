// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

const etcdTestManifest = `apiVersion: v1
kind: Pod
metadata:
  name: etcd
spec:
  containers:
  - command:
    - etcd
    - --data-dir=/var/lib/etcd
    - --initial-advertise-peer-urls=https://%[2]s:2380
    - --initial-cluster=%[1]s=https://%[2]s:2380
    - --name=%[1]s
    image: registry.k8s.io/etcd:3.6.8-0
    name: etcd
`

// etcdWorld is a control plane of fake nodes, and what the run did to it, in order.
type etcdWorld struct {
	nodes  []*controlPlaneNode
	bucket *fakeBucket
	events []string
	// members is the restored etcd, by node name: true for a learner.
	members map[string]bool
	files   map[string]string
	fail    map[string]error
	found   map[string]string
}

type fakeNodeShell struct {
	world *etcdWorld
	name  string
}

func (s fakeNodeShell) Close() error { return nil }

func (s fakeNodeShell) run(function string, variables map[string]string, stdin io.Reader) (string, error) {
	w, event := s.world, s.name+" "+function
	if function == "inspect" {
		return w.found[s.name], nil
	}
	if function == "receive" || function == "start_joining" {
		content, err := io.ReadAll(stdin)
		if err != nil {
			return "", err
		}
		w.files[s.name+" "+variables["FILE"]] = string(content)
	}
	if function != "members" && function != "old_data" {
		w.events = append(w.events, event)
	}
	if err := w.fail[event]; err != nil {
		return "", err
	}
	switch function {
	case "add_learner":
		w.members[variables["NAME"]] = true
	case "promote":
		for i, node := range w.nodes {
			if fmt.Sprintf("%x", 1000+i) == variables["MEMBER"] {
				w.members[node.name] = false
			}
		}
	case "old_data":
		return variables["ASIDE_DIR"] + "\n", nil
	case "members":
		var list etcdMemberList
		for i, node := range w.nodes {
			learner, ok := w.members[node.name]
			if !ok {
				continue
			}
			list.Members = append(list.Members, struct {
				ID        uint64   `json:"ID"`
				Name      string   `json:"name"`
				PeerURLs  []string `json:"peerURLs"`
				IsLearner bool     `json:"isLearner"`
			}{uint64(1000 + i), node.name, []string{fmt.Sprintf("https://10.0.0.%d:2380", i+1)}, learner})
		}
		output, err := json.Marshal(list)
		return string(output), err
	}
	return "", nil
}

func (w *etcdWorld) finds(node int, quorum, more string) {
	name := w.nodes[node].name
	manifest := fmt.Sprintf(etcdTestManifest, name, fmt.Sprintf("10.0.0.%d", node+1))
	w.found[name] = "missing=\nmanifest=" + base64.StdEncoding.EncodeToString([]byte(manifest)) + "\nquorum=" + quorum + "\n" + more
}

func (w *etcdWorld) did(event string) bool { return slices.Contains(w.events, event) }

func setUpEtcdTest(t *testing.T) (*etcdWorld, *[]string) {
	t.Helper()
	messages, _, _ := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	savedLog := globals.LogFilePath
	t.Cleanup(func() { globals.LogFilePath = savedLog })
	globals.LogFilePath = filepath.Join(t.TempDir(), "recover.log")

	w := &etcdWorld{
		bucket:  etcdTestBucket("Full-00000000-00000100-1796466000", "Incr-00000101-00000120-1796466060"),
		members: map[string]bool{"cp-1": false}, files: map[string]string{}, fail: map[string]error{}, found: map[string]string{},
	}
	for i, name := range []string{"cp-1", "cp-2", "cp-3"} {
		w.nodes = append(w.nodes, &controlPlaneNode{
			name: name, address: fmt.Sprintf("203.0.113.%d", i+1), powerKnown: true, shell: fakeNodeShell{w, name},
		})
		w.finds(i, "no", "")
	}

	savedNodes, savedAddress, savedRead, savedClient := controlPlaneNodesFn, keepAPIAddressFn, readEtcdBackupsFn, etcdBucketClientFn
	savedWhere, savedPoint, savedNode := askEtcdBackups, askEtcdRestorePoint, askRestoreNode
	savedConfirm, savedAgain := askControlPlaneConfirm, askChooseAgain
	t.Cleanup(func() {
		controlPlaneNodesFn, keepAPIAddressFn, readEtcdBackupsFn, etcdBucketClientFn = savedNodes, savedAddress, savedRead, savedClient
		askEtcdBackups, askEtcdRestorePoint, askRestoreNode = savedWhere, savedPoint, savedNode
		askControlPlaneConfirm, askChooseAgain = savedConfirm, savedAgain
	})
	controlPlaneNodesFn = func(context.Context) ([]*controlPlaneNode, error) { return w.nodes, nil }
	keepAPIAddressFn = func(_ context.Context, addresses []string) error {
		w.events = append(w.events, "address "+strings.Join(addresses, " "))
		return nil
	}
	readEtcdBackupsFn = func(context.Context) (etcdBackups, error) { return parseEtcdBackups([]byte("s3: {bucket: b}")) }
	etcdBucketClientFn = func(etcdBackups, config.S3Credentials) awsServices.S3API { return w.bucket }
	askEtcdBackups = func(*etcdBackups, *config.S3Credentials, string) error { return nil }
	askEtcdRestorePoint = func([]etcdRestorePoint) (int, error) { return 0, nil }
	askRestoreNode = func([]*controlPlaneNode) (int, error) { return 0, nil }
	askControlPlaneConfirm = func(string) error { w.events = append(w.events, "confirm"); return nil }
	askChooseAgain = func() (bool, error) { t.Fatal("asked about an unfinished restore"); return false, nil }
	return w, messages
}

func (w *etcdWorld) run(t *testing.T, messages *[]string) string {
	t.Helper()
	return runStopping(t, messages, func() {
		RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindControlPlane)})
	})
}

func TestRecoverControlPlane(t *testing.T) {
	w, messages := setUpEtcdTest(t)
	assert.Empty(t, w.run(t, messages))

	assert.Equal(t, []string{
		"confirm",
		"cp-1 forget_earlier_run", "cp-2 forget_earlier_run", "cp-3 forget_earlier_run",
		"cp-1 receive", "cp-1 receive", "cp-1 get_tools", "cp-1 build",
		"cp-1 stop_control_plane", "cp-2 stop_control_plane", "cp-3 stop_control_plane",
		"cp-1 receive", "cp-1 swap_in", "cp-1 start_restored",
		"cp-2 stop_control_plane", "cp-2 move_aside", "cp-1 add_learner", "cp-2 start_joining", "cp-1 promote", "cp-2 wait_for_quorum",
		"cp-3 stop_control_plane", "cp-3 move_aside", "cp-1 add_learner", "cp-3 start_joining", "cp-1 promote", "cp-3 wait_for_quorum",
		"cp-1 start_api_server", "cp-2 start_api_server", "cp-3 start_api_server",
		"address 203.0.113.1 203.0.113.2 203.0.113.3",
		"cp-2 finish", "cp-3 finish", "cp-1 finish",
	}, w.events)
	assert.Equal(t, "content of Full-00000000-00000100-1796466000", w.files["cp-1 snapshots/etcd/v2/Full-00000000-00000100-1796466000"])
	assert.Contains(t, w.files["cp-3 "], "- --initial-cluster=cp-1=https://10.0.0.1:2380,cp-2=https://10.0.0.2:2380,cp-3=https://10.0.0.3:2380\n"+
		"    - --initial-cluster-state=existing\n")

	report := savedReport(t)
	t.Log("\n" + report)
	assert.Contains(t, report, "control plane is back")
	assert.Contains(t, report, "cp-2: /var/lib/etcd.before-restore-")
}

// Nothing may change on a node in any of these.
func TestRecoverControlPlaneRefuses(t *testing.T) {
	lost := func(w *etcdWorld, node int, off bool) { w.nodes[node].shell, w.nodes[node].off = nil, off }
	for name, test := range map[string]struct {
		arrange func(w *etcdWorld)
		want    []string
	}{
		"etcd with quorum": {
			func(w *etcdWorld) { w.finds(0, "yes", ""); w.finds(1, "yes", ""); lost(w, 2, true) },
			[]string{"etcd still has quorum (2 of 3 members answer)", "Replace the broken control-plane node instead"},
		},
		"an answer that isn't clear": {
			func(w *etcdWorld) { w.finds(1, "unknown (curl exit 60)", "") },
			[]string{"cp-2", "curl exit 60", "expired certificate"},
		},
		"a server that runs but doesn't answer": {
			func(w *etcdWorld) { lost(w, 1, false) },
			[]string{"Can't reach cp-2", "power it off"},
		},
		"no disk that survived": {
			func(w *etcdWorld) {
				w.found["cp-1"] = "missing= ca.key\nquorum=no\n"
				lost(w, 1, true)
				lost(w, 2, true)
			},
			[]string{"the CA is gone too", "--kind disaster-recovery"},
		},
		"no server at all": {
			func(w *etcdWorld) { w.nodes = nil },
			[]string{"No control-plane node", "--kind disaster-recovery"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, messages := setUpEtcdTest(t)
			test.arrange(w)
			message := w.run(t, messages)
			for _, want := range append(test.want, "Nothing was changed") {
				assert.Contains(t, message, want)
			}
			assert.Empty(t, w.events)
		})
	}

	t.Run("without a terminal", func(t *testing.T) {
		w, messages := setUpEtcdTest(t)
		stdinIsTerminal = func() bool { return false }
		assert.Contains(t, w.run(t, messages), "Nothing was changed. Run recover in a terminal.")
		assert.Empty(t, w.events)
	})

	t.Run("--yes still has the cluster's name typed", func(t *testing.T) {
		w, messages := setUpEtcdTest(t)
		assert.Empty(t, runStopping(t, messages, func() {
			RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindControlPlane), Yes: true})
		}))
		require.NotEmpty(t, w.events)
		assert.Equal(t, "confirm", w.events[0])
	})

	t.Run("cancelled at the cluster's name", func(t *testing.T) {
		w, messages := setUpEtcdTest(t)
		cancelled := stubCancel(t)
		askControlPlaneConfirm = func(string) error { return huh.ErrUserAborted }
		assert.Empty(t, w.run(t, messages))
		assert.Equal(t, 1, *cancelled)
		assert.Empty(t, w.events)
	})
}

func TestControlPlaneRefusal(t *testing.T) {
	saved := globals.CloudProviderName
	t.Cleanup(func() { globals.CloudProviderName = saved })
	setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	for provider, want := range map[string]string{
		constants.CloudProviderHetzner: "",
		constants.CloudProviderLocal:   "doesn't support local clusters",
		constants.CloudProviderAWS:     etcdBackupGuide,
	} {
		globals.CloudProviderName = provider
		if want == "" {
			assert.Empty(t, controlPlaneRefusal())
			continue
		}
		assert.Contains(t, controlPlaneRefusal(), want)
		assert.Contains(t, controlPlaneRefusal(), "Nothing was changed")
	}
}

// A snapshot that can't be restored is found out while the old members still run.
func TestRecoverControlPlaneStopsNothingForABadSnapshot(t *testing.T) {
	w, messages := setUpEtcdTest(t)
	w.fail["cp-1 build"] = errors.New("etcdbrctl restored nothing")
	message := w.run(t, messages)
	assert.Contains(t, message, "etcdbrctl restored nothing")
	assert.Contains(t, message, "This run stopped nothing and moved no data")
	assert.False(t, w.did("cp-1 stop_control_plane"))
}

// No member may still run when the snapshot goes in.
func TestRecoverControlPlaneNeedsEveryMemberStopped(t *testing.T) {
	w, messages := setUpEtcdTest(t)
	w.fail["cp-3 stop_control_plane"] = errors.New("etcd still runs")
	message := w.run(t, messages)
	assert.Contains(t, message, "cp-3: etcd still runs")
	assert.Contains(t, message, "it starts again from the snapshots")
	assert.False(t, w.did("cp-1 swap_in"))
}

func TestRecoverControlPlaneGoesOnWithoutANodeThatFails(t *testing.T) {
	w, messages := setUpEtcdTest(t)
	w.fail["cp-2 start_joining"] = errors.New("no space left")
	w.run(t, messages)
	assert.True(t, w.did("cp-3 start_api_server"))
	assert.False(t, w.did("cp-2 start_api_server"))
	assert.False(t, w.did("cp-1 finish"), "the plan stays for the next run")
	report := savedReport(t)
	t.Log("\n" + report)
	assert.Contains(t, report, "not everything is back")
	assert.Contains(t, report, "no space left")
	assert.Contains(t, report, "--kind control-plane")
}

func earlierEtcdPlan(t *testing.T) string {
	t.Helper()
	plan, err := json.Marshal(etcdRestorePlan{ID: "20261201-100000", Node: "cp-1", At: time.Unix(1796466060, 0).UTC()})
	require.NoError(t, err)
	return "restored=yes\nplan=" + base64.StdEncoding.EncodeToString(plan) + "\n"
}

// The restored etcd has quorum, which must not stop the run that finishes the job.
func TestRecoverControlPlaneCarriesOn(t *testing.T) {
	w, messages := setUpEtcdTest(t)
	w.finds(0, "yes", earlierEtcdPlan(t))
	w.finds(1, "yes", "")
	w.members["cp-2"] = false
	askEtcdRestorePoint = func([]etcdRestorePoint) (int, error) { t.Fatal("asked for a snapshot"); return 0, nil }

	assert.Empty(t, w.run(t, messages))
	assert.Equal(t, []string{
		"confirm", "cp-1 start_restored",
		"cp-2 wait_for_quorum",
		"cp-3 stop_control_plane", "cp-3 move_aside", "cp-1 add_learner", "cp-3 start_joining", "cp-1 promote", "cp-3 wait_for_quorum",
		"cp-1 start_api_server", "cp-2 start_api_server", "cp-3 start_api_server",
		"address 203.0.113.1 203.0.113.2 203.0.113.3", "cp-2 finish", "cp-3 finish", "cp-1 finish",
	}, w.events)
}

func TestRecoverControlPlaneChoosesAgain(t *testing.T) {
	w, messages := setUpEtcdTest(t)
	w.finds(0, "no", earlierEtcdPlan(t))
	askChooseAgain = func() (bool, error) { return true, nil }
	assert.Empty(t, w.run(t, messages))
	assert.True(t, w.did("cp-1 build"))
	assert.NotContains(t, w.files["cp-1 plan.json"], "20261201-100000")
}

func TestControlPlaneScreens(t *testing.T) {
	w, _ := setUpEtcdTest(t)
	w.nodes[2].shell, w.nodes[2].powerKnown = nil, false
	for _, node := range w.nodes[:2] {
		require.NoError(t, node.inspect())
	}
	screen := strings.Join(controlPlaneLines(w.nodes), "\n")
	t.Log("\n" + screen)
	assert.Contains(t, screen, "no answer over SSH")
	assertFitsScreen(t, screen)

	picked := 0
	assertFitsScreen(t, focusedView(restoreNodeQuestion(w.nodes[:2], &picked)))

	// A server's name is the cluster's with an ending from Cluster API.
	const fingerprint = "SHA256:nHtskNxJ2mUUz2Hx8Fj8RMgOWlla93aQ+ieGUCzuvKs"
	w.nodes[0].name, w.nodes[0].fingerprint = "production-control-plane-x7k2p", fingerprint
	restore := newEtcdRestore(etcdRestorePlan{ID: "1", At: time.Unix(1796466060, 0).UTC()}, w.nodes[0], w.nodes)
	plan := strings.Join(restore.planLines(w.nodes, time.Unix(1796470000, 0)), "\n")
	t.Log("\n" + plan)
	assert.Contains(t, plan, "You lose")
	assert.Contains(t, plan, "Keep off")
	assert.Contains(t, plan, fingerprint)
	assertFitsScreen(t, plan)

	keys := config.S3Credentials{}
	for _, field := range etcdBackupsQuestions(&etcdBackups{}, &keys, "") {
		assertFitsScreen(t, field.View())
	}
}

func TestNodeCommand(t *testing.T) {
	output, err := exec.Command("sh", "-c", nodeCommand(`echo "$NAME"`, map[string]string{"NAME": "it's $HOME"})).CombinedOutput() //nolint:gosec // The command is the one under test.
	require.NoError(t, err, string(output))
	assert.Equal(t, "it's $HOME\n", string(output))
	assert.EqualError(t, nodeError("noise\nno space left\n", errors.New("exit 1")), "no space left")
}
