// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

var crmBucket = testCRM.bucket()

// addDrillCRM puts an app's own Postgres in the live cluster, beside a database no drill can restore.
// It returns the plan the drill went on with.
func addDrillCRM(t *testing.T) *drillPlan {
	t.Helper()
	savedAsk := askBucketKeys
	t.Cleanup(func() {
		askBucketKeys, skippedBuckets, typedBucketKeys = savedAsk, map[backupsBucket]bool{}, map[backupsBucket]config.S3Credentials{}
	})
	readClusterFolderFn = func(context.Context) (clusterFolder, error) {
		return clusterFolder{data: foundData{
			databases:  []foundDatabase{{testCRM, 2}},
			unrestored: []unrestoredDatabase{{name: "orders", engine: engineMariaDB, backedUp: true}},
			unread:     []string{"vendor"},
		}}, nil
	}
	readDatabaseInventoryFn = func(_ context.Context, database backedUpDatabase, revision int) (databaseInventory, error) {
		inventory := restorableInventory(t)
		inventory.backedUpDatabase, inventory.Revision = database, revision
		return inventory, nil
	}
	plan := &drillPlan{}
	prepare := prepareDrillFilesFn
	prepareDrillFilesFn = func(run *drillRun, ctx context.Context, auth transport.AuthMethod) error {
		*plan = run.plan
		return prepare(run, ctx, auth)
	}
	return plan
}

func restoredNames(plan drillPlan) []string {
	var names []string
	for _, restore := range plan.restores() {
		names = append(names, restore.Instance)
	}
	return names
}

func TestDrillRestoresAnAppsPostgres(t *testing.T) {
	messages, _, _, _ := setUpDrill(t)
	plan := addDrillCRM(t)
	var asked []string
	askDrillBucketKeys = func(bucket string) (*config.S3Credentials, error) {
		asked = append(asked, bucket)
		return &config.S3Credentials{AccessKeyID: "reads-" + bucket, SecretAccessKey: "x"}, nil
	}

	require.Empty(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }))
	assert.Equal(t, []string{"keycloak", "crm"}, restoredNames(*plan))
	assert.Equal(t, []string{testBackupsBucket, "acme-backups"}, asked, "each bucket has its own keys")
	assert.Equal(t, "reads-acme-backups", plan.keys[crmBucket].AccessKeyID)
	assert.False(t, plan.liveKeys)
}

func TestDrillOfAClusterWithOnlyAppDatabases(t *testing.T) {
	messages, _, _, _ := setUpDrill(t)
	plan := addDrillCRM(t)
	config.ParsedGeneralConfig.Cluster.Type = constants.ClusterTypeWorkload
	config.ParsedGeneralConfig.Cloud.DisasterRecovery = nil
	config.ParsedSecretsConfig.DisasterRecovery = nil
	takeDatabaseInventoryFn = func(context.Context) ([]databaseInventory, error) {
		t.Fatal("there's no bucket to read")
		return nil, nil
	}

	require.Empty(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }))
	assert.Equal(t, []string{"crm"}, restoredNames(*plan))
}

// The keys in secrets.yaml can't read the app's bucket.
func TestDrillAsksForTheKeysOfAnAppsBucket(t *testing.T) {
	denied := func() {
		readable := readDatabaseInventoryFn
		readDatabaseInventoryFn = func(ctx context.Context, database backedUpDatabase, revision int) (databaseInventory, error) {
			if _, typed := typedBucketKeys[database.bucket()]; !typed {
				return databaseInventory{}, errors.New("access denied")
			}
			return readable(ctx, database, revision)
		}
	}

	t.Run("without keys the database is only listed", func(t *testing.T) {
		messages, _, _, _ := setUpDrill(t)
		plan := addDrillCRM(t)
		denied()
		askBucketKeys = func(string, string) (*config.S3Credentials, error) { return nil, nil }

		require.Empty(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }))
		assert.Equal(t, []string{"keycloak"}, restoredNames(*plan))
		assert.Equal(t, "orders (MariaDB: planned), crm (Postgres: its backups can't be read)", notListedNames(plan.notTested))
	})

	t.Run("typed keys go into the copy", func(t *testing.T) {
		messages, _, _, _ := setUpDrill(t)
		plan := addDrillCRM(t)
		denied()
		askBucketKeys = func(string, string) (*config.S3Credentials, error) {
			return &config.S3Credentials{AccessKeyID: "typed", SecretAccessKey: "x"}, nil
		}
		askDrillBucketKeys = func(bucket string) (*config.S3Credentials, error) {
			assert.Equal(t, testBackupsBucket, bucket, "asked twice")
			return &config.S3Credentials{AccessKeyID: "read-only-id"}, nil
		}

		require.Empty(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }))
		assert.Equal(t, []string{"keycloak", "crm"}, restoredNames(*plan))
		assert.Equal(t, "typed", plan.keys[crmBucket].AccessKeyID)
		assert.Contains(t, strings.Join(drillPlanLines(*plan), "\n"), "your keys for acme-backups")
	})
}

// When kubeaid-config can't be read, ClusterAid's own databases are still tested.
func TestDrillWithoutTheAppsCharts(t *testing.T) {
	messages, _, _, _ := setUpDrill(t)
	plan := addDrillCRM(t)
	readClusterFolderFn = func(context.Context) (clusterFolder, error) { return clusterFolder{}, errors.New("no key") }

	require.Empty(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }))
	assert.Equal(t, []string{"keycloak"}, restoredNames(*plan))
}

func TestDrillBoxesNameWhatIsntTested(t *testing.T) {
	plan := testDrillPlan(t, useDrillConfig(t))
	plan.notTested = []unrestoredDatabase{{name: "shop-orders", engine: engineMariaDB, backedUp: true}, {name: "chat", engine: engineMongoDB}}
	plan.unread = []string{"vendor"}
	plan.Databases[0].Instance = "customer-relations"

	boxes := map[string][]string{
		"Drill plan": drillPlanLines(plan),
		"Result":     drillResultLines(plan, []drillResult{{restore: plan.Databases[0], took: 1}}),
	}
	for title, lines := range boxes {
		box := ui.RenderBox(title, ui.Accent, lines...)
		t.Log("\n" + box)
		assert.Contains(t, box, "Not tested shop-orders (MariaDB: planned), chat (MongoDB: no backup)")
		assert.Contains(t, box, "Not read   vendor: couldn't read their charts")
		assert.Contains(t, box, "CUSTOMER-RELATIONS ")
	}
}

// crmDrill renders a drill of a CRM whose Postgres settings are in its chart's defaults, its values
// file and its Argo CD app.
func crmDrill(t *testing.T) (live *config.GeneralConfig, plan drillPlan, clusterDir string) {
	t.Helper()
	const apps, chart = "config/k8s/demo/argocd-apps/", "kubeaid/argocd-helm-charts/crm/"
	repos := writeRepos(t, map[string]string{
		apps + "templates/crm.yaml": testApp("crm", strings.Replace(kubeAidSource("crm", "values-crm.yaml"), "helm: {",
			"helm: {valuesObject: {global: {postgresql: {parameters: {max_connections: '200'}}}}, ", 1)),
		apps + "values-crm.yaml":   "global: {postgresql: {size: 20Gi, backups: {enabled: true}, extraSecret: from-another-app}}\n",
		chart + "Chart.yaml":       "apiVersion: v2\nname: crm\nversion: 1.0.0\n",
		chart + "values.yaml":      "global: {postgresql: {instanceName: crm, imageName: crm-postgres:18, size: 1Gi}}\n",
		chart + "templates/a.yaml": addonsPostgres,
	})
	live = useDrillConfig(t)
	live.Forks.KubeaidConfigFork.URL, live.Forks.KubeaidFork.URL = testConfigURL, testKubeAidURL
	plan = testDrillPlan(t, live)
	plan.Databases = []databaseRestore{crmRestore()}
	plan.Databases[0].database = testCRM
	plan.keys = map[backupsBucket]config.S3Credentials{crmBucket: {AccessKeyID: "crm-id", SecretAccessKey: "crm-secret"}}

	databases, err := drillDatabases(t.Context(), plan, live, repos)
	require.NoError(t, err)
	savedSeal := sealDrillSecretFn
	t.Cleanup(func() { sealDrillSecretFn = savedSeal })
	sealDrillSecretFn = func(_ context.Context, file string, _ []byte) error {
		return os.WriteFile(file, []byte("kind: SealedSecret\nmetadata:\n  name: sealed\n"), 0o600)
	}
	config.ParsedGeneralConfig = drillConfig(live, plan)
	config.ParsedSecretsConfig = &config.SecretsConfig{Hetzner: &config.HetznerCredentials{APIToken: "live-token"}}
	clusterDir = filepath.Join(t.TempDir(), "k8s", testDrill)
	require.NoError(t, (&drillRun{plan: plan, live: live, databases: databases}).render(t.Context(), clusterDir))
	return live, plan, clusterDir
}

func TestDrillFilesOfAnAppsDatabase(t *testing.T) {
	live, plan, clusterDir := crmDrill(t)
	require.NoError(t, checkDrillFiles(clusterDir, plan, live))

	postgres := subMap(t, subMap(t, readYAML(t, filepath.Join(clusterDir, "argocd-apps/values-drill-crm.yaml")), "global"), "postgresql")
	assert.Equal(t, "20Gi", postgres["size"])
	assert.Equal(t, "crm-postgres:18", postgres["imageName"], "from the chart's defaults")
	assert.Equal(t, map[string]any{"max_connections": "200"}, postgres["parameters"], "from the Argo CD app")
	assert.Equal(t, map[string]any{"enabled": false}, postgres["backups"])
	assert.NotContains(t, postgres, "extraSecret")

	file := filepath.Join(clusterDir, "databases/crm/object-store.yaml")
	store := readYAML(t, file)
	configuration := subMap(t, subMap(t, store, "spec"), "configuration")
	assert.Equal(t, "s3://acme-backups/apps/crm", configuration["destinationPath"])

	configuration["destinationPath"] = "s3://acme-backups/apps/other"
	require.NoError(t, writeYAML(file, store))
	require.ErrorContains(t, checkDrillFiles(clusterDir, plan, live), "reads s3://acme-backups/apps/other")
}

func TestDrillKeysAreCheckedInEachBucket(t *testing.T) {
	plan := testDrillPlan(t, useDrillConfig(t))
	plan.Databases = append(plan.Databases[:1:1], crmRestore())
	plan.Databases[1].database = testCRM
	plan.keys[crmBucket] = config.S3Credentials{AccessKeyID: "crm-id"}
	info := fakeObject{body: backupInfo("DONE", "2026-12-20 02:00:30+00:00")}
	buckets := map[string]*fakeBucket{
		"read-only-id": {objects: map[string]fakeObject{"cnpg/keycloakx/keycloak/revision-2/base/20261220T020000/backup.info": info}},
		"crm-id":       {objects: map[string]fakeObject{}},
	}
	clientOf := func(_ backupsBucket, keys config.S3Credentials) awsServices.S3API { return buckets[keys.AccessKeyID] }

	require.ErrorContains(t, checkBackupsReadable(t.Context(), clientOf, plan), "of the bucket acme-backups")
	buckets["crm-id"].objects["apps/crm/revision-3/base/20261220T020000/backup.info"] = info
	require.NoError(t, checkBackupsReadable(t.Context(), clientOf, plan))
}

func TestDrillListsDumpsAsNotTested(t *testing.T) {
	setUpDrill(t)
	readClusterFolderFn = func(context.Context) (clusterFolder, error) {
		return clusterFolder{data: foundData{dumps: []dumpedDatabase{{name: "chat", engine: engineMongoDB}}}}, nil
	}
	_, data, err := readDrillBackups(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "chat (MongoDB: planned)", notListedNames(data.unrestored))
}
