// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils"
	gitUtils "github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

// recordReadiness replaces what startNetworkAndStorage and the restores wait for. fail makes the
// step of that name fail.
func recordReadiness(t *testing.T, fail string, failure error) *[]string {
	t.Helper()
	savedSync, savedHealthy, savedNetwork := syncArgoCDAppFn, waitForAppHealthyFn, waitForNetworkFn
	savedClasses, savedDisks, savedApps, savedCeph := waitForStorageClassesFn, restoreDisksFn, storageAppsFn, waitForCephFn
	t.Cleanup(func() {
		syncArgoCDAppFn, waitForAppHealthyFn, waitForNetworkFn = savedSync, savedHealthy, savedNetwork
		waitForStorageClassesFn, restoreDisksFn, storageAppsFn, waitForCephFn = savedClasses, savedDisks, savedApps, savedCeph
	})

	steps := &[]string{}
	step := func(name string) error {
		*steps = append(*steps, name)
		if name == fail {
			return failure
		}
		return nil
	}
	waitForNetworkFn = func(context.Context, client.Client) error { return step("network") }
	syncArgoCDAppFn = func(_ context.Context, name string, _ []*argoCDV1Alpha1.SyncOperationResource) error {
		return step("sync " + name)
	}
	waitForAppHealthyFn = func(_ context.Context, name string) error { return step("healthy " + name) }
	storageAppsFn = func(context.Context) ([]kubernetes.StorageApp, error) { return nil, step("find storage apps") }
	waitForCephFn = func(context.Context, client.Client) error { return step("ceph ready") }
	waitForStorageClassesFn = func(_ context.Context, _ client.Client, names []string) error {
		return step(fmt.Sprintf("classes %q", names))
	}
	restoreDisksFn = func(context.Context, client.Client, kubernetes.DiskBackup) (kubernetes.RestoredDisks, error) {
		return kubernetes.RestoredDisks{Taken: time.Now()}, step("disks")
	}
	return steps
}

func writeInto(t *testing.T, file, content string) string {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
	require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	return file
}

// useConfigRepo gives the cluster a kubeaid-config repo. setUpRecoverTest picks the folder it is cloned in.
func useConfigRepo(t *testing.T) {
	t.Helper()
	repo, err := gitUtils.ParseURL("https://git.example.com/acme/kubeaid-config.git")
	require.NoError(t, err)
	config.ParsedGeneralConfig.Forks.KubeaidConfigFork.ParsedURL = repo
	config.ParsedGeneralConfig.Forks.KubeaidConfigFork.Directory = "demo-cluster"
}

// The network comes first, then each storage app until it works. Ceph is asked itself.
func TestStartNetworkAndStorage(t *testing.T) {
	apps := func(context.Context) ([]kubernetes.StorageApp, error) {
		return []kubernetes.StorageApp{{Name: "zfs-localpv"}, {Name: "rook-ceph", Ceph: true}}, nil
	}

	steps := recordReadiness(t, "", nil)
	storageAppsFn = apps
	require.NoError(t, startNetworkAndStorage(context.Background(), nil))
	assert.Equal(t, []string{"network", "sync zfs-localpv", "healthy zfs-localpv", "sync rook-ceph", "ceph ready"}, *steps)

	steps = recordReadiness(t, "network", errors.New("node down"))
	require.ErrorContains(t, startNetworkAndStorage(context.Background(), nil), "node down")
	assert.Equal(t, []string{"network"}, *steps)

	recordReadiness(t, "find storage apps", errors.New("no Argo CD"))
	require.ErrorContains(t, startNetworkAndStorage(context.Background(), nil), "no Argo CD")

	recordReadiness(t, "healthy zfs-localpv", errors.New("no pool"))
	storageAppsFn = apps
	require.ErrorContains(t, startNetworkAndStorage(context.Background(), nil), "starting zfs-localpv: no pool")
}

func TestWaitForDatabaseStorage(t *testing.T) {
	dir := t.TempDir()
	named := writeInto(t, filepath.Join(dir, "a.yaml"), "global: {postgresql: {storageClass: fast}}")
	unnamed := writeInto(t, filepath.Join(dir, "b.yaml"), "global: {postgresql: {size: 5Gi}}")
	alsoUnnamed := writeInto(t, filepath.Join(dir, "c.yaml"), "global: {postgresql: {storageClass: \"\"}}")

	steps := recordReadiness(t, "", nil)
	require.NoError(t, waitForDatabaseStorage(context.Background(), nil, nil))
	assert.Empty(t, *steps, "no database, so nothing to check")

	require.NoError(t, waitForDatabaseStorage(context.Background(), nil, []string{named, unnamed, alsoUnnamed}))
	assert.Equal(t, []string{`classes ["fast" ""]`}, *steps)

	require.Error(t, waitForDatabaseStorage(context.Background(), nil, []string{filepath.Join(dir, "absent.yaml")}))
}

// Velero's disks need the storage, and can bring the databases' storage class with them.
func TestPrepareForAppsOrder(t *testing.T) {
	setUpRecoverTest(t, constants.CloudProviderAWS)
	useConfigRepo(t)
	keycloak := backedUpDatabase{instance: constants.PostgresInstanceKeycloak, namespace: constants.NamespaceKeycloak}
	writeInto(t, filepath.Join(utils.GetClusterDir(), appValuesFile(keycloak)), "global: {postgresql: {storageClass: fast}}")
	plan := recoveryPlan{Databases: []databaseRestore{{Instance: keycloak.instance, database: keycloak}}}

	steps := recordReadiness(t, "", nil)
	scope := recoveryScope{volumes: true}
	require.NoError(t, prepareForApps(context.Background(), nil, &scope, plan))
	assert.Equal(t, []string{"network", "find storage apps", "disks", `classes ["fast"]`}, *steps)
	assert.False(t, scope.disks.Taken.IsZero(), "the report says when the backup was taken")

	steps = recordReadiness(t, "", nil)
	require.NoError(t, prepareForApps(context.Background(), nil, &recoveryScope{}, recoveryPlan{}))
	assert.Equal(t, []string{"network", "find storage apps"}, *steps, "without Velero there are no disks")
}

// A rebuild that isn't ready stops before any app starts, and says how to carry on.
func TestRecoverClusterStopsWhenNotReady(t *testing.T) {
	for name, tc := range map[string]struct {
		fail    string
		failure error
		want    []string
	}{
		"no network": {fail: "network", failure: errors.New("node down"), want: []string{
			"Stopped before the apps started: node down", "The backups are untouched", "it carries on from here",
		}},
		"disks missing": {fail: "disks", failure: fmt.Errorf("%w: 2 errors", kubernetes.ErrDisksIncomplete), want: []string{
			"2 errors", "To carry on without what's missing",
		}},
	} {
		t.Run(name, func(t *testing.T) {
			messages, bootstraps, _ := setUpVolumesTest(t, kubernetes.VeleroBackup{Name: "nightly", Taken: time.Now()})
			recordReadiness(t, tc.fail, tc.failure)
			confirmRebuild(t)
			askVolumes = func([]kubernetes.VeleroBackup, int) (int, error) { return 0, nil }

			report := runStopping(t, messages, func() {
				RecoverCluster(context.Background(), RecoverClusterArgs{Kind: string(recoverKindDisasterRecovery)})
				require.Len(t, *bootstraps, 1)
				(*bootstraps)[0].BeforeAppSync(context.Background(), nil)
			})
			for _, want := range tc.want {
				assert.Contains(t, report, want)
			}
		})
	}
}
