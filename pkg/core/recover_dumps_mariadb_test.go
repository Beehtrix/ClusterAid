// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchV1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

// shopMariaDBValues turns on the MariaDB of kubeaid-addons, which any app's chart can use.
const shopMariaDBValues = `global:
  mariadb:
    enabled: true
    instanceName: shop
    image: mariadb:11.8.2
    storage: {size: 8Gi}
    databases: [{name: shop}, {name: stock}]
    backup:
      enabled: true
      schedule: "0 2 * * *"
      s3: {bucket: acme-dumps, endpoint: s3.acme.test, region: eu-1, credentialsSecret: shop-backup}
`

const matomoValues = `mariadb:
  enabled: true
  logicalbackup: {enabled: true, provider: s3, s3bucket: acme-dumps, s3endpoint: "https://s3.acme.test"}
`

func TestKubeAidMariaDBDumps(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	data, err := findData(context.Background(), kubeAidDumpRepos(t, map[string]string{
		"kubeaid-addons": shopMariaDBValues, "matomo": matomoValues,
	}))
	require.NoError(t, err)
	require.Empty(t, data.unread)
	require.Len(t, data.dumps, 2, "%+v", data.unrestored)
	slices.SortFunc(data.dumps, func(a, b dumpedDatabase) int { return strings.Compare(a.name, b.name) })
	matomo, shop := data.dumps[0], data.dumps[1]

	assert.Equal(t, "matomo-mariadb", matomo.objectName)
	assert.Equal(t, "matomo-mariadb/logicalbackup/logical_backups/", matomo.folder)
	assert.Contains(t, matomo.job().Spec.Template.Spec.Containers[0].Command[2], "mariadb")

	assert.Equal(t, backupsBucket{"https://s3.acme.test", "acme-dumps"}, shop.bucket)
	assert.Equal(t, "mariadb/shop/", shop.folder)
	assert.Equal(t, []string{"shop", "stock"}, shop.mariaDB.databases, "a dump of everything would bring back the old root password")

	shop.taken = mustUTC(t, "2026-12-26T02:00:03Z")
	restores := shop.mariaDBRestores()
	require.Len(t, restores, 2)
	spec, _, _ := unstructured.NestedMap(restores[1].Object, "spec")
	assert.Equal(t, "stock", spec["database"])
	assert.Equal(t, "2026-12-26T02:00:03Z", spec["targetRecoveryTime"])
	assert.Equal(t, map[string]any{"name": "shop"}, spec["mariaDbRef"])
	assert.NotEmpty(t, spec["podMetadata"], "the network policies go by its labels")
	bucket, _, _ := unstructured.NestedString(spec, "s3", "bucket")
	assert.Equal(t, "acme-dumps", bucket)
	assert.NotContains(t, spec, "args", "they're mariadb-dump's")
}

func TestMariaDBDumpThatStaysPlanned(t *testing.T) {
	object := func(kind string, spec map[string]any) unstructured.Unstructured {
		if kind != engineMariaDB {
			spec["mariaDbRef"] = map[string]any{"name": "shop"}
		}
		made := unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		made.SetGroupVersionKind(mariaDBGVK)
		made.SetKind(kind)
		made.SetName("shop")
		return made
	}
	storage := map[string]any{"s3": map[string]any{"bucket": "dumps", "endpoint": "s3.acme.test"}}
	server := object(engineMariaDB, map[string]any{})

	for name, test := range map[string]struct {
		object unstructured.Unstructured
		why    string
	}{
		"no databases named": {object("Backup", map[string]any{"storage": storage}), whyNoDatabases},
		"on a volume":        {object("Backup", map[string]any{"storage": map[string]any{"volume": map[string]any{}}}), whyNoBucket},
		"copies of the disk": {object("PhysicalBackup", map[string]any{}), whyPhysical},
	} {
		t.Run(name, func(t *testing.T) {
			_, why, backedUp := mariaDBDump(&server, []unstructured.Unstructured{test.object})
			assert.True(t, backedUp)
			assert.Equal(t, test.why, why)
		})
	}

	template := object("PhysicalBackup", map[string]any{"schedule": map[string]any{"suspend": true}})
	_, _, backedUp := mariaDBDump(&server, []unstructured.Unstructured{template})
	assert.False(t, backedUp, "a template for new replicas is no backup")

	some := object("Backup", map[string]any{"storage": storage, "databases": []any{"shop"}})
	dump, why, _ := mariaDBDump(&server, []unstructured.Unstructured{some})
	assert.Empty(t, why)
	assert.Empty(t, dump.mariaDB.databases, "a dump of the app's own databases is loaded whole")
	assert.Equal(t, "http://s3.acme.test", dump.bucket.endpoint)
}

func TestMariaDBDumpTime(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"backup.2026-12-26T02:00:03Z.sql.gz", "backup.2026-12-26T02:00:03Z.gzip.sql", "backup.2026-12-26T02:00:03Z.sql"} {
		taken, isDump := mariaDBDumpTime(name)
		assert.True(t, isDump, name)
		assert.Equal(t, mustUTC(t, "2026-12-26T02:00:03Z"), taken)
	}
	_, isDump := mariaDBDumpTime("physicalbackup-20261226020003.xb.gz")
	assert.False(t, isDump)
}

func shopDump(t *testing.T) dumpedDatabase {
	t.Helper()
	return dumpedDatabase{
		name: "shop", engine: engineMariaDB, app: "shop", namespace: "shop", kind: mariaDBGVK, objectName: "shop",
		bucket: backupsBucket{"https://s3.acme.test", "acme-dumps"}, folder: "mariadb/shop/",
		key: "mariadb/shop/backup.2026-12-26T02:00:03Z.sql.gz", taken: mustUTC(t, "2026-12-26T02:00:03Z"),
		mariaDB: &mariaDBBackup{spec: map[string]any{}, databases: []string{"shop", "stock"}},
	}
}

func runningMariaDB(t *testing.T, w *dumpWorld) {
	t.Helper()
	server := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{
			"image": "mariadb:11.8.2", "rootPasswordSecretKeyRef": map[string]any{"name": "shop-root", "key": "password"},
		},
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
	}}
	server.SetGroupVersionKind(mariaDBGVK)
	server.SetNamespace("shop")
	server.SetName("shop")
	require.NoError(t, w.client.Create(t.Context(), server))
}

// finishRestore plays the operator for one Restore.
func finishRestore(t *testing.T, w *dumpWorld, name, reason string) {
	t.Helper()
	restore := &unstructured.Unstructured{}
	restore.SetGroupVersionKind(mariaDBRestoreGVK)
	key := client.ObjectKey{Namespace: "shop", Name: name}
	require.Eventually(t, func() bool { return w.client.Get(context.Background(), key, restore) == nil }, time.Second, time.Millisecond)
	conditions := []any{map[string]any{"type": "Complete", "status": "True", "reason": reason}}
	require.NoError(t, unstructured.SetNestedSlice(restore.Object, conditions, "status", "conditions"))
	require.NoError(t, w.client.Update(context.Background(), restore))
}

func TestLoadMariaDB(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	w := setUpDumpTest(t)
	runningMariaDB(t, w)
	dump := shopDump(t)
	result := make(chan error, 1)

	go func() { result <- loadDump(context.Background(), w.client, dump) }()
	finishRestore(t, w, "clusteraid-restore-mariadb-shop-1", "JobComplete")
	finishRestore(t, w, "clusteraid-restore-mariadb-shop-2", "JobFailed")
	require.ErrorContains(t, <-result, "clusteraid-restore-mariadb-shop-2 failed")
	loaded, err := dump.loaded(t.Context(), w.client)
	require.NoError(t, err)
	assert.False(t, loaded)

	check := &batchV1.Job{}
	require.NoError(t, w.client.Get(t.Context(), client.ObjectKey{Namespace: "shop", Name: dump.jobName()}, check))
	assert.Equal(t, "shop,stock", literalEnv(check.Spec.Template.Spec.Containers[0].Env)["RESTORE_DATABASES"])

	// A rerun checks and loads only the database that's missing.
	go func() { result <- loadDump(context.Background(), w.client, dump) }()
	require.Eventually(t, func() bool {
		job := &batchV1.Job{}
		err := w.client.Get(context.Background(), client.ObjectKeyFromObject(check), job)
		return err == nil && literalEnv(job.Spec.Template.Spec.Containers[0].Env)["RESTORE_DATABASES"] == "stock"
	}, time.Second, time.Millisecond)
	finishRestore(t, w, "clusteraid-restore-mariadb-shop-2", "JobComplete")
	require.NoError(t, <-result)
	loaded, err = dump.loaded(t.Context(), w.client)
	require.NoError(t, err)
	assert.True(t, loaded)
}

func TestMariaDBWithDataGetsNoRestore(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	w := setUpDumpTest(t)
	w.exitCode = exitAlreadyHasData
	runningMariaDB(t, w)

	require.ErrorIs(t, loadDump(t.Context(), w.client, shopDump(t)), errAlreadyHasData)
	restores := &unstructured.UnstructuredList{}
	restores.SetGroupVersionKind(mariaDBRestoreGVK)
	require.NoError(t, w.client.List(t.Context(), restores))
	assert.Empty(t, restores.Items)
}

// Velero restores MariaDB's disk, which is why it can have data on a rebuilt cluster.
func TestMariaDBBackWithItsDisk(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	scope := dumpScope(shopDump(t))
	scope.volumes, scope.disks.Taken = true, mustUTC(t, "2026-12-26T01:00:00Z")
	assert.Contains(t, strings.Join(scope.overviewLines(68), " "), "its disk from Velero, or its newest dump")

	scope.dumps[0].left = errAlreadyHasData
	assert.False(t, scope.dumpsLeft())
	assert.Empty(t, scope.leftDumpSteps())
	assert.Equal(t, "✓ back with its disk, from the Velero backup of 26 Dec 01:00 UTC", scope.dumpRow(&scope.dumps[0]).text)
}

func TestMariaDBCheckNeedsAPassword(t *testing.T) {
	_, err := shopDump(t).emptyCheckJob(&unstructured.Unstructured{Object: map[string]any{}}, nil)
	assert.ErrorContains(t, err, "couldn't check that it's empty")
}
