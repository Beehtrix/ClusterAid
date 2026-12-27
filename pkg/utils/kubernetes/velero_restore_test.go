// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	veleroV1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	appsV1 "k8s.io/api/apps/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crFake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

var rebuiltAt = time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)

func veleroMeta(name string) metaV1.ObjectMeta {
	return metaV1.ObjectMeta{Name: name, Namespace: constants.NamespaceVelero}
}

// syncedLocation is the storage location of a cluster rebuilt at rebuiltAt, which Velero has read.
func syncedLocation() *veleroV1.BackupStorageLocation {
	location := &veleroV1.BackupStorageLocation{ObjectMeta: veleroMeta("default")}
	location.CreationTimestamp = metaV1.NewTime(rebuiltAt)
	location.Status.LastSyncedTime = &metaV1.Time{Time: rebuiltAt.Add(time.Minute)}
	return location
}

func veleroBackup(name string, sinceRebuild time.Duration, phase veleroV1.BackupPhase) *veleroV1.Backup {
	return &veleroV1.Backup{ObjectMeta: veleroMeta(name), Status: veleroV1.BackupStatus{
		Phase: phase, StartTimestamp: &metaV1.Time{Time: rebuiltAt.Add(sinceRebuild)},
	}}
}

func earlierRestore(phase veleroV1.RestorePhase) *veleroV1.Restore {
	restore := &veleroV1.Restore{ObjectMeta: veleroMeta("daily"), Spec: veleroV1.RestoreSpec{BackupName: "daily"}}
	restore.CreationTimestamp = metaV1.NewTime(rebuiltAt.Add(time.Minute))
	restore.Status.Phase = phase
	return restore
}

// veleroCluster has a Velero that ends each restore that's under way as endAs, on the third look.
func veleroCluster(t *testing.T, endAs veleroV1.RestoreStatus, objects ...client.Object) client.Client {
	t.Helper()
	savedPoll, savedSync, savedRestore := veleroPollInterval, veleroSyncWait, veleroRestoreWait
	savedCleanUp, savedGone := veleroCleanUpWait, veleroPodsGoneWait
	t.Cleanup(func() {
		veleroPollInterval, veleroSyncWait, veleroRestoreWait = savedPoll, savedSync, savedRestore
		veleroCleanUpWait, veleroPodsGoneWait = savedCleanUp, savedGone
	})
	veleroCleanUpWait, veleroPodsGoneWait = 50*time.Millisecond, 200*time.Millisecond
	veleroPollInterval, veleroSyncWait, veleroRestoreWait = time.Millisecond, 50*time.Millisecond, 200*time.Millisecond

	scheme := newVeleroTestScheme(t)
	require.NoError(t, appsV1.AddToScheme(scheme))

	looks := 0
	return crFake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				restore, ok := obj.(*veleroV1.Restore)
				if !ok {
					return cl.Get(ctx, key, obj, opts...)
				}
				looks++
				if looks == 1 {
					return errors.New("the API server is restarting")
				}
				if err := cl.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if looks > 2 && !restoreEnded(restore.Status.Phase) {
					restore.Status = endAs
				}
				return nil
			},
		}).Build()
}

func restoresIn(t *testing.T, cl client.Client) []veleroV1.Restore {
	t.Helper()
	restores := &veleroV1.RestoreList{}
	require.NoError(t, cl.List(context.Background(), restores))
	return restores.Items
}

//nolint:paralleltest // It shortens the package's waits.
func TestRestoreDisksPicksTheBackup(t *testing.T) {
	for name, tc := range map[string]struct {
		backups []client.Object
		want    string
	}{
		"the newest finished one": {
			backups: []client.Object{
				veleroBackup("older", -48*time.Hour, veleroV1.BackupPhaseCompleted),
				veleroBackup("newest", -24*time.Hour, veleroV1.BackupPhaseCompleted),
				veleroBackup("failed", -3*time.Hour, veleroV1.BackupPhaseFailed),
				veleroBackup("errors", -2*time.Hour, veleroV1.BackupPhasePartiallyFailed),
				veleroBackup("running", -time.Hour, veleroV1.BackupPhaseInProgress),
			},
			want: "newest",
		},
		"never one of the new cluster": {
			backups: []client.Object{
				veleroBackup("old", -24*time.Hour, veleroV1.BackupPhaseCompleted),
				veleroBackup("init-1", time.Hour, veleroV1.BackupPhaseCompleted),
			},
			want: "old",
		},
		"one with errors, when there's nothing better": {
			backups: []client.Object{veleroBackup("errors", -time.Hour, veleroV1.BackupPhasePartiallyFailed)},
			want:    "errors",
		},
		"none": {backups: []client.Object{veleroBackup("failed", -time.Hour, veleroV1.BackupPhaseFailed)}},
	} {
		t.Run(name, func(t *testing.T) {
			cl := veleroCluster(t, veleroV1.RestoreStatus{Phase: veleroV1.RestorePhaseCompleted},
				append(tc.backups, syncedLocation())...)

			disks, err := RestoreDisks(context.Background(), cl, DiskBackup{})
			require.NoError(t, err)

			restores := restoresIn(t, cl)
			if tc.want == "" {
				assert.Empty(t, restores)
				assert.True(t, disks.Taken.IsZero())
				return
			}
			require.Len(t, restores, 1)
			assert.Equal(t, tc.want, restores[0].Spec.BackupName)
			assert.False(t, disks.Taken.IsZero())
		})
	}
}

// Everything but the disks comes from git, and Postgres from its own backups.
//
//nolint:paralleltest // It shortens the package's waits.
func TestRestoreDisksLeavesTheRestOut(t *testing.T) {
	cl := veleroCluster(t, veleroV1.RestoreStatus{Phase: veleroV1.RestorePhaseCompleted}, syncedLocation(),
		veleroBackup("daily", -time.Hour, veleroV1.BackupPhaseCompleted))

	_, err := RestoreDisks(context.Background(), cl, DiskBackup{})
	require.NoError(t, err)

	spec := restoresIn(t, cl)[0].Spec
	assert.Contains(t, spec.IncludedResources, "persistentvolumeclaims")
	assert.NotContains(t, spec.IncludedResources, "pods")
	selector, err := metaV1.LabelSelectorAsSelector(spec.LabelSelector)
	require.NoError(t, err)
	assert.Equal(t, "!cnpg.io/cluster", selector.String())
	assert.True(t, *spec.RestorePVs)
}

//nolint:paralleltest // It shortens the package's waits.
func TestRestoreDisksFromThePickedBackup(t *testing.T) {
	objects := []client.Object{
		syncedLocation(),
		veleroBackup("picked", -48*time.Hour, veleroV1.BackupPhaseCompleted), veleroBackup("newest", -time.Hour, veleroV1.BackupPhaseCompleted),
	}
	cl := veleroCluster(t, veleroV1.RestoreStatus{Phase: veleroV1.RestorePhaseCompleted}, objects...)
	disks, err := RestoreDisks(context.Background(), cl, DiskBackup{Name: "picked"})
	require.NoError(t, err)
	assert.Equal(t, rebuiltAt.Add(-48*time.Hour), disks.Taken.UTC())
	assert.Equal(t, "picked", restoresIn(t, cl)[0].Spec.BackupName)

	cl = veleroCluster(t, veleroV1.RestoreStatus{}, objects...)
	_, err = RestoreDisks(context.Background(), cl, DiskBackup{Name: "gone"})
	require.ErrorContains(t, err, "gone", "another backup isn't taken instead")
	assert.Empty(t, restoresIn(t, cl))
}

//nolint:paralleltest // It shortens the package's waits.
func TestRestoreDisksEnds(t *testing.T) {
	backup := veleroBackup("daily", -time.Hour, veleroV1.BackupPhaseCompleted)

	for name, tc := range map[string]struct {
		earlier        *veleroV1.Restore
		endAs          veleroV1.RestoreStatus
		wantErr        string
		wantIncomplete bool
		wantRestores   int
	}{
		"with errors": {
			endAs:   veleroV1.RestoreStatus{Phase: veleroV1.RestorePhasePartiallyFailed, Errors: 2},
			wantErr: "not every disk was restored: the Velero restore daily ended with 2 errors", wantRestores: 1,
		},
		"failed": {
			endAs:   veleroV1.RestoreStatus{Phase: veleroV1.RestorePhaseFailed, FailureReason: "bucket gone"},
			wantErr: "failed: bucket gone", wantRestores: 1,
		},
		"refused": {
			endAs:   veleroV1.RestoreStatus{Phase: veleroV1.RestorePhaseFailedValidation, ValidationErrors: []string{"no such backup"}},
			wantErr: "restore daily was refused: no such backup", wantRestores: 1,
		},
		"never": {
			endAs:   veleroV1.RestoreStatus{Phase: veleroV1.RestorePhaseInProgress},
			wantErr: "didn't end", wantRestores: 1,
		},
		"an earlier run's, done": {
			earlier: earlierRestore(veleroV1.RestorePhaseCompleted), wantRestores: 1,
		},
		"an earlier run's, under way": {
			earlier: earlierRestore(veleroV1.RestorePhaseInProgress),
			endAs:   veleroV1.RestoreStatus{Phase: veleroV1.RestorePhaseCompleted}, wantRestores: 1,
		},
		"an earlier run's, with errors": {
			earlier:        earlierRestore(veleroV1.RestorePhasePartiallyFailed),
			wantIncomplete: true, wantRestores: 1,
		},
		"an earlier run's, failed": {
			earlier: earlierRestore(veleroV1.RestorePhaseFailed),
			endAs:   veleroV1.RestoreStatus{Phase: veleroV1.RestorePhaseCompleted}, wantRestores: 2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			objects := []client.Object{syncedLocation(), backup.DeepCopy()}
			if tc.earlier != nil {
				objects = append(objects, tc.earlier)
			}
			cl := veleroCluster(t, tc.endAs, objects...)

			disks, err := RestoreDisks(context.Background(), cl, DiskBackup{})
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
			}
			assert.Equal(t, tc.endAs.Phase == veleroV1.RestorePhasePartiallyFailed, errors.Is(err, ErrDisksIncomplete))
			assert.Equal(t, tc.wantIncomplete, disks.Incomplete)
			assert.Len(t, restoresIn(t, cl), tc.wantRestores)
		})
	}
}

// A bucket Velero can't read isn't taken for an empty one.
//
//nolint:paralleltest // It shortens the package's waits.
func TestRestoreDisksUnreadableBucket(t *testing.T) {
	location := syncedLocation()
	location.Status = veleroV1.BackupStorageLocationStatus{Message: "access denied"}

	_, err := RestoreDisks(context.Background(), veleroCluster(t, veleroV1.RestoreStatus{}, location), DiskBackup{})
	require.ErrorContains(t, err, "access denied")

	_, err = RestoreDisks(context.Background(), veleroCluster(t, veleroV1.RestoreStatus{}), DiskBackup{})
	require.ErrorContains(t, err, "not found")
}

func TestRestoreNote(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "Waiting for Velero to start the restore", restoreNote(veleroV1.RestoreStatus{}))
	assert.Equal(t, "3 of 8 objects restored",
		restoreNote(veleroV1.RestoreStatus{Progress: &veleroV1.RestoreProgress{TotalItems: 8, ItemsRestored: 3}}))
	assert.Equal(t, "Copying the data: 1 of 4 disks done",
		restoreNote(veleroV1.RestoreStatus{RestoreItemOperationsAttempted: 4, RestoreItemOperationsCompleted: 1}))
}
