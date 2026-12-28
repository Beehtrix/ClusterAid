// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	veleroV1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	appsV1 "k8s.io/api/apps/v1"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

// fileCopy is what the backup "daily" says about a disk it copied file by file.
func fileCopy(namespace, pod, volume, pvc string) *veleroV1.PodVolumeBackup {
	backup := &veleroV1.PodVolumeBackup{ObjectMeta: veleroMeta("daily-" + pod + "-" + volume)}
	backup.Labels = map[string]string{veleroV1.BackupNameLabel: "daily"}
	if pvc != "" {
		backup.Annotations = map[string]string{"velero.io/pvc-name": pvc}
	}
	backup.Spec.Pod = coreV1.ObjectReference{Kind: "Pod", Namespace: namespace, Name: pod}
	backup.Spec.Volume = volume
	backup.Status.Phase = veleroV1.PodVolumeBackupPhaseCompleted
	backup.Status.SnapshotID = "k1234"
	return backup
}

func fileRestore(namespace, pod, volume string, phase veleroV1.PodVolumeRestorePhase) *veleroV1.PodVolumeRestore {
	restore := &veleroV1.PodVolumeRestore{ObjectMeta: veleroMeta("daily-" + pod + "-" + volume)}
	restore.Labels = map[string]string{veleroV1.RestoreNameLabel: "daily"}
	restore.Spec.Pod = coreV1.ObjectReference{Kind: "Pod", Namespace: namespace, Name: pod}
	restore.Spec.Volume = volume
	restore.Status.Phase = phase
	return restore
}

func claim(namespace, name string) *coreV1.PersistentVolumeClaim {
	return &coreV1.PersistentVolumeClaim{ObjectMeta: metaV1.ObjectMeta{Namespace: namespace, Name: name}}
}

func nodeAgent(ready int32) *appsV1.DaemonSet {
	return &appsV1.DaemonSet{ObjectMeta: veleroMeta("node-agent"), Status: appsV1.DaemonSetStatus{NumberReady: ready}}
}

func restoredPod(namespace, name string) *coreV1.Pod {
	return &coreV1.Pod{ObjectMeta: metaV1.ObjectMeta{
		Namespace: namespace, Name: name, Labels: map[string]string{veleroV1.RestoreNameLabel: "daily"},
	}}
}

// applyRules does to a pod what Velero's resource modifiers do: every rule is matched against the pod
// as it was, and a failed test leaves the pod as it is.
func applyRules(t *testing.T, rulesYAML string, pod *coreV1.Pod) *coreV1.Pod {
	t.Helper()
	var modifiers podModifiers
	require.NoError(t, yaml.UnmarshalStrict([]byte(rulesYAML), &modifiers))
	assert.Equal(t, "v1", modifiers.Version)

	document, err := json.Marshal(pod)
	require.NoError(t, err)
	for _, rule := range modifiers.Rules {
		conditions := rule.Conditions
		assert.Equal(t, "pods", conditions.GroupResource)
		if len(conditions.Namespaces) > 0 && conditions.Namespaces[0] != pod.Namespace {
			continue
		}
		if conditions.ResourceNameRegex != "" {
			if conditions.ResourceNameRegex != "^"+pod.Name+"$" || pod.Spec.InitContainers[0].Name != "restore-wait" {
				continue
			}
		}
		var operations []string
		for _, patch := range rule.Patches {
			value := patch.Value
			if value == "" {
				value = `""`
			}
			operations = append(operations, fmt.Sprintf(`{"op": %q, "from": %q, "path": %q, "value": %s}`,
				patch.Operation, patch.From, patch.Path, value))
		}
		decoded, err := jsonpatch.DecodePatch([]byte("[" + strings.Join(operations, ",") + "]"))
		require.NoError(t, err)
		changed, err := decoded.Apply(document)
		if err != nil {
			require.ErrorIs(t, err, jsonpatch.ErrTestFailed)
			continue
		}
		document = changed
	}
	changed := &coreV1.Pod{}
	require.NoError(t, yaml.UnmarshalStrict(document, changed), "nothing may be left that a pod doesn't have")
	return changed
}

func appPod(name string) *coreV1.Pod {
	return &coreV1.Pod{
		ObjectMeta: metaV1.ObjectMeta{
			Namespace: "grafana", Name: name, Labels: map[string]string{"app": "grafana"},
			Annotations: map[string]string{"post.hook.restore.velero.io/command": "write-something"},
		},
		Spec: coreV1.PodSpec{
			ServiceAccountName: "grafana", PriorityClassName: "high",
			NodeSelector:   map[string]string{"disk": "fast"},
			InitContainers: []coreV1.Container{{Name: "migrate", Image: "grafana:1"}},
			Containers:     []coreV1.Container{{Name: "grafana", Image: "grafana:1"}},
			Volumes: []coreV1.Volume{
				{Name: "login", VolumeSource: coreV1.VolumeSource{Secret: &coreV1.SecretVolumeSource{SecretName: "not-there-yet"}}},
			},
		},
	}
}

// The pod that receives the files runs nothing of the app, and belongs to nothing.
func TestPodModifiersKeepTheAppAway(t *testing.T) {
	t.Parallel()
	rules, err := renderPodModifiers([]veleroV1.PodVolumeBackup{
		*fileCopy("grafana", "grafana-0", "storage", "grafana-data"), *fileCopy("grafana", "grafana-0", "tmp", ""),
	})
	require.NoError(t, err)

	pod := appPod("grafana-0")
	waiter := coreV1.Container{Name: "restore-wait", Image: "velero/velero:v1.18.5", Args: []string{"restore-uid"}}
	pod.Spec.InitContainers = append([]coreV1.Container{waiter}, pod.Spec.InitContainers...)
	got := applyRules(t, rules, pod)

	assert.Equal(t, "grafana-0", got.Name, "Velero finds the copy by the pod's name")
	assert.Empty(t, got.Labels, "with its labels, a StatefulSet would adopt it")
	assert.Empty(t, got.Annotations, "Velero runs the hooks in them")
	assert.Equal(t, []coreV1.Container{waiter}, got.Spec.InitContainers)
	require.Len(t, got.Spec.Containers, 1)
	assert.Equal(t, waiter.Image, got.Spec.Containers[0].Image)
	assert.Empty(t, got.Spec.Containers[0].VolumeMounts)
	assert.Empty(t, got.Spec.ServiceAccountName)
	assert.Empty(t, got.Spec.PriorityClassName)
	assert.Empty(t, got.Spec.SchedulingGates)
	assert.Equal(t, coreV1.RestartPolicyNever, got.Spec.RestartPolicy)
	assert.Equal(t, map[string]string{"disk": "fast"}, got.Spec.NodeSelector, "the disk is made where the app can use it")
	require.Len(t, got.Spec.Volumes, 2)
	assert.Equal(t, "grafana-data", got.Spec.Volumes[0].PersistentVolumeClaim.ClaimName)
	assert.NotNil(t, got.Spec.Volumes[1].EmptyDir)
}

// Velero can't restore only some of a namespace's pods, so the others never start.
func TestPodModifiersHoldTheOtherPods(t *testing.T) {
	t.Parallel()
	rules, err := renderPodModifiers([]veleroV1.PodVolumeBackup{*fileCopy("grafana", "grafana-0", "storage", "grafana-data")})
	require.NoError(t, err)

	first, second := applyRules(t, rules, appPod("renderer-1")), applyRules(t, rules, appPod("renderer-2"))
	assert.Equal(t, first, second, "one pod stands in for all of them")
	assert.NotEmpty(t, first.Spec.SchedulingGates)
	assert.Empty(t, first.Labels)
	assert.Empty(t, first.Spec.Volumes)
	assert.Empty(t, first.Spec.InitContainers)
	assert.NotContains(t, first.Spec.Containers[0].Image, "grafana")
	require.NotNil(t, first.Spec.Containers[0].SecurityContext, "a restricted namespace would refuse the pod")
	assert.True(t, *first.Spec.Containers[0].SecurityContext.RunAsNonRoot)
}

//nolint:paralleltest // It shortens the package's waits.
func TestRestoreDisksWithFileCopies(t *testing.T) {
	completed := veleroV1.RestoreStatus{Phase: veleroV1.RestorePhaseCompleted}
	objects := func(more ...client.Object) []client.Object {
		return append([]client.Object{
			syncedLocation(), veleroBackup("daily", -time.Hour, veleroV1.BackupPhaseCompleted),
			fileCopy("grafana", "grafana-0", "storage", "grafana-data"), fileCopy("grafana", "grafana-0", "tmp", ""),
			fileCopy("shop", "shop-pgsql-1", "pgdata", "shop-pgsql-1"), claim("grafana", "grafana-data"),
		}, more...)
	}
	podsLeft := func(t *testing.T, cl client.Client) []string {
		t.Helper()
		pods := &coreV1.PodList{}
		require.NoError(t, cl.List(context.Background(), pods))
		var names []string
		for _, pod := range pods.Items {
			names = append(names, pod.Name)
		}
		return names
	}
	unrelated := &coreV1.Pod{ObjectMeta: metaV1.ObjectMeta{Namespace: "grafana", Name: "unrelated"}}

	t.Run("they come back, and no pod stays", func(t *testing.T) {
		cl := veleroCluster(t, completed, objects(nodeAgent(1), unrelated, restoredPod("grafana", "grafana-0"),
			fileRestore("grafana", "grafana-0", "storage", veleroV1.PodVolumeRestorePhaseCompleted))...)

		disks, err := RestoreDisks(context.Background(), cl, DiskBackup{Name: "daily", Namespaces: []string{"grafana"}})
		require.NoError(t, err)
		assert.Empty(t, disks.FilesMissing, "Postgres has its own backups, and tmp is no disk")
		assert.Equal(t, []string{"unrelated"}, podsLeft(t, cl))

		spec := restoresIn(t, cl)[0].Spec
		assert.Contains(t, spec.IncludedResources, "pods")
		assert.Equal(t, []string{"grafana"}, spec.IncludedNamespaces)
		assert.True(t, *spec.IncludeClusterResources, "native snapshots and storage classes are cluster-wide")
		require.NotNil(t, spec.ResourceModifier)
		assert.Equal(t, "ConfigMap", spec.ResourceModifier.Kind)
		rules := &coreV1.ConfigMap{}
		err = cl.Get(context.Background(), client.ObjectKey{Namespace: constants.NamespaceVelero, Name: spec.ResourceModifier.Name}, rules)
		require.NoError(t, err)
		assert.Len(t, rules.Data, 1, "Velero refuses more")
	})

	t.Run("without the node agent they're left out", func(t *testing.T) {
		cl := veleroCluster(t, completed, objects()...)
		disks, err := RestoreDisks(context.Background(), cl, DiskBackup{Name: "daily"})
		require.NoError(t, err)
		assert.Equal(t, []string{"grafana/grafana-data"}, disks.FilesMissing)
		assert.True(t, disks.NoNodeAgent)
		assert.NotContains(t, restoresIn(t, cl)[0].Spec.IncludedResources, "pods")
	})

	t.Run("a node agent that doesn't start stops the run", func(t *testing.T) {
		cl := veleroCluster(t, completed, objects(nodeAgent(0))...)
		_, err := RestoreDisks(context.Background(), cl, DiskBackup{Name: "daily"})
		require.ErrorContains(t, err, "node agent")
		assert.Empty(t, restoresIn(t, cl))
	})

	t.Run("a disk whose files didn't all come back is named", func(t *testing.T) {
		partly := veleroV1.RestoreStatus{Phase: veleroV1.RestorePhasePartiallyFailed, Errors: 1}
		cl := veleroCluster(t, partly, objects(nodeAgent(1), restoredPod("grafana", "grafana-0"),
			fileRestore("grafana", "grafana-0", "storage", veleroV1.PodVolumeRestorePhaseFailed))...)

		_, err := RestoreDisks(context.Background(), cl, DiskBackup{Name: "daily"})
		require.ErrorIs(t, err, ErrDisksIncomplete)
		assert.Empty(t, podsLeft(t, cl), "the pods go however the restore ends")

		restore := restoresIn(t, cl)[0]
		restore.Status = partly
		require.NoError(t, cl.Update(context.Background(), &restore))
		disks, err := RestoreDisks(context.Background(), cl, DiskBackup{Name: "daily"})
		require.NoError(t, err, "the next run accepts it")
		assert.True(t, disks.Incomplete)
		assert.Equal(t, []string{"grafana/grafana-data"}, disks.FilesMissing)
	})

	t.Run("a new try first removes the pods of the failed one", func(t *testing.T) {
		failed := earlierRestore(veleroV1.RestorePhaseFailed)
		failed.Spec.ResourceModifier = &coreV1.TypedLocalObjectReference{Kind: "ConfigMap", Name: "daily"}
		cl := veleroCluster(t, veleroV1.RestoreStatus{Phase: veleroV1.RestorePhaseFailed, FailureReason: "again"},
			objects(nodeAgent(1), failed, restoredPod("grafana", "grafana-0"))...)
		_, err := RestoreDisks(context.Background(), cl, DiskBackup{Name: "daily"})
		require.ErrorContains(t, err, "again")
		assert.Empty(t, podsLeft(t, cl))
		assert.Len(t, restoresIn(t, cl), 2)
	})

	// Completed only says that Velero had no errors.
	t.Run("a restore without errors that skipped a disk isn't complete", func(t *testing.T) {
		cl := veleroCluster(t, completed, objects(nodeAgent(1))...)
		disks, err := RestoreDisks(context.Background(), cl, DiskBackup{Name: "daily"})
		require.NoError(t, err)
		assert.Equal(t, []string{"grafana/grafana-data"}, disks.FilesMissing)
	})
}
