// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsCloudProvider "github.com/Obmondo/clusteraid/pkg/cloud/aws"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

// setUpRecoverTest is setUpPivotTest for recover: nothing on this machine is looked at, listened
// to or deleted, and the keys and the bootstrap are stubbed. The operator is at a terminal, and a
// test that means a kind passes --kind. Returns the stop messages and what the bootstrap was called
// with. Mutates package state — sequential only.
func setUpRecoverTest(t *testing.T, provider string) (*[]string, *[]BootstrapClusterArgs) {
	t.Helper()
	messages := setUpPivotTest(t)
	useLockBucket(t)

	origProvider, origSecrets, origTemp := globals.CloudProviderName, config.ParsedSecretsConfig, constants.TempDirectory
	origRead, origBootstrap, origInterrupt := readSealedSecretsKeyBackupsFn, bootstrapClusterFn, onInterruptFn
	origExists, origDelete, origRemove := k3dClusterExistsFn, deleteK3DClusterFn, removeAllFn
	origUnfinished, origServers, origFolder := readUnfinishedPlanFn, runningClusterServersFn, readDatabaseInventoryFn
	origClusterFolder, origConfirm, origTerminal := readClusterFolderFn, askTypedClusterName, stdinIsTerminal
	origRobot, origEKS := bareMetalCloudFn, oldEKSClusterFn
	origAskKind, origAnswers := askRecoverKindFn, mainClusterAnswersFn
	t.Cleanup(func() {
		globals.CloudProviderName, config.ParsedSecretsConfig, constants.TempDirectory = origProvider, origSecrets, origTemp
		readSealedSecretsKeyBackupsFn, bootstrapClusterFn, onInterruptFn = origRead, origBootstrap, origInterrupt
		k3dClusterExistsFn, deleteK3DClusterFn, removeAllFn = origExists, origDelete, origRemove
		readUnfinishedPlanFn, runningClusterServersFn, readDatabaseInventoryFn = origUnfinished, origServers, origFolder
		readClusterFolderFn, askTypedClusterName, stdinIsTerminal = origClusterFolder, origConfirm, origTerminal
		bareMetalCloudFn, oldEKSClusterFn = origRobot, origEKS
		askRecoverKindFn, mainClusterAnswersFn = origAskKind, origAnswers
	})

	stdinIsTerminal = func() bool { return true }
	askRecoverKindFn = func([]recoverKindChoice, bool) (recoverKind, error) { t.Fatal("asked what to recover"); return "", nil }
	mainClusterAnswersFn = func(context.Context) bool { return false }
	globals.CloudProviderName = provider
	config.ParsedSecretsConfig = &config.SecretsConfig{}
	constants.TempDirectory = filepath.Join(t.TempDir(), "absent")
	onInterruptFn = func(func()) func() { return func() {} }
	k3dClusterExistsFn = func(context.Context, string) (bool, error) { return false, nil }
	deleteK3DClusterFn = func(context.Context, string) error { t.Fatal("deleted k3d"); return nil }
	removeAllFn = func(string) error { t.Fatal("deleted the folder"); return nil }

	readSealedSecretsKeyBackupsFn = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
		return []kubernetes.SealedSecretsKeyBackup{{Name: "20261201.gz", Content: []byte("{}")}}, nil
	}
	readClusterFolderFn = func(context.Context) (clusterFolder, error) { return clusterFolder{}, nil }
	haveValuesFiles(t)
	readUnfinishedPlanFn = func(context.Context, recoverKind) (*recoveryPlan, error) { return nil, nil }
	runningClusterServersFn = func(context.Context, string) ([]string, error) { return nil, nil }
	askTypedClusterName = func(string) error { t.Fatal("asked to confirm"); return nil }
	bareMetalCloudFn = func() (bareMetalCloud, error) { return nil, errors.New("no Robot account in this test") }
	oldEKSClusterFn = func(context.Context, string) (awsCloudProvider.EKSLeft, error) {
		return awsCloudProvider.EKSLeft{}, nil
	}
	bootstraps := &[]BootstrapClusterArgs{}
	bootstrapClusterFn = func(_ context.Context, args BootstrapClusterArgs) {
		*bootstraps = append(*bootstraps, args)
	}
	return messages, bootstraps
}

func withDisasterRecovery(kubeAidVersion string) {
	config.ParsedGeneralConfig.Forks.KubeaidFork.Version = kubeAidVersion
	config.ParsedGeneralConfig.Cloud.DisasterRecovery = &config.DisasterRecoveryConfig{
		SealedSecretsBackupsBucketName: "acme-sealed-secrets",
	}
}

// Recover restores from the disaster-recovery backups clusteraid sets up only on AWS and
// Azure. Every other provider stops with a report naming it, before anything is read or
// bootstrapped; AWS and Azure get past that, to the check for the backups' config.
func TestRecoverClusterStopsWithoutDisasterRecoveryBackups(t *testing.T) {
	testCases := []struct {
		provider   string
		allowLocal string
		wantReport string
	}{
		{provider: constants.CloudProviderHetzner, wantReport: "disasterRecovery"},
		{provider: constants.CloudProviderBareMetal, wantReport: "bare-metal"},
		{provider: constants.CloudProviderLocal, wantReport: "local"},
		{provider: constants.CloudProviderLocal, allowLocal: "1", wantReport: "local"},
		{provider: constants.CloudProviderLocal, allowLocal: "true", wantReport: "disasterRecovery"},
		{provider: constants.CloudProviderAWS, wantReport: "disasterRecovery"},
		{provider: constants.CloudProviderAzure, wantReport: "disasterRecovery"},
	}
	for _, tc := range testCases {
		t.Run(tc.provider+" "+tc.allowLocal, func(t *testing.T) {
			messages, bootstraps := setUpRecoverTest(t, tc.provider)
			t.Setenv(constants.EnvNameTestAllowLocalRecover, tc.allowLocal)

			report := runStopping(t, messages, func() {
				RecoverCluster(context.Background(), RecoverClusterArgs{ManagementClusterName: "mgmt-acme", Kind: string(recoverKindDisasterRecovery)})
			})

			assert.Contains(t, report, tc.wantReport)
			assert.Empty(t, *bootstraps)
		})
	}
}

func TestRecoverClusterStopsOnAnOldKubeAid(t *testing.T) {
	messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderAWS)
	withDisasterRecovery("40.0.0")
	readSealedSecretsKeyBackupsFn = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
		t.Fatal("read the keys before checking the KubeAid version")
		return nil, nil
	}

	report := runStopping(t, messages, func() {
		RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery)})
	})

	assert.Contains(t, report, "KubeAid 40.0.0")
	assert.Contains(t, report, "Move the cluster to KubeAid "+constants.OldestSupportedKubeAidVersion+" or newer")
	assert.Empty(t, *bootstraps)
}

func TestRecoverClusterStopsWithoutKeyBackups(t *testing.T) {
	for name, read := range map[string]func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error){
		"the bucket can't be read": func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
			return nil, errors.New("access denied")
		},
		"the bucket is empty": func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
			return nil, nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderAWS)
			withDisasterRecovery("42.0.0")
			readSealedSecretsKeyBackupsFn = read

			report := runStopping(t, messages, func() {
				RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery)})
			})

			assert.Contains(t, report, "Nothing was changed")
			assert.Empty(t, *bootstraps)
		})
	}
}

// The keys go to the bootstrap in memory; with no Velero bucket there's nothing more to restore.
func TestRecoverClusterHandsTheKeysToTheBootstrap(t *testing.T) {
	messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderAWS)
	withDisasterRecovery("42.0.0")
	confirmRebuild(t)

	report := runStopping(t, messages, func() {
		RecoverCluster(context.Background(), RecoverClusterArgs{ManagementClusterName: "mgmt-acme", Kind: string(recoverKindDisasterRecovery)})
	})

	assert.Empty(t, report)
	require.Len(t, *bootstraps, 1)
	args := (*bootstraps)[0].CreateDevEnvArgs
	assert.True(t, args.IsPartOfDisasterRecovery)
	assert.Equal(t, "mgmt-acme", args.ManagementClusterName)
	assert.Equal(t, []kubernetes.SealedSecretsKeyBackup{{Name: "20261201.gz", Content: []byte("{}")}},
		args.SealedSecretsKeyBackups)
}

func TestKubeAidVersionTooOld(t *testing.T) {
	t.Parallel()

	tests := []struct {
		version   string
		wantOld   bool
		wantKnown bool
	}{
		{version: "41.0.0", wantOld: true, wantKnown: true},
		{version: "v0.21.5", wantOld: true, wantKnown: true},
		{version: constants.OldestSupportedKubeAidVersion, wantKnown: true},
		{version: "41.2.0", wantKnown: true},
		{version: "v42.0.0", wantKnown: true},
		{version: "main"},
		{version: "kd-32.9.1"},
	}
	for _, tc := range tests {
		t.Run(tc.version, func(t *testing.T) {
			t.Parallel()
			tooOld, known := kubeAidVersionTooOld(tc.version)
			assert.Equal(t, tc.wantOld, tooOld)
			assert.Equal(t, tc.wantKnown, known)
		})
	}
}

func TestCheckKubeAidVersion_LetsThroughWhatItCantCompare(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"", "main", "41.1.0"} {
		assert.NoError(t, checkKubeAidVersion(context.Background(), version), version)
	}
}

// Mutates package state — sequential only.
func TestRecoverLeftovers(t *testing.T) {
	setUp := func(t *testing.T, provider string, k3dExists bool) (folder string, deleted *[]string) {
		t.Helper()
		setUpRecoverTest(t, provider)
		folder = filepath.Join(t.TempDir(), "workspace")
		require.NoError(t, os.MkdirAll(folder, 0o750))
		constants.TempDirectory = folder

		deleted = &[]string{}
		k3dClusterExistsFn = func(_ context.Context, name string) (bool, error) { return k3dExists && name == "mgmt-acme", nil }
		deleteK3DClusterFn = func(_ context.Context, name string) error {
			*deleted = append(*deleted, "k3d "+name)
			return nil
		}
		removeAllFn = func(path string) error {
			*deleted = append(*deleted, "folder "+path)
			return nil
		}
		return folder, deleted
	}

	t.Run("--yes deletes the k3d cluster and the folder, once", func(t *testing.T) {
		folder, deleted := setUp(t, constants.CloudProviderAWS, true)
		c, recorded := testConsent(true, false, false)
		leftovers := newRecoverLeftovers("", c)

		leftovers.offerToDelete(context.Background())
		leftovers.offerToDelete(context.Background())

		assert.Equal(t, []string{"k3d mgmt-acme", "folder " + folder}, *deleted)
		assert.Empty(t, recorded.asked)
	})

	t.Run("asks on a terminal, and Keep deletes nothing", func(t *testing.T) {
		_, deleted := setUp(t, constants.CloudProviderAWS, true)
		c, recorded := testConsent(false, true, false)

		newRecoverLeftovers("", c).offerToDelete(context.Background())

		require.Len(t, recorded.asked, 1)
		assert.Equal(t, "Delete them now?", recorded.asked[0].question)
		assert.Equal(t, "Delete", recorded.asked[0].affirmative)
		assert.Empty(t, *deleted)
	})

	t.Run("without a terminal, deletes nothing", func(t *testing.T) {
		_, deleted := setUp(t, constants.CloudProviderAWS, true)
		c, recorded := testConsent(false, false, false)

		newRecoverLeftovers("", c).offerToDelete(context.Background())

		assert.Empty(t, recorded.asked)
		assert.Empty(t, *deleted)
	})

	t.Run("on Local, the k3d cluster is the cluster, not a leftover", func(t *testing.T) {
		folder, deleted := setUp(t, constants.CloudProviderLocal, true)
		c, _ := testConsent(true, false, false)

		newRecoverLeftovers("", c).offerToDelete(context.Background())

		assert.Equal(t, []string{"folder " + folder}, *deleted)
	})

	t.Run("lists the k3d cluster with why it matters", func(t *testing.T) {
		folder, _ := setUp(t, constants.CloudProviderAWS, true)

		found := newRecoverLeftovers("", consent{}).find(context.Background())

		lines := leftoverLines(found)
		require.Len(t, lines, 2)
		assert.Contains(t, lines[0], "mgmt-acme")
		assert.Contains(t, lines[0], "holds the sealed-secrets keys")
		assert.Contains(t, lines[1], folder)
		assert.Contains(t, keptLeftoversNote(found, ""), "k3d cluster delete mgmt-acme")
	})

	// A run with --yes that stops at a refusal.
	stopped := func(t *testing.T, terminal bool) (report, folder string, deleted []string) {
		t.Helper()
		messages, _ := setUpRecoverTest(t, constants.CloudProviderHetzner)
		folder = filepath.Join(t.TempDir(), "workspace")
		require.NoError(t, os.MkdirAll(folder, 0o750))
		constants.TempDirectory = folder
		stdinIsTerminal = func() bool { return terminal }
		k3dClusterExistsFn = func(context.Context, string) (bool, error) { return true, nil }
		deleteK3DClusterFn = func(_ context.Context, name string) error { deleted = append(deleted, "k3d "+name); return nil }
		removeAllFn = func(path string) error { deleted = append(deleted, "folder "+path); return nil }

		report = runStopping(t, messages, func() {
			RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery), Yes: true})
		})
		return report, folder, deleted
	}

	t.Run("a stop runs the offer on its way out, and --yes deletes without asking", func(t *testing.T) {
		report, folder, deleted := stopped(t, true)
		assert.Contains(t, report, "disasterRecovery")
		assert.Equal(t, []string{"k3d mgmt-acme", "folder " + folder}, deleted)
	})

	t.Run("a stop for want of a terminal keeps the k3d cluster, which the run didn't make", func(t *testing.T) {
		report, folder, deleted := stopped(t, false)
		assert.Contains(t, report, "pick and confirm every recovery")
		assert.Equal(t, []string{"folder " + folder}, deleted)
	})
}

// setUpDatabaseRecoverTest is setUpRecoverTest on a Hetzner VPN cluster whose databases back up,
// with the bucket's inventory and the kubeaid-config commits stubbed. Returns the stop messages,
// the bootstrap's args and each commit's message.
func setUpDatabaseRecoverTest(t *testing.T, kubeAidVersion string) (*[]string, *[]BootstrapClusterArgs, *[]string) {
	t.Helper()
	messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderHetzner)
	useRecoveryConfig(t, kubeAidVersion)

	savedInventory, savedCommit, savedTerminal := takeDatabaseInventoryFn, commitToKubeAidConfigFn, stdinIsTerminal
	savedDir, savedContents := globals.ConfigsDirectory, config.GeneralConfigFileContents
	t.Cleanup(func() {
		takeDatabaseInventoryFn, commitToKubeAidConfigFn, stdinIsTerminal = savedInventory, savedCommit, savedTerminal
		globals.ConfigsDirectory, config.GeneralConfigFileContents = savedDir, savedContents
	})

	globals.ConfigsDirectory = t.TempDir()
	require.NoError(t, os.WriteFile(globals.GeneralConfigFilePath(), []byte("cloud: {}\n"), 0o600))

	takeDatabaseInventoryFn = func(context.Context) ([]databaseInventory, error) {
		return []databaseInventory{restorableInventory(t)}, nil
	}
	stdinIsTerminal = func() bool { return true }
	commits := &[]string{}
	commitToKubeAidConfigFn = func(_ context.Context, _ bool, message string, _ clusterFolderChange) error {
		*commits = append(*commits, message)
		return nil
	}
	return messages, bootstraps, commits
}

// confirmRebuild answers a rebuild's questions: every database to its latest point, and the cluster's
// name typed. A test that offers Velero backups answers that question itself.
func confirmRebuild(t *testing.T) {
	t.Helper()
	stubDatabaseQuestions(t, true, time.Time{})
	askTypedClusterName = func(string) error { return nil }
}

// Commit 1 lands before the rebuild, and commit 2 once the apps are up.
func TestRecoverClusterCommitsAroundTheRebuild(t *testing.T) {
	messages, bootstraps, commits := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	confirmRebuild(t)

	report := runStopping(t, messages, func() {
		RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery)})
	})

	assert.Empty(t, report)
	require.Len(t, *bootstraps, 1)
	assert.Equal(t, []string{"recovery settings"}, *commits, "commit 1 comes before the rebuild")
	assert.Equal(t, 3, config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups.Revisions[constants.PostgresInstanceKeycloak])

	require.NotNil(t, (*bootstraps)[0].AfterAppsUp)
	(*bootstraps)[0].AfterAppsUp(context.Background())
	assert.Equal(t, []string{"recovery settings", "back to normal after the recovery"}, *commits)
}

// A person must pick and confirm every recovery. Without a terminal, recover stops before it reads or
// changes anything, whatever the kind and with --yes too.
func TestRecoverClusterNeedsATerminal(t *testing.T) {
	kinds := []recoverKind{"", recoverKindDisasterRecovery, recoverKindRestoreInPlace, recoverKindControlPlane, recoverKindDrill}
	for _, kind := range kinds {
		for _, yes := range []bool{false, true} {
			name := "--kind " + string(kind)
			if kind == "" {
				name = "no --kind"
			}
			if yes {
				name += " --yes"
			}
			t.Run(name, func(t *testing.T) {
				messages, bootstraps, commits := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
				useLockBucket(t).afterWrite = func() { t.Fatal("wrote the recovery lock") }
				stdinIsTerminal = func() bool { return false }
				readSealedSecretsKeyBackupsFn = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
					t.Fatal("read the key backups")
					return nil, nil
				}

				report := runStopping(t, messages, func() {
					RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(kind), Yes: yes})
				})

				assert.Contains(t, report, "A person must pick and confirm every recovery")
				assert.Contains(t, report, "Nothing was changed")
				assert.Empty(t, *commits)
				assert.Empty(t, *bootstraps)
			})
		}
	}
}

func TestRecoverClusterStopsBeforeAnyChange(t *testing.T) {
	t.Run("KubeAid can't restore a database", func(t *testing.T) {
		messages, bootstraps, commits := setUpDatabaseRecoverTest(t, "42.0.0")
		confirmRebuild(t)

		report := runStopping(t, messages, func() {
			RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery)})
		})

		assert.Contains(t, report, "KubeAid "+constants.OldestDatabaseRecoveryKubeAidVersion+" or newer")
		assert.Empty(t, *commits)
		assert.Empty(t, *bootstraps)
	})
}

// A cluster without database backups is rebuilt only once its name is typed, too.
func TestRecoverClusterConfirmsWithoutDatabaseBackups(t *testing.T) {
	setUp := func(t *testing.T) (*[]string, *[]BootstrapClusterArgs) {
		t.Helper()
		messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderAWS)
		withDisasterRecovery("42.0.0")
		stdinIsTerminal = func() bool { return true }
		return messages, bootstraps
	}
	run := func(t *testing.T, messages *[]string) string {
		t.Helper()
		return runStopping(t, messages, func() {
			RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery)})
		})
	}

	t.Run("confirmed", func(t *testing.T) {
		messages, bootstraps := setUp(t)
		asked := ""
		askTypedClusterName = func(name string) error { asked = name; return nil }

		assert.Empty(t, run(t, messages))
		assert.Equal(t, config.ParsedGeneralConfig.Cluster.Name, asked)
		assert.Len(t, *bootstraps, 1)
	})

	t.Run("cancelled", func(t *testing.T) {
		messages, bootstraps := setUp(t)
		cancelled := stubCancel(t)
		askTypedClusterName = func(string) error { return huh.ErrUserAborted }

		run(t, messages)
		assert.Equal(t, 1, *cancelled)
		assert.Empty(t, *bootstraps)
	})

	t.Run("--yes still asks for it", func(t *testing.T) {
		messages, bootstraps := setUp(t)
		asked := ""
		askTypedClusterName = func(name string) error { asked = name; return nil }

		assert.Empty(t, runStopping(t, messages, func() {
			RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery), Yes: true})
		}))
		assert.Equal(t, config.ParsedGeneralConfig.Cluster.Name, asked)
		assert.Len(t, *bootstraps, 1)
	})

	t.Run("no terminal", func(t *testing.T) {
		messages, bootstraps := setUp(t)
		stdinIsTerminal = func() bool { return false }

		assert.Contains(t, run(t, messages), "Nothing was changed. Run recover in a terminal.")
		assert.Empty(t, *bootstraps)
	})

	t.Run("kubeaid-config can't be read", func(t *testing.T) {
		messages, bootstraps := setUp(t)
		readClusterFolderFn = func(context.Context) (clusterFolder, error) { return clusterFolder{}, errors.New("no key") }

		assert.Contains(t, run(t, messages), "no key. Nothing was changed.")
		assert.Empty(t, *bootstraps)
	})
}

func haveValuesFiles(t *testing.T) {
	t.Helper()
	saved := missingValuesFilesFn
	t.Cleanup(func() { missingValuesFilesFn = saved })
	missingValuesFilesFn = func([]backedUpDatabase) []backedUpDatabase { return nil }
}
