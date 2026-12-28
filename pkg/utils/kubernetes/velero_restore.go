// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	veleroV1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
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

// DiskBackup is the Velero backup the disks come from.
type DiskBackup struct {
	// Name is empty for the newest one the old cluster finished.
	Name string
	// Namespaces are the ones with a disk in the backup, or empty for all.
	Namespaces []string
}

// RestoredDisks is what a Velero restore brought back.
type RestoredDisks struct {
	// Taken is when the backup was started. It's zero when there was no backup to restore.
	Taken time.Time
	// Incomplete is set when an earlier run stopped at a restore that left something out.
	Incomplete bool
	// FilesMissing names the disks that were copied file by file and aren't back. NoNodeAgent says it's
	// because this cluster's Velero has no node agent.
	FilesMissing []string
	NoNodeAgent  bool
}

// RestoreDisks restores the disks in the old cluster's Velero backup, and waits until they're back.
// Databases run by CloudNativePG are left out: they have their own backups.
func RestoreDisks(ctx context.Context, clusterClient client.Client, from DiskBackup) (RestoredDisks, error) {
	bar := progress.FromCtx(ctx)

	release := bar.InProgress("Waiting for Velero to read its backups")
	backup, err := oldBackup(ctx, clusterClient, from.Name)
	release()
	if err != nil {
		return RestoredDisks{}, err
	}
	if backup == nil {
		bar.Substep("Velero has no finished backup: the disks start empty")
		return RestoredDisks{}, nil
	}

	disks := RestoredDisks{Taken: backup.Status.StartTimestamp.Time}
	fileCopies, err := listFileCopies(ctx, clusterClient, backup.Name)
	if err != nil {
		return disks, err
	}
	receivable := fileCopies
	if len(fileCopies) > 0 {
		hasNodeAgent, err := nodeAgentRuns(ctx, clusterClient)
		if err != nil {
			return disks, err
		}
		if !hasNodeAgent {
			disks.NoNodeAgent, receivable = true, nil
		}
	}

	release = bar.InProgress("Restoring the disks from the Velero backup " + backup.Name)
	defer release()
	from.Name = backup.Name
	restore, incomplete, err := restoreDisksFrom(ctx, clusterClient, from, receivable)
	disks.Incomplete = incomplete
	if err != nil {
		return disks, err
	}
	if disks.FilesMissing, err = missingFiles(ctx, clusterClient, restore.Name, fileCopies); err != nil {
		return disks, err
	}
	bar.Substep("Restored the disks from the Velero backup " + backup.Name)
	return disks, nil
}

// oldBackup waits until Velero has listed the bucket, and returns the backup of that name. Without a
// name, it's the newest one, or nil when there is none.
func oldBackup(ctx context.Context, clusterClient client.Client, name string) (*veleroV1.Backup, error) {
	location, err := waitForBackupList(ctx, clusterClient)
	if err != nil {
		return nil, err
	}
	if name == "" {
		return newestOldBackup(ctx, clusterClient, location)
	}

	backup := &veleroV1.Backup{}
	if err := clusterClient.Get(ctx, client.ObjectKey{Namespace: constants.NamespaceVelero, Name: name}, backup); err != nil {
		return nil, fmt.Errorf("finding the Velero backup %s in the new cluster: %w", name, err)
	}
	if backup.Status.StartTimestamp == nil {
		return nil, fmt.Errorf("the Velero backup %s doesn't say when it was taken", name)
	}
	return backup, nil
}

// newestOldBackup returns the newest finished backup the old cluster made, or nil. This cluster's own
// backups, made after an earlier run set up the storage location, hold nothing to go back to.
func newestOldBackup(
	ctx context.Context, clusterClient client.Client, location *veleroV1.BackupStorageLocation,
) (*veleroV1.Backup, error) {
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

// restoreDisksFrom restores the backup's disks, or carries on with the restore an earlier run
// started. A restore that left something out is an error once: the next run accepts it.
func restoreDisksFrom(
	ctx context.Context, clusterClient client.Client, from DiskBackup, fileCopies []veleroV1.PodVolumeBackup,
) (restore *veleroV1.Restore, incomplete bool, err error) {
	restore, err = newestRestoreOf(ctx, clusterClient, from.Name)
	if err != nil {
		return nil, false, err
	}
	if restore != nil && restore.Status.Phase == veleroV1.RestorePhasePartiallyFailed {
		return restore, true, removeRestoredPods(ctx, clusterClient, restore)
	}
	if restore == nil || restoreFailed(restore.Status.Phase) {
		again := restore != nil
		if again {
			// Velero skips a pod that exists, and the files that go into it.
			if err := removeRestoredPods(ctx, clusterClient, restore); err != nil {
				return nil, false, err
			}
		}
		restore, err = createDiskRestore(ctx, clusterClient, from, fileCopies, again)
		if err != nil {
			return nil, false, err
		}
	}

	if err := waitForRestore(ctx, clusterClient, restore); err != nil {
		return nil, false, err
	}
	return restore, false, errors.Join(restoreProblem(restore), removeRestoredPods(ctx, clusterClient, restore))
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
	ctx context.Context, clusterClient client.Client, from DiskBackup, fileCopies []veleroV1.PodVolumeBackup, again bool,
) (*veleroV1.Restore, error) {
	name := from.Name
	if again {
		name = fmt.Sprintf("%s-%d", from.Name, time.Now().Unix())
	}
	restore := &veleroV1.Restore{
		ObjectMeta: metaV1.ObjectMeta{Name: name, Namespace: constants.NamespaceVelero},
		Spec: veleroV1.RestoreSpec{
			BackupName:         from.Name,
			IncludedNamespaces: from.Namespaces,
			// Storage classes and native snapshots' volumes come back too when namespaces are named.
			IncludeClusterResources: ptr.To(true),
			RestorePVs:              ptr.To(true),
			IncludedResources:       diskResources,
			LabelSelector: &metaV1.LabelSelector{MatchExpressions: []metaV1.LabelSelectorRequirement{
				{Key: cnpgClusterLabel, Operator: metaV1.LabelSelectorOpDoesNotExist},
			}},
		},
	}
	if len(fileCopies) > 0 {
		if err := addFileCopies(ctx, clusterClient, restore, fileCopies); err != nil {
			return nil, err
		}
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
		text := restoreNote(restore.Status)
		if restoresFiles(restore) {
			// Only a note, so an error can wait for the end of the restore.
			fileRestores, _ := listFileRestores(ctx, clusterClient, restore.Name)
			text = cmp.Or(fileRestoreNote(fileRestores), text)
		}
		if text != note {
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
