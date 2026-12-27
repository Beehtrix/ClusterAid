// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	veleroV1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	"github.com/vmware-tanzu/velero/pkg/label"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

const (
	// veleroLocationName is the storage location values-velero.yaml sets up.
	veleroLocationName = "default"

	// cnpgClusterLabel is on everything CloudNativePG makes for a database.
	cnpgClusterLabel = "cnpg.io/cluster"
)

// Package-level vars, so tests don't wait.
var (
	veleroPollInterval = 5 * time.Second
	// veleroSyncWait covers Velero's start and its first look at the bucket, which it repeats
	// every minute.
	veleroSyncWait = 10 * time.Minute
	// veleroRestoreWait is longer than the 4 hours Velero itself gives a disk's data.
	veleroRestoreWait = 6 * time.Hour
)

// diskResources is what a disk is restored from. Everything else in a backup comes from git: old
// pods, databases or servers would get in the way of the new ones.
var diskResources = []string{
	"persistentvolumeclaims",
	"persistentvolumes",
	"storageclasses.storage.k8s.io",
	"volumesnapshotclasses.snapshot.storage.k8s.io",
	"volumesnapshotcontents.snapshot.storage.k8s.io",
	"volumesnapshots.snapshot.storage.k8s.io",
	"datauploads.velero.io",
}

// RestoredDisks is what a Velero restore brought back.
type RestoredDisks struct {
	// Taken is when the backup was started. It's zero when there was no backup to restore.
	Taken time.Time
	// Incomplete is set when an earlier run stopped at a restore that left something out.
	Incomplete bool
	// FileBackups counts the disks backed up through their pods, which can't be restored without them.
	FileBackups int
}

// RestoreDisks restores the disks in the old cluster's newest finished Velero backup, and waits
// until they're back. Databases run by CloudNativePG are left out: they have their own backups.
func RestoreDisks(ctx context.Context, clusterClient client.Client) (RestoredDisks, error) {
	bar := progress.FromCtx(ctx)

	release := bar.InProgress("Waiting for Velero to read its backups")
	backup, err := newestOldBackup(ctx, clusterClient)
	release()
	if err != nil {
		return RestoredDisks{}, err
	}
	if backup == nil {
		bar.Substep("Velero has no finished backup: the disks start empty")
		return RestoredDisks{}, nil
	}

	disks := RestoredDisks{Taken: backup.Status.StartTimestamp.Time}
	disks.FileBackups, err = countFileBackups(ctx, clusterClient, backup.Name)
	if err != nil {
		return disks, err
	}

	release = bar.InProgress("Restoring the disks from the Velero backup " + backup.Name)
	disks.Incomplete, err = restoreDisksFrom(ctx, clusterClient, backup.Name)
	release()
	if err != nil {
		return disks, err
	}
	bar.Substep("Restored the disks from the Velero backup " + backup.Name)
	return disks, nil
}

// newestOldBackup waits until Velero has listed the bucket, and returns the newest finished backup
// the old cluster made, or nil. This cluster's own backups, made after an earlier run set up the
// storage location, hold nothing to go back to.
func newestOldBackup(ctx context.Context, clusterClient client.Client) (*veleroV1.Backup, error) {
	location, err := waitForBackupList(ctx, clusterClient)
	if err != nil {
		return nil, err
	}

	backups := &veleroV1.BackupList{}
	if err := clusterClient.List(ctx, backups, client.InNamespace(constants.NamespaceVelero)); err != nil {
		return nil, fmt.Errorf("listing the Velero backups: %w", err)
	}

	var complete, partial *veleroV1.Backup
	for i := range backups.Items {
		backup := &backups.Items[i]
		started := backup.Status.StartTimestamp
		if started == nil || !started.Before(&location.CreationTimestamp) {
			continue
		}
		if backup.Status.Phase == veleroV1.BackupPhaseCompleted {
			complete = newerBackup(complete, backup)
		}
		if backup.Status.Phase == veleroV1.BackupPhasePartiallyFailed {
			partial = newerBackup(partial, backup)
		}
	}
	if complete != nil {
		return complete, nil
	}
	if partial != nil {
		slog.WarnContext(ctx, "No Velero backup finished without errors, so using the newest one with errors",
			slog.String("backup-name", partial.Name))
	}
	return partial, nil
}

func newerBackup(a, b *veleroV1.Backup) *veleroV1.Backup {
	if a == nil || a.Status.StartTimestamp.Before(b.Status.StartTimestamp) {
		return b
	}
	return a
}

// waitForBackupList waits until Velero has made a Backup of each backup in the bucket.
func waitForBackupList(ctx context.Context, clusterClient client.Client) (*veleroV1.BackupStorageLocation, error) {
	location := &veleroV1.BackupStorageLocation{}
	key := client.ObjectKey{Namespace: constants.NamespaceVelero, Name: veleroLocationName}

	why := "Velero hasn't looked at it yet"
	err := wait.PollUntilContextTimeout(ctx, veleroPollInterval, veleroSyncWait, true, func(ctx context.Context) (bool, error) {
		if err := clusterClient.Get(ctx, key, location); err != nil {
			why = err.Error()
			return false, nil
		}
		if location.Status.Message != "" {
			why = location.Status.Message
		}
		return location.Status.LastSyncedTime != nil, nil
	})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("the backup bucket couldn't be read by Velero in %s: %s", progress.FormatDuration(veleroSyncWait), why)
	}
	return location, nil
}

// countFileBackups counts the disks Velero copied file by file from inside their pods.
func countFileBackups(ctx context.Context, clusterClient client.Client, backupName string) (int, error) {
	fileBackups := &veleroV1.PodVolumeBackupList{}
	err := clusterClient.List(ctx, fileBackups, client.InNamespace(constants.NamespaceVelero),
		client.MatchingLabels{veleroV1.BackupNameLabel: label.GetValidName(backupName)})
	if err != nil {
		return 0, fmt.Errorf("listing the file backups in %s: %w", backupName, err)
	}
	return len(fileBackups.Items), nil
}

// restoreDisksFrom restores the backup's disks, or carries on with the restore an earlier run
// started. A restore that left something out is an error once: the next run accepts it.
func restoreDisksFrom(ctx context.Context, clusterClient client.Client, backupName string) (incomplete bool, err error) {
	restore, err := newestRestoreOf(ctx, clusterClient, backupName)
	if err != nil {
		return false, err
	}
	if restore != nil && restore.Status.Phase == veleroV1.RestorePhasePartiallyFailed {
		return true, nil
	}
	if restore == nil || restoreFailed(restore.Status.Phase) {
		restore, err = createDiskRestore(ctx, clusterClient, backupName, restore != nil)
		if err != nil {
			return false, err
		}
	}

	if err := waitForRestore(ctx, clusterClient, restore); err != nil {
		return false, err
	}
	return false, restoreProblem(restore)
}

func newestRestoreOf(ctx context.Context, clusterClient client.Client, backupName string) (*veleroV1.Restore, error) {
	restores := &veleroV1.RestoreList{}
	if err := clusterClient.List(ctx, restores, client.InNamespace(constants.NamespaceVelero)); err != nil {
		return nil, fmt.Errorf("listing the Velero restores: %w", err)
	}

	var newest *veleroV1.Restore
	for i := range restores.Items {
		restore := &restores.Items[i]
		if restore.Spec.BackupName != backupName {
			continue
		}
		if newest == nil || newest.CreationTimestamp.Before(&restore.CreationTimestamp) {
			newest = restore
		}
	}
	return newest, nil
}

func createDiskRestore(
	ctx context.Context, clusterClient client.Client, backupName string, again bool,
) (*veleroV1.Restore, error) {
	name := backupName
	if again {
		name = fmt.Sprintf("%s-%d", backupName, time.Now().Unix())
	}
	restore := &veleroV1.Restore{
		ObjectMeta: metaV1.ObjectMeta{Name: name, Namespace: constants.NamespaceVelero},
		Spec: veleroV1.RestoreSpec{
			BackupName:        backupName,
			RestorePVs:        ptr.To(true),
			IncludedResources: diskResources,
			LabelSelector: &metaV1.LabelSelector{MatchExpressions: []metaV1.LabelSelectorRequirement{
				{Key: cnpgClusterLabel, Operator: metaV1.LabelSelectorOpDoesNotExist},
			}},
		},
	}
	if err := clusterClient.Create(ctx, restore); err != nil {
		return nil, fmt.Errorf("creating the Velero restore %s: %w", name, err)
	}
	slog.InfoContext(ctx, "Created Velero Restore", slog.String("restore-name", name))
	return restore, nil
}

// waitForRestore waits until the restore has ended, well or not, and leaves its last state in
// restore. The API server not answering for a moment doesn't end the wait.
func waitForRestore(ctx context.Context, clusterClient client.Client, restore *veleroV1.Restore) error {
	clearNote := func() {}
	defer func() { clearNote() }()

	note, lastErr := "", error(nil)
	err := wait.PollUntilContextTimeout(ctx, veleroPollInterval, veleroRestoreWait, true, func(ctx context.Context) (bool, error) {
		if lastErr = clusterClient.Get(ctx, client.ObjectKeyFromObject(restore), restore); lastErr != nil {
			slog.WarnContext(ctx, "Couldn't read the Velero restore. Trying again", logger.Error(lastErr))
			return false, nil
		}
		if text := restoreNote(restore.Status); text != note {
			note = text
			clearNote = progress.Note(ctx, note)
		}
		return restoreEnded(restore.Status.Phase), nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errors.Join(fmt.Errorf("the Velero restore %s didn't end in %s", restore.Name,
			progress.FormatDuration(veleroRestoreWait)), lastErr)
	}
	return nil
}

// restoreNote says how far a restore is.
func restoreNote(status veleroV1.RestoreStatus) string {
	if status.RestoreItemOperationsAttempted > 0 {
		return fmt.Sprintf("Copying the data: %d of %d disks done",
			status.RestoreItemOperationsCompleted, status.RestoreItemOperationsAttempted)
	}
	if status.Progress != nil && status.Progress.TotalItems > 0 {
		return fmt.Sprintf("%d of %d objects restored", status.Progress.ItemsRestored, status.Progress.TotalItems)
	}
	return "Waiting for Velero to start the restore"
}

func restoreEnded(phase veleroV1.RestorePhase) bool {
	return phase == veleroV1.RestorePhaseCompleted || phase == veleroV1.RestorePhasePartiallyFailed || restoreFailed(phase)
}

// restoreFailed reports whether a restore ended without restoring anything it can be relied on for.
func restoreFailed(phase veleroV1.RestorePhase) bool {
	return phase == veleroV1.RestorePhaseFailed || phase == veleroV1.RestorePhaseFailedValidation
}

// ErrDisksIncomplete is a restore that left something out.
var ErrDisksIncomplete = errors.New("not every disk was restored")

func restoreProblem(restore *veleroV1.Restore) error {
	name, status := restore.Name, restore.Status
	if status.Phase == veleroV1.RestorePhasePartiallyFailed {
		return fmt.Errorf("%w: the Velero restore %s ended with %d errors", ErrDisksIncomplete, name, status.Errors)
	}
	if status.Phase == veleroV1.RestorePhaseFailedValidation {
		return fmt.Errorf("the Velero restore %s was refused: %s", name, strings.Join(status.ValidationErrors, "; "))
	}
	if status.Phase == veleroV1.RestorePhaseFailed {
		return fmt.Errorf("the Velero restore %s failed: %s", name, status.FailureReason)
	}
	return nil
}
