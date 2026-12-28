// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsCloudProvider "github.com/Obmondo/clusteraid/pkg/cloud/aws"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

// rebuildWithYes rebuilds with --yes, which answers none of the questions: confirmRebuild does.
func rebuildWithYes(t *testing.T, messages *[]string) string {
	t.Helper()
	confirmRebuild(t)
	return runStopping(t, messages, func() {
		RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery), Yes: true})
	})
}

// --yes doesn't skip the check.
func TestRecoverClusterStopsWhileTheOldServersRun(t *testing.T) {
	testCases := []struct {
		name    string
		running []string
		err     error
		want    []string
	}{
		{"one", []string{"demo-cp-1"}, nil, []string{"1 server running on Hetzner: demo-cp-1.", "Nothing was changed"}},
		{"many", []string{"a", "b", "c", "d", "e", "f", "g"}, nil, []string{"7 servers", "a, b, c, d, e, and 2 more."}},
		{"Hetzner doesn't answer", nil, errors.New("timed out"), []string{"timed out. Nothing was changed."}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			messages, bootstraps, commits := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
			runningClusterServersFn = func(context.Context, string) ([]string, error) { return testCase.running, testCase.err }
			readSealedSecretsKeyBackupsFn = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) {
				t.Fatal("read the keys while the old servers run")
				return nil, nil
			}

			report := rebuildWithYes(t, messages)

			for _, want := range testCase.want {
				assert.Contains(t, report, want)
			}
			assert.Empty(t, *commits)
			assert.Empty(t, *bootstraps)
		})
	}

	t.Run("other providers aren't asked", func(t *testing.T) {
		setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
		globals.CloudProviderName = constants.CloudProviderAWS
		runningClusterServersFn = func(context.Context, string) ([]string, error) { return []string{"a"}, nil }
		assert.Empty(t, oldServersRefusal(context.Background()))
	})
}

func TestRecoverClusterStopsWhileTheOldEKSClusterExists(t *testing.T) {
	testCases := []struct {
		name string
		left awsCloudProvider.EKSLeft
		err  error
		want []string
	}{
		{
			"the control plane",
			awsCloudProvider.EKSLeft{ControlPlane: "ACTIVE", Workers: []string{"i-1"}},
			nil,
			[]string{"still exists (ACTIVE)", "delete it and its EC2 servers", "Nothing was changed", "--kind restore-in-place"},
		},
		{"only workers", awsCloudProvider.EKSLeft{Workers: []string{"i-1", "i-2"}}, nil, []string{"still has 2 servers running on EC2", "i-1, i-2"}},
		{"AWS doesn't answer", awsCloudProvider.EKSLeft{}, errors.New("timed out"), []string{"timed out. Nothing was changed."}},
		{"gone", awsCloudProvider.EKSLeft{}, nil, nil},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			messages, bootstraps := setUpRecoverTest(t, constants.CloudProviderAWS)
			withDisasterRecovery(constants.OldestDatabaseRecoveryKubeAidVersion)
			config.ParsedGeneralConfig.Cloud.AWS = &config.AWSConfig{EKS: true}
			t.Cleanup(func() { config.ParsedGeneralConfig.Cloud.AWS = nil })
			oldEKSClusterFn = func(context.Context, string) (awsCloudProvider.EKSLeft, error) { return testCase.left, testCase.err }

			report := rebuildWithYes(t, messages)

			for _, want := range testCase.want {
				assert.Contains(t, report, want)
			}
			if testCase.want == nil {
				assert.Empty(t, report)
				assert.Len(t, *bootstraps, 1)
				return
			}
			assert.Empty(t, *bootstraps)
		})
	}
}

// A rerun after the recovery settings were merged finds the new servers, and the databases' backups
// in the folder the plan names, not in the one general.yaml has by now.
func TestRecoverClusterCarriesOnWithAnUnfinishedRebuild(t *testing.T) {
	setUp := func(t *testing.T, newFolder func(databaseInventory) databaseInventory) (*[]string, *[]BootstrapClusterArgs) {
		t.Helper()
		messages, bootstraps, _ := setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
		restore := defaultRestore(restorableInventory(t))
		readUnfinishedPlanFn = func(_ context.Context, kind recoverKind) (*recoveryPlan, error) {
			assert.Equal(t, recoverKindDisasterRecovery, kind)
			return &recoveryPlan{Cluster: "acme", Kind: string(kind), Databases: []databaseRestore{restore}}, nil
		}
		readDatabaseInventoryFn = func(_ context.Context, database backedUpDatabase, revision int) (databaseInventory, error) {
			assert.Equal(t, restore.NewRevision, revision)
			return newFolder(databaseInventory{backedUpDatabase: database, Revision: revision}), nil
		}
		takeDatabaseInventoryFn = func(context.Context) ([]databaseInventory, error) {
			t.Fatal("looked for backups in the new folder")
			return nil, nil
		}
		runningClusterServersFn = func(context.Context, string) ([]string, error) { return []string{"acme-new"}, nil }
		return messages, bootstraps
	}

	t.Run("carries on", func(t *testing.T) {
		committed := false
		messages, bootstraps := setUp(t, func(empty databaseInventory) databaseInventory { return empty })
		commitToKubeAidConfigFn = func(context.Context, bool, string, clusterFolderChange) error {
			committed = true
			return nil
		}

		assert.Empty(t, rebuildWithYes(t, messages))
		require.Len(t, *bootstraps, 1)
		assert.True(t, committed)
		assert.NotNil(t, (*bootstraps)[0].AfterAppsUp, "the settings still go back to normal")
	})

	t.Run("the databases have new backups", func(t *testing.T) {
		messages, bootstraps := setUp(t, func(inventory databaseInventory) databaseInventory {
			inventory.BaseBackups = restorableInventory(t).BaseBackups
			return inventory
		})

		assert.Contains(t, rebuildWithYes(t, messages), "already brought keycloak back")
		assert.Empty(t, *bootstraps)
	})
}
