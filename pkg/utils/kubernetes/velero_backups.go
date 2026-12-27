// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"

	veleroV1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"

	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

// veleroBackupsFolder has a folder for each backup. Velero's pkg/persistence/object_store_layout.go
// names the files in it.
const veleroBackupsFolder = "backups/"

// VeleroBucket reads the bucket Velero keeps its backups in.
type VeleroBucket interface {
	List(ctx context.Context, prefix string) (keys []string, err error)
	Read(ctx context.Context, key string) ([]byte, error)
}

// VeleroBackup is a finished Velero backup, as the bucket has it.
type VeleroBackup struct {
	Name  string
	Taken time.Time
	// Expires is when a running Velero deletes the backup, or zero for never.
	Expires time.Time
	// HasErrors is set when the backup ended with errors, so it may miss something.
	HasErrors bool
}

// VeleroBackupDisks says what a Velero backup knows of the disks.
type VeleroBackupDisks struct {
	// Namespaces are the ones with a disk in the backup.
	Namespaces []string
	// FileCopies are the disks copied file by file from inside their pods, as namespace/name.
	FileCopies []string
}

// ReadVeleroBackups lists the bucket's finished backups: the newest first, and the ones that ended
// with errors after all the others.
func ReadVeleroBackups(ctx context.Context, bucket VeleroBucket) ([]VeleroBackup, error) {
	keys, err := bucket.List(ctx, veleroBackupsFolder)
	if err != nil {
		return nil, fmt.Errorf("listing the backups: %w", err)
	}

	var backups []VeleroBackup
	for _, key := range keys {
		name := path.Base(path.Dir(key))
		if key != veleroBackupsFolder+name+"/velero-backup.json" {
			continue
		}
		contents, err := bucket.Read(ctx, key)
		if err != nil {
			return nil, fmt.Errorf("reading the backup %s: %w", name, err)
		}
		var backup veleroV1.Backup
		if err := json.Unmarshal(contents, &backup); err != nil {
			// One broken file doesn't keep the other backups from being restored.
			slog.WarnContext(ctx, "Left out a Velero backup that can't be understood", slog.String("backup-name", name), logger.Error(err))
			continue
		}
		if finished, ok := finishedBackup(name, backup); ok {
			backups = append(backups, finished)
		}
	}

	slices.SortFunc(backups, func(a, b VeleroBackup) int {
		if a.HasErrors != b.HasErrors {
			if a.HasErrors {
				return 1
			}
			return -1
		}
		return cmp.Or(b.Taken.Compare(a.Taken), cmp.Compare(a.Name, b.Name))
	})
	return backups, nil
}

func finishedBackup(name string, backup veleroV1.Backup) (VeleroBackup, bool) {
	status := backup.Status
	hasErrors := status.Phase == veleroV1.BackupPhasePartiallyFailed
	if status.StartTimestamp == nil || (status.Phase != veleroV1.BackupPhaseCompleted && !hasErrors) {
		return VeleroBackup{}, false
	}
	// The new cluster's Velero ignores a backup that says it belongs to another storage location.
	if location := backup.Spec.StorageLocation; location != "" && location != veleroLocationName {
		return VeleroBackup{}, false
	}

	finished := VeleroBackup{Name: name, Taken: status.StartTimestamp.UTC(), HasErrors: hasErrors}
	if status.Expiration != nil {
		finished.Expires = status.Expiration.UTC()
	}
	return finished, true
}

// ReadVeleroBackupDisks reads which disks are in the backup.
func ReadVeleroBackupDisks(ctx context.Context, bucket VeleroBucket, backup string) (VeleroBackupDisks, error) {
	var volumes []struct {
		Namespace string `json:"pvcNamespace"`
	}
	if err := readGzippedJSON(ctx, bucket, backup, "volumeinfo", &volumes); err != nil {
		return VeleroBackupDisks{}, err
	}
	var copies []veleroV1.PodVolumeBackup
	if err := readGzippedJSON(ctx, bucket, backup, "podvolumebackups", &copies); err != nil {
		return VeleroBackupDisks{}, err
	}

	var disks VeleroBackupDisks
	for _, volume := range volumes {
		if volume.Namespace != "" {
			disks.Namespaces = append(disks.Namespaces, volume.Namespace)
		}
	}
	for i := range copies {
		if disk := copiedDisk(&copies[i]); disk != "" {
			disks.FileCopies = append(disks.FileCopies, disk)
			disks.Namespaces = append(disks.Namespaces, copies[i].Spec.Pod.Namespace)
		}
	}
	slices.Sort(disks.FileCopies)
	slices.Sort(disks.Namespaces)
	disks.FileCopies, disks.Namespaces = slices.Compact(disks.FileCopies), slices.Compact(disks.Namespaces)
	return disks, nil
}

// readGzippedJSON reads one of a backup's files into value, and leaves it alone when the backup has
// no such file.
func readGzippedJSON(ctx context.Context, bucket VeleroBucket, backup, kind string, value any) error {
	key := fmt.Sprintf("%s%s/%s-%s.json.gz", veleroBackupsFolder, backup, backup, kind)
	keys, err := bucket.List(ctx, key)
	if err != nil {
		return fmt.Errorf("listing the files of the backup %s: %w", backup, err)
	}
	if !slices.Contains(keys, key) {
		return nil
	}

	contents, err := bucket.Read(ctx, key)
	if err != nil {
		return fmt.Errorf("reading %s: %w", key, err)
	}
	contents, err = objectstore.ReadBackup(key, bytes.NewReader(contents))
	if err != nil {
		return fmt.Errorf("reading %s: %w", key, err)
	}
	if err := json.Unmarshal(contents, value); err != nil {
		return fmt.Errorf("parsing %s: %w", strings.TrimPrefix(key, veleroBackupsFolder), err)
	}
	return nil
}
