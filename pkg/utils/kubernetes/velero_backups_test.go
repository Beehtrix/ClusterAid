// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	veleroV1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// fakeVeleroBucket holds each object's content. A nil one can't be read.
type fakeVeleroBucket map[string][]byte

func (b fakeVeleroBucket) List(_ context.Context, prefix string) ([]string, error) {
	var keys []string
	for key := range b {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func (b fakeVeleroBucket) Read(_ context.Context, key string) ([]byte, error) {
	if b[key] == nil {
		return nil, errors.New("access denied")
	}
	return b[key], nil
}

func (b fakeVeleroBucket) add(t *testing.T, backup *veleroV1.Backup) {
	t.Helper()
	contents, err := json.Marshal(backup)
	require.NoError(t, err)
	b["backups/"+backup.Name+"/velero-backup.json"] = contents
}

func (b fakeVeleroBucket) addGzipped(t *testing.T, key string, value any) {
	t.Helper()
	var buffer bytes.Buffer
	writer := gzip.NewWriter(&buffer)
	require.NoError(t, json.NewEncoder(writer).Encode(value))
	require.NoError(t, writer.Close())
	b[key] = buffer.Bytes()
}

func TestReadVeleroBackups(t *testing.T) {
	t.Parallel()
	bucket := fakeVeleroBucket{
		"backups/broken/velero-backup.json":    []byte("{"),
		"backups/daily-2/daily-2-logs.gz":      nil,
		"kopia/grafana/velero-backup.json":     nil,
		"backups/daily-2/x/velero-backup.json": nil,
	}
	expiring := veleroBackup("daily-1", -48*time.Hour, veleroV1.BackupPhaseCompleted)
	expiring.Status.Expiration = &metaV1.Time{Time: rebuiltAt}
	elsewhere := veleroBackup("daily-offsite", -time.Minute, veleroV1.BackupPhaseCompleted)
	elsewhere.Spec.StorageLocation = "offsite"
	bucket.add(t, expiring)
	bucket.add(t, elsewhere)
	bucket.add(t, veleroBackup("daily-2", -24*time.Hour, veleroV1.BackupPhaseCompleted))
	bucket.add(t, veleroBackup("daily-3", -2*time.Hour, veleroV1.BackupPhasePartiallyFailed))
	bucket.add(t, veleroBackup("daily-4", -time.Hour, veleroV1.BackupPhaseFailed))
	bucket.add(t, veleroBackup("daily-5", -time.Minute, veleroV1.BackupPhaseInProgress))

	backups, err := ReadVeleroBackups(context.Background(), bucket)
	require.NoError(t, err)

	assert.Equal(t, []VeleroBackup{
		{Name: "daily-2", Taken: rebuiltAt.Add(-24 * time.Hour)},
		{Name: "daily-1", Taken: rebuiltAt.Add(-48 * time.Hour), Expires: rebuiltAt},
		{Name: "daily-3", Taken: rebuiltAt.Add(-2 * time.Hour), HasErrors: true},
	}, backups, "the newest first, and the ones with errors last")
}

// A backup that can't be read isn't taken for one that isn't there.
func TestReadVeleroBackupsUnreadable(t *testing.T) {
	t.Parallel()
	_, err := ReadVeleroBackups(context.Background(), fakeVeleroBucket{"backups/daily/velero-backup.json": nil})
	require.ErrorContains(t, err, "access denied")
}

func TestReadVeleroBackupDisks(t *testing.T) {
	t.Parallel()
	bucket := fakeVeleroBucket{}
	bucket.addGzipped(t, "backups/daily/daily-podvolumebackups.json.gz", []*veleroV1.PodVolumeBackup{
		fileCopy("grafana", "grafana-0", "storage", "grafana-data"),
		fileCopy("grafana", "grafana-0", "tmp", ""),
	})
	bucket.addGzipped(t, "backups/daily/daily-volumeinfo.json.gz", []map[string]any{
		{"pvcName": "grafana-data", "pvcNamespace": "grafana"},
		{"pvcName": "data", "pvcNamespace": "harbor"},
		{"pvcName": "more", "pvcNamespace": "harbor"},
		{"pvName": "unclaimed"},
	})

	disks, err := ReadVeleroBackupDisks(context.Background(), bucket, "daily")
	require.NoError(t, err)
	assert.Equal(t, VeleroBackupDisks{Namespaces: []string{"grafana", "harbor"}, FileCopies: []string{"grafana/grafana-data"}}, disks)

	disks, err = ReadVeleroBackupDisks(context.Background(), bucket, "other")
	require.NoError(t, err, "a backup without disks has no such files")
	assert.Empty(t, disks)
}
