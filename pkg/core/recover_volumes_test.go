// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/cloud/aws/services/fake"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

func veleroBackupsAt(now time.Time) []kubernetes.VeleroBackup {
	return []kubernetes.VeleroBackup{
		{Name: "nightly-20261223010012", Taken: now.Add(-20 * time.Hour)},
		{Name: "velero-every-night-20261222010009", Taken: now.Add(-44 * time.Hour)},
		{Name: "nightly-20261221010011", Taken: now.Add(-68 * time.Hour), HasErrors: true},
	}
}

func TestVolumesQuestion(t *testing.T) {
	now := mustUTC(t, "2026-12-23T21:00:12Z")
	var picked int
	got := focusedView(volumesQuestion(veleroBackupsAt(now), 2, now, &picked))
	t.Log("\n" + got)
	assertFitsScreen(t, got)
	for _, want := range []string{
		"> nightly-20261223010012    23 Dec 01:00  20 hours ago  newest", "…ry-night-20261222010009  22 Dec 01:00  1 day ago",
		"2 days ago    errors", "Don't restore volumes", "times in UTC", "may miss something", "2 backups aren't listed",
	} {
		assert.Contains(t, got, want)
	}

	t.Run("a long list scrolls, from the newest", func(t *testing.T) {
		var many []kubernetes.VeleroBackup
		for day := range 30 {
			taken := now.AddDate(0, 0, -day)
			many = append(many, kubernetes.VeleroBackup{Name: "nightly-" + taken.Format("20060102150405"), Taken: taken})
		}
		got := focusedView(volumesQuestion(many, 0, now, &picked))
		t.Log("\n" + got)
		assert.Contains(t, got, "> nightly-20261223")
		assert.Equal(t, listedVeleroBackups, strings.Count(got, "nightly-"))
	})
}

func TestReadVeleroSettings(t *testing.T) {
	settings, err := readVeleroSettings(t.TempDir())
	require.NoError(t, err)
	assert.Empty(t, settings)

	settings, err = readVeleroSettings(writeValuesFiles(t, map[string]string{"values-velero.yaml": `velero:
  deployNodeAgent: true
  configuration:
    backupStorageLocation:
      - {name: default, provider: aws, bucket: demo-velero, prefix: velero, accessMode: ReadOnly}
`}))
	require.NoError(t, err)
	assert.Equal(t, veleroSettings{bucket: "demo-velero", prefix: "velero", readOnly: true, nodeAgent: true}, settings)

	_, err = readVeleroSettings(writeValuesFiles(t, map[string]string{"values-velero.yaml": "velero: ["}))
	require.Error(t, err)
}

func TestS3VeleroBucket(t *testing.T) {
	page := func(token string, keys ...string) *s3.ListObjectsV2Output {
		output := &s3.ListObjectsV2Output{IsTruncated: aws.Bool(token != ""), NextContinuationToken: aws.String(token)}
		for _, key := range keys {
			output.Contents = append(output.Contents, s3Types.Object{Key: aws.String(key)})
		}
		return output
	}
	bucket := prefixedBucket{prefix: "velero/", bucket: s3VeleroBucket{name: "demo", client: &fake.S3API{
		ListObjectsOutputs: []*s3.ListObjectsV2Output{page("next", "velero/backups/a"), page("", "velero/backups/b")},
		GetObjectOutputs:   map[string]*s3.GetObjectOutput{"velero/backups/a": {Body: io.NopCloser(bytes.NewBufferString("content"))}},
	}}}

	keys, err := bucket.List(context.Background(), "backups/")
	require.NoError(t, err)
	assert.Equal(t, []string{"backups/a", "backups/b"}, keys, "without the prefix")
	content, err := bucket.Read(context.Background(), "backups/a")
	require.NoError(t, err)
	assert.Equal(t, "content", string(content))
	_, err = bucket.Read(context.Background(), "backups/b")
	require.ErrorContains(t, err, "backups/b")
}

func TestVolumeRestoreScreens(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	now := mustUTC(t, "2026-12-23T21:00:12Z")
	taken := now.Add(-20 * time.Hour)
	scope := recoveryScope{volumes: true, backups: veleroBackupsAt(now)}
	plan := recoveryPlan{Volumes: &volumeRestore{Backup: "nightly-20261223010012", Taken: &taken, FileCopies: []string{"grafana/grafana-data"}}}
	box := func(scope recoveryScope, plan recoveryPlan) string {
		got := strings.Join(scope.planLines(plan, false, now, ui.BoxContentWidth()), "\n")
		t.Log("\n" + got)
		return strings.Join(strings.Fields(got), " ")
	}

	overview := strings.Join(scope.overviewLines(screenWidth), "\n")
	assertFitsScreen(t, overview)
	assert.Contains(t, overview, "from a Velero backup, up to 23 Dec 01:00 UTC")

	got := box(scope, plan)
	assert.Contains(t, got, "Other disks changes after 23 Dec 01:00:12 UTC (20 hours ago)")
	assert.Contains(t, got, "The disks are restored from the Velero backup of 23 Dec 01:00 UTC")
	assert.Contains(t, got, "You merge a pull request with the recovery settings")
	assert.Contains(t, got, "The apps start 7. You merge a pull request with the normal settings again", "without a database")
	assert.Contains(t, got, "File copies")
	assert.Contains(t, got, "grafana/grafana-data")
	assert.Contains(t, got, "deployNodeAgent")

	scope.velero.nodeAgent = true
	assert.NotContains(t, box(scope, plan), "File copies", "the node agent restores them")

	scope.volumes, plan.Volumes = false, &volumeRestore{}
	got = box(scope, plan)
	assert.Contains(t, got, "Other disks everything: you chose not to restore them")
	assert.NotContains(t, got, "Velero")
}

// The plan file says which backup, so a rerun takes the same one.
func TestVolumesInThePlanFile(t *testing.T) {
	taken := mustUTC(t, "2026-12-23T01:00:12Z")
	want := recoveryPlan{Cluster: "acme", Volumes: &volumeRestore{Backup: "nightly", Taken: &taken, Namespaces: []string{"grafana"}}}
	contents, err := want.render()
	require.NoError(t, err)
	var got recoveryPlan
	require.NoError(t, yaml.Unmarshal(contents, &got))
	assert.Equal(t, want.Volumes, got.Volumes)

	contents, err = recoveryPlan{}.render()
	require.NoError(t, err)
	assert.NotContains(t, string(contents), "volumes")
}

// useVeleroBackup puts the backups in the Velero bucket.
func useVeleroBackup(t *testing.T, backups ...kubernetes.VeleroBackup) {
	t.Helper()
	savedRead, savedDisks := readVeleroBackupsFn, readVeleroBackupDisksFn
	t.Cleanup(func() { readVeleroBackupsFn, readVeleroBackupDisksFn = savedRead, savedDisks })
	readVeleroBackupsFn = func(context.Context, veleroSettings) ([]kubernetes.VeleroBackup, error) { return backups, nil }
	readVeleroBackupDisksFn = func(_ context.Context, _ veleroSettings, backup string) (kubernetes.VeleroBackupDisks, error) {
		return kubernetes.VeleroBackupDisks{Namespaces: []string{"in-" + backup}}, nil
	}
}

// setUpVolumesTest is setUpRecoverTest with a Velero bucket that holds the backups.
func setUpVolumesTest(t *testing.T, backups ...kubernetes.VeleroBackup) (*[]string, *[]BootstrapClusterArgs, *[]string) {
	t.Helper()
	_, _, commits := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderAWS)
	useConfigRepo(t)
	withDisasterRecovery(constants.OldestDatabaseRecoveryKubeAidVersion)
	config.ParsedGeneralConfig.Cloud.DisasterRecovery.VeleroBackupsBucketName = "demo-velero"
	recordReadiness(t, "", nil)

	useVeleroBackup(t, backups...)
	savedAsk := askVolumes
	t.Cleanup(func() { askVolumes = savedAsk })
	askVolumes = func([]kubernetes.VeleroBackup, int) (int, error) { t.Fatal("asked"); return 0, nil }
	return messages, bootstraps, commits
}

func TestPlanVolumes(t *testing.T) {
	now := time.Now()
	backups := veleroBackupsAt(now)
	expired := kubernetes.VeleroBackup{Name: "old", Taken: now.Add(-90 * time.Hour), Expires: now.Add(time.Hour)}
	restoredFrom := func(t *testing.T, args BootstrapClusterArgs) (from []kubernetes.DiskBackup) {
		t.Helper()
		restoreDisksFn = func(_ context.Context, _ client.Client, backup kubernetes.DiskBackup) (kubernetes.RestoredDisks, error) {
			from = append(from, backup)
			return kubernetes.RestoredDisks{Taken: now}, nil
		}
		args.BeforeAppSync(context.Background(), nil)
		return from
	}

	t.Run("--yes still asks, and the operator takes the newest", func(t *testing.T) {
		messages, bootstraps, commits := setUpVolumesTest(t, backups...)
		confirmRebuild(t)
		asked := 0
		askVolumes = func([]kubernetes.VeleroBackup, int) (int, error) { asked++; return 0, nil }
		assert.Empty(t, runStopping(t, messages, func() {
			RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery), Yes: true})
		}))
		assert.Equal(t, 1, asked)
		require.Len(t, *bootstraps, 1)
		assert.Equal(t, []string{"recovery settings"}, *commits, "the plan is saved, without a database too")
		assert.NotNil(t, (*bootstraps)[0].AfterAppsUp)
		assert.Equal(t, []kubernetes.DiskBackup{{Name: backups[0].Name, Namespaces: []string{"in-" + backups[0].Name}}},
			restoredFrom(t, (*bootstraps)[0]))
	})

	for name, tc := range map[string]struct {
		picked int
		want   []kubernetes.DiskBackup
	}{
		"an older one": {1, []kubernetes.DiskBackup{{Name: backups[1].Name, Namespaces: []string{"in-" + backups[1].Name}}}},
		"none":         {withoutVolumes, nil},
	} {
		t.Run("the operator picks "+name, func(t *testing.T) {
			messages, bootstraps, commits := setUpVolumesTest(t, backups...)
			stdinIsTerminal = func() bool { return true }
			askVolumes = func(offered []kubernetes.VeleroBackup, _ int) (int, error) {
				assert.Equal(t, backups, offered)
				return tc.picked, nil
			}
			askTypedClusterName = func(string) error { return nil }
			assert.Empty(t, runStopping(t, messages, func() {
				RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery)})
			}))
			require.Len(t, *bootstraps, 1)
			assert.Len(t, *commits, 1)
			assert.Equal(t, tc.want, restoredFrom(t, (*bootstraps)[0]))
		})
	}

	t.Run("cancelled", func(t *testing.T) {
		setUpVolumesTest(t, backups...)
		askVolumes = func([]kubernetes.VeleroBackup, int) (int, error) { return 0, huh.ErrUserAborted }
		_, err := newVolumeRestore(context.Background(), &recoveryScope{backups: backups})
		require.ErrorIs(t, err, huh.ErrUserAborted)
	})

	t.Run("no backup", func(t *testing.T) {
		messages, bootstraps, commits := setUpVolumesTest(t)
		assert.Empty(t, rebuildWithYes(t, messages))
		require.Len(t, *bootstraps, 1)
		assert.Empty(t, *commits)
		assert.Empty(t, restoredFrom(t, (*bootstraps)[0]))
	})

	t.Run("the bucket can't be read", func(t *testing.T) {
		messages, bootstraps, _ := setUpVolumesTest(t)
		readVeleroBackupsFn = func(context.Context, veleroSettings) ([]kubernetes.VeleroBackup, error) {
			return nil, errors.New("access denied")
		}
		assert.Contains(t, rebuildWithYes(t, messages), "access denied. Nothing was changed")
		assert.Empty(t, *bootstraps)
	})

	// Velero deletes an expired backup as soon as it runs.
	t.Run("only backups that expire", func(t *testing.T) {
		messages, bootstraps, _ := setUpVolumesTest(t, expired)
		report := rebuildWithYes(t, messages)
		assert.Contains(t, report, "accessMode")
		assert.Contains(t, report, "Nothing was changed")
		assert.Empty(t, *bootstraps)

		readClusterFolderFn = func(context.Context) (clusterFolder, error) {
			return clusterFolder{velero: veleroSettings{readOnly: true}}, nil
		}
		askVolumes = func([]kubernetes.VeleroBackup, int) (int, error) { return 0, nil }
		assert.Empty(t, rebuildWithYes(t, messages), "Velero deletes nothing from a read-only bucket")
		assert.Len(t, *bootstraps, 1)
	})

	t.Run("a backup that expires isn't offered", func(t *testing.T) {
		kept, expiring := lastingBackups(append([]kubernetes.VeleroBackup{expired}, backups...), now)
		assert.Equal(t, backups, kept)
		assert.Equal(t, 1, expiring)
	})
}

func TestVolumesOfAnUnfinishedRebuild(t *testing.T) {
	created := time.Now().Add(-time.Hour)
	for name, tc := range map[string]struct {
		volumes *volumeRestore
		backups []kubernetes.VeleroBackup
		want    []string
		refusal string
	}{
		"takes the same backup": {
			volumes: &volumeRestore{Backup: "picked", Namespaces: []string{"grafana"}},
			backups: []kubernetes.VeleroBackup{{Name: "newer", Taken: created.Add(-time.Hour)}, {Name: "init-1", Taken: created.Add(-2 * time.Hour)}},
			want:    []string{"picked"},
		},
		"stays without volumes":        {volumes: &volumeRestore{}},
		"a plan without volumes in it": {want: []string{""}},
		"the rebuilt cluster backed up": {
			volumes: &volumeRestore{Backup: "picked"},
			backups: []kubernetes.VeleroBackup{{Name: "init-2", Taken: created.Add(time.Minute)}},
			refusal: "Finish that recovery first",
		},
	} {
		t.Run(name, func(t *testing.T) {
			messages, bootstraps, _ := setUpVolumesTest(t, tc.backups...)
			readUnfinishedPlanFn = func(context.Context, recoverKind) (*recoveryPlan, error) {
				return &recoveryPlan{Cluster: "acme", Created: created, Volumes: tc.volumes}, nil
			}
			var from []string
			restoreDisksFn = func(_ context.Context, _ client.Client, backup kubernetes.DiskBackup) (kubernetes.RestoredDisks, error) {
				from = append(from, backup.Name)
				return kubernetes.RestoredDisks{}, nil
			}

			report := rebuildWithYes(t, messages)
			if tc.refusal != "" {
				assert.Contains(t, report, tc.refusal)
				assert.Empty(t, *bootstraps)
				return
			}
			assert.Empty(t, report)
			(*bootstraps)[0].BeforeAppSync(context.Background(), nil)
			assert.Equal(t, tc.want, from)
		})
	}
}

// What's left for a restore in place are databases only.
func TestLeftPlanHasNoVolumes(t *testing.T) {
	_, clusterDir, workTree := initClusterFolder(t)
	_, run := reportedRun(t)
	leaveKeycloak(run)
	run.plan.Volumes = &volumeRestore{Backup: "nightly"}
	require.NoError(t, run.finish()(context.Background(), clusterDir, "k8s/demo-cluster", workTree))
	assert.NotContains(t, readYAML(t, filepath.Join(clusterDir, recoveryPlanFile)), "volumes")
}

func TestReportOfVolumes(t *testing.T) {
	report := func(t *testing.T, change func(*recoveryScope, *databaseRestores)) string {
		t.Helper()
		scope, run := reportedRun(t)
		scope.volumes = true
		change(&scope, run)
		return strings.Join(strings.Fields(strings.ReplaceAll(rendered(t, rebuildReport(scope, run, time.Hour, "")), "│", "")), " ")
	}

	assert.Contains(t, report(t, func(scope *recoveryScope, run *databaseRestores) {
		scope.volumes, run.plan.Volumes = false, &volumeRestore{}
	}), "started empty, as you chose")

	var many []string
	for i := range 9 {
		many = append(many, fmt.Sprintf("app-%d/data", i))
	}
	got := report(t, func(scope *recoveryScope, _ *databaseRestores) {
		scope.disks = kubernetes.RestoredDisks{Taken: time.Now(), FilesMissing: many}
	})
	assert.Contains(t, got, "app-4/data and 4 more")
	assert.Contains(t, got, "velero.io/restore-name")
	assert.NotContains(t, got, "deployNodeAgent")

	got = report(t, func(scope *recoveryScope, _ *databaseRestores) {
		scope.disks = kubernetes.RestoredDisks{Taken: time.Now(), FilesMissing: many[:1], NoNodeAgent: true}
	})
	assert.Contains(t, got, "app-0/data")
	assert.Contains(t, got, "node agent")

	assert.Contains(t, report(t, func(scope *recoveryScope, _ *databaseRestores) { scope.velero.readOnly = true }), "ReadWrite")
}
