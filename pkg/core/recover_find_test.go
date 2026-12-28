// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	goGit "github.com/go-git/go-git/v5"
	gitObject "github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

const (
	testKubeAidURL = "https://github.com/Obmondo/KubeAid.git"
	testConfigURL  = "ssh://git@git.acme.test:2223/acme/kubeaid-config.git"

	// addonsPostgres takes the same settings as kubeaid-addons' Postgres, with defaults in the chart.
	addonsPostgres = `{{- $pg := .Values.global.postgresql }}
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: {{ $pg.instanceName }}-pgsql}
spec:
  {{- if $pg.backups.enabled }}
  plugins:
    - name: barman-cloud.cloudnative-pg.io
      isWALArchiver: true
      parameters: {barmanObjectName: {{ $pg.instanceName }}-pgsql-backups, serverName: "revision-{{ $pg.revision }}"}
  {{- end }}
  bootstrap:
    {{- if $pg.recover.enabled }}
    recovery: {source: {{ $pg.instanceName }}-pgsql}
    {{- else }}
    initdb: {database: app}
    {{- end }}
  {{- if $pg.recover.enabled }}
  externalClusters:
    - name: {{ $pg.instanceName }}-pgsql
      plugin:
        name: barman-cloud.cloudnative-pg.io
        parameters: {barmanObjectName: {{ $pg.instanceName }}-pgsql-backups, serverName: "revision-{{ $pg.recover.revision }}"}
  {{- end }}
{{- if $pg.backups.enabled }}
---
apiVersion: barmancloud.cnpg.io/v1
kind: ObjectStore
metadata: {name: {{ $pg.instanceName }}-pgsql-backups}
spec:
  configuration:
    destinationPath: {{ $pg.backups.destinationPath }}
    endpointURL: https://s3.acme.test
{{- end }}
`
	addonsDefaults = "global: {postgresql: {instanceName: crm, revision: 0, recover: {enabled: false}, backups: {enabled: false}}}\n"
)

func testApp(name, sources string) string {
	return fmt.Sprintf(`apiVersion: argoproj.io/v1alpha1
kind: Application
metadata: {name: %s, namespace: argocd}
spec:
  destination: {namespace: %s-ns, server: https://kubernetes.default.svc}
  project: kubeaid
  sources:
    - {repoURL: "https://git.acme.test/acme/kubeaid-config", targetRevision: HEAD, ref: values}
%s`, name, name, sources)
}

func kubeAidSource(chart, valuesFile string) string {
	return fmt.Sprintf(`    - repoURL: git@github.com:Obmondo/kubeaid.git
      path: argocd-helm-charts/%s
      helm: {valueFiles: [$values/k8s/demo/argocd-apps/%s]}
`, chart, valuesFile)
}

// writeRepos writes the files of a KubeAid and a kubeaid-config clone.
func writeRepos(t *testing.T, files map[string]string) appRepos {
	t.Helper()
	root := t.TempDir()
	files["config/k8s/demo/argocd-apps/Chart.yaml"] = "apiVersion: v2\nname: root\nversion: 1.0.0\n"
	for name, content := range files {
		file := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
		require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
	}
	return appRepos{
		kubeAidURL: testKubeAidURL, kubeAidDir: filepath.Join(root, "kubeaid"),
		configURL: testConfigURL, configDir: filepath.Join(root, "config"),
		clusterDir: filepath.Join(root, "config/k8s/demo"),
	}
}

func TestRepoName(t *testing.T) {
	t.Parallel()
	for _, url := range []string{
		"git@git.acme.test:acme/config.git", "https://git.acme.test/acme/config", "https://git.acme.test/Acme/config.git/",
		"ssh://git@git.acme.test:2223/acme/config.git",
	} {
		assert.Equal(t, "git.acme.test/acme/config", repoName(url), url)
	}
	assert.NotEqual(t, repoName("https://git.acme.test/acme/config"), repoName("https://git.acme.test/acme/other"))
}

// Databases are found by the objects the apps create, whether their settings are in the values
// file, in the chart's defaults, or under a customer's own keys.
func TestFindData(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	const apps, charts = "config/k8s/demo/argocd-apps/", "kubeaid/argocd-helm-charts/"
	addonsChart := func(files map[string]string, name string) {
		files[charts+name+"/Chart.yaml"] = "apiVersion: v2\nname: " + name + "\nversion: 1.0.0\n"
		files[charts+name+"/values.yaml"] = addonsDefaults
		files[charts+name+"/templates/pg.yaml"] = addonsPostgres
	}
	backups := func(instance string, revision int) string {
		return fmt.Sprintf("global:\n  postgresql:\n    instanceName: %s\n    revision: %d\n    backups:\n      enabled: true\n"+
			"      destinationPath: s3://acme-backups/apps/%s/\n", instance, revision, instance)
	}

	files := map[string]string{
		// Its backups are in the values file.
		apps + "templates/crm.yaml": testApp("crm", kubeAidSource("crm", "values-crm.yaml")),
		apps + "values-crm.yaml":    backups("crm", 3),
		// All of its Postgres is in the chart's defaults, so nothing in git says it has one.
		apps + "templates/wiki.yaml": testApp("wiki", kubeAidSource("wiki", "values-wiki.yaml")),
		apps + "values-wiki.yaml":    "",
		// ClusterAid's own database is read from general.yaml.
		apps + "templates/keycloakx.yaml": testApp("keycloakx", kubeAidSource("keycloakx", "values-keycloakx.yaml")),
		apps + "values-keycloakx.yaml":    backups("keycloak", 1),
		// A customer's own chart, with other keys and the older backup settings.
		apps + "templates/shop.yaml": testApp("shop", `    - {repoURL: "https://git.acme.test/acme/kubeaid-config", path: charts/shop}
`),
		"config/charts/shop/Chart.yaml":  "apiVersion: v2\nname: shop\nversion: 1.0.0\n",
		"config/charts/shop/values.yaml": "db: {name: shop}\n",
		"config/charts/shop/templates/all.yaml": `apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: {{ .Values.db.name }}-db}
spec: {backup: {barmanObjectStore: {destinationPath: "s3://shop-backups"}}}
---
apiVersion: k8s.mariadb.com/v1alpha1
kind: MariaDB
metadata: {name: orders}
---
apiVersion: k8s.mariadb.com/v1alpha1
kind: Backup
metadata: {name: orders-nightly}
spec: {mariaDbRef: {name: orders}}
`,
		// Manifests without a chart.
		apps + "templates/plain.yaml": testApp("plain", `    - {repoURL: "https://git.acme.test/acme/kubeaid-config", path: k8s/demo/plain}
`),
		"config/k8s/demo/plain/mongo.yaml": "apiVersion: mongodbcommunity.mongodb.com/v1\nkind: MongoDBCommunity\nmetadata: {name: events}\n",
		"config/k8s/demo/plain/search.yaml": `apiVersion: apps/v1
kind: StatefulSet
metadata: {name: search, labels: {app.kubernetes.io/name: opensearch}}
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: opensearch-s3-snapshot-create}
`,
		"config/k8s/demo/plain/loki.yaml": "apiVersion: v1\nkind: ConfigMap\nmetadata: {name: loki, labels: {app.kubernetes.io/name: loki}}\n" +
			"data: {config.yaml: \"schema_config:\\n  configs:\\n  - object_store: s3\\n\"}\n",
		"config/k8s/demo/plain/notes.yaml": "{{ not yaml",
		// A chart somewhere else.
		apps + "templates/vendor.yaml": testApp("vendor", "    - {repoURL: \"https://charts.vendor.test\", chart: vendor, targetRevision: 1.0.0}\n"),
	}
	for _, chart := range []string{"crm", "wiki", "keycloakx"} {
		addonsChart(files, chart)
	}
	files[charts+"wiki/values.yaml"] = strings.Replace(addonsDefaults, "crm", "wiki", 1)

	repos := writeRepos(t, files)
	data, err := findData(context.Background(), repos)
	require.NoError(t, err)

	crm := backedUpDatabase{instance: "crm", namespace: "crm-ns", appDatabase: appDatabase{
		App: "crm", Namespace: "crm-ns", ValuesFile: "argocd-apps/values-crm.yaml",
		Endpoint: "https://s3.acme.test", Bucket: "acme-backups", Folder: "apps/crm",
	}}
	assert.Equal(t, []foundDatabase{{crm, 3}}, data.databases)
	assert.Equal(t, "apps/crm/revision-3/", crm.backupFolder(3))
	assert.ElementsMatch(t, []unrestoredDatabase{
		{name: "wiki", engine: "Postgres"},
		{name: "shop-db", engine: "Postgres", backedUp: true, backups: "s3://shop-backups/shop-db"},
		{name: "orders", engine: "MariaDB", backedUp: true, why: whyNoBucket},
		{name: "events", engine: "MongoDB"},
		{name: "plain", engine: "OpenSearch", backedUp: true, why: whyUnknownJob},
	}, data.unrestored)
	assert.Equal(t, []string{"plain"}, data.inBuckets)
	assert.Equal(t, []string{"vendor"}, data.unread)

	t.Run("what a restore commits is what the chart takes", func(t *testing.T) {
		restore := defaultRestore(databaseInventory{backedUpDatabase: crm, Revision: 3, BaseBackups: restorableInventory(t).BaseBackups})
		require.NoError(t, setRecoverySettings(context.Background(), filepath.Join(repos.clusterDir, crm.ValuesFile), restore))
		apps, err := clusterApps(context.Background(), repos)
		require.NoError(t, err)
		for i := range apps {
			if apps[i].Name != "crm" {
				continue
			}
			objects, err := appObjects(context.Background(), &apps[i], repos, "")
			require.NoError(t, err)
			assert.NoError(t, checkRestoreSettings(&objects[0], restore))
			return
		}
		t.Fatal("no crm app")
	})
}

// The plan and the report go by a database's name, so two with the same one are only listed.
func TestSharedNamesAreOnlyListed(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	database := func(instance, namespace string) foundDatabase {
		return foundDatabase{backedUpDatabase: backedUpDatabase{
			instance: instance, namespace: namespace, appDatabase: appDatabase{App: namespace, ValuesFile: "values-" + namespace + ".yaml", Bucket: "b", Folder: namespace},
		}}
	}
	data := foundData{databases: []foundDatabase{
		database("chat", "chat"), database("chat", "chat-staging"), database("crm", "crm"), database("keycloak", "other-login"),
	}}
	data.listShared()
	assert.Equal(t, []foundDatabase{database("crm", "crm")}, data.databases)
	require.Len(t, data.unrestored, 3)
	assert.Equal(t, "chat in chat-staging", data.unrestored[1].name)
	assert.Equal(t, "keycloak in other-login", data.unrestored[2].name)
}

// One's restore settings would change the other too.
func TestDatabasesInOneValuesFileAreOnlyListed(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	second := foundDatabase{backedUpDatabase: testCRM}
	second.instance = "crm-reports"
	data := foundData{databases: []foundDatabase{{backedUpDatabase: testCRM}, second}}
	data.listShared()
	assert.Empty(t, data.databases)
	assert.Len(t, data.unrestored, 2)
}

func TestBrokenAppsFolder(t *testing.T) {
	repos := writeRepos(t, map[string]string{"config/k8s/demo/argocd-apps/templates/crm.yaml": "{{ broken"})
	_, err := findData(context.Background(), repos)
	assert.ErrorContains(t, err, "reading the Argo CD apps")
}

func TestReadAppInventories(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	savedRead, savedAsk := readDatabaseInventoryFn, askBucketKeys
	reset := func() {
		typedBucketKeys, skippedBuckets = map[backupsBucket]config.S3Credentials{}, map[backupsBucket]bool{}
	}
	t.Cleanup(func() { readDatabaseInventoryFn, askBucketKeys = savedRead, savedAsk; reset() })

	in := func(name, bucket string) foundDatabase {
		return foundDatabase{backedUpDatabase{instance: name, namespace: name, appDatabase: appDatabase{App: name, Bucket: bucket, Folder: name}}, 1}
	}
	databases := []foundDatabase{in("open", "ours"), in("crm", "theirs"), in("wiki", "theirs")}
	readDatabaseInventoryFn = func(_ context.Context, database backedUpDatabase, revision int) (databaseInventory, error) {
		if database.Bucket == "theirs" && typedBucketKeys[database.bucket()].AccessKeyID != "right" {
			return databaseInventory{}, errors.New("access denied")
		}
		return databaseInventory{backedUpDatabase: database, Revision: revision}, nil
	}
	asked := 0
	answer := func(ids ...string) {
		reset()
		asked = 0
		askBucketKeys = func(bucket, _ string) (*config.S3Credentials, error) {
			assert.Equal(t, "theirs", bucket)
			asked++
			if ids[asked-1] == "" {
				return nil, nil
			}
			return &config.S3Credentials{AccessKeyID: ids[asked-1], SecretAccessKey: "s"}, nil
		}
	}
	names := func(inventories []databaseInventory) (names []string) {
		for _, inventory := range inventories {
			names = append(names, inventory.instance)
		}
		return names
	}

	answer("wrong", "right")
	inventories, unread, err := readAppInventories(context.Background(), databases, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"open", "crm", "wiki"}, names(inventories))
	assert.Empty(t, unread)
	assert.Equal(t, 2, asked, "asked again after the wrong key, and once for the bucket")

	answer("")
	inventories, unread, err = readAppInventories(context.Background(), databases, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"open"}, names(inventories))
	require.Len(t, unread, 2)
	assert.Equal(t, "s3://theirs/crm/revision-1", unread[0].backups)
	assert.Contains(t, unread[0].restoreText(), "can't be read")
	assert.Equal(t, 1, asked, "the next app in that bucket doesn't ask again")

	answer()
	_, unread, err = readAppInventories(context.Background(), databases, false)
	require.NoError(t, err)
	assert.Len(t, unread, 2, "without a terminal there's nobody to ask")

	reset()
	askBucketKeys = func(string, string) (*config.S3Credentials, error) { return nil, huh.ErrUserAborted }
	_, _, err = readAppInventories(context.Background(), databases, true)
	assert.ErrorIs(t, err, huh.ErrUserAborted)
}

func TestBucketKeysQuestionFits(t *testing.T) {
	var id, secret string
	for _, question := range bucketKeysQuestions("acme-kubernetes-backups", "shop-orders", &id, &secret) {
		question.Focus()
		got := question.View()
		t.Log("\n" + got)
		assertFitsScreen(t, got)
	}
}

// testCRM is the database of an app ClusterAid doesn't set up itself.
var testCRM = backedUpDatabase{instance: "crm", namespace: "crm", appDatabase: appDatabase{
	App: "crm", Namespace: "crm", ValuesFile: "argocd-apps/values-crm.yaml", Bucket: "acme-backups", Folder: "apps/crm",
}}

func crmRestore() databaseRestore {
	app := testCRM.appDatabase
	return databaseRestore{
		Instance: "crm", Restore: restoreLatest, FromRevision: 3, NewRevision: 4, OldRevision: 3, App: &app, database: testCRM,
	}
}

// The plan file says where an app's database is, so a later run needs no search.
func TestAppDatabaseInTheCommits(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	savedEmpty := backupFolderEmptyFn
	t.Cleanup(func() { backupFolderEmptyFn = savedEmpty })
	backupFolderEmptyFn = func(context.Context, backedUpDatabase, int) (bool, error) { return true, nil }

	repoDir, clusterDir, workTree := initClusterFolder(t)
	valuesFile := filepath.Join(clusterDir, testCRM.ValuesFile)
	require.NoError(t, os.WriteFile(valuesFile, []byte("global: {postgresql: {revision: 3}}\n"), 0o600))
	plan := recoveryPlan{Cluster: "demo-cluster", Kind: string(recoverKindDisasterRecovery), Databases: []databaseRestore{crmRestore()}}
	require.NoError(t, recoverySettings(plan)(context.Background(), clusterDir, "k8s/demo-cluster", workTree))

	postgresql := func() map[string]any { return subMap(t, subMap(t, readYAML(t, valuesFile), "global"), "postgresql") }
	assert.Equal(t, 4, postgresql()["revision"])
	assert.Contains(t, postgresql(), "recover")
	generalConfig, err := os.ReadFile(filepath.Join(clusterDir, generalConfigCopyFile))
	require.NoError(t, err)
	assert.NotContains(t, string(generalConfig), "crm", "general.yaml holds only ClusterAid's own revisions")

	_, err = workTree.Add(".")
	require.NoError(t, err)
	_, err = workTree.Commit("test", &goGit.CommitOptions{
		Author: &gitObject.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
	})
	require.NoError(t, err)
	repo, err := goGit.PlainOpen(repoDir)
	require.NoError(t, err)
	read, err := unfinishedPlanIn(repo, "k8s/demo-cluster/"+recoveryPlanFile, recoverKindDisasterRecovery)
	require.NoError(t, err)
	assert.Equal(t, testCRM, read.Databases[0].database)

	// What was left stays in the plan, for a restore in place to carry on with.
	run := &databaseRestores{plan: plan}
	run.leave(context.Background(), 0, "", errors.New("access denied"))
	require.NoError(t, run.finish()(context.Background(), clusterDir, "k8s/demo-cluster", workTree))
	left := readYAML(t, filepath.Join(clusterDir, recoveryPlanFile))
	assert.Equal(t, string(recoverKindRestoreInPlace), left["kind"])
	assert.Contains(t, postgresql(), "recover", "the failed copy keeps its settings")
}

func TestReportOfAnAppDatabaseThatFailed(t *testing.T) {
	scope, run := reportedRun(t)
	run.plan.Databases = append(run.plan.Databases, crmRestore())
	run.left, run.leftWhy = []databaseRestore{crmRestore()}, []string{"after 12m 4s, its restore failed"}

	got := rendered(t, rebuildReport(scope, run, time.Hour, ""))

	assert.Contains(t, got, "✗ not restored: after 12m 4s")
	assert.Contains(t, got, "Find out what stopped crm")
	assert.Contains(t, got, "--kind restore-in-place")
}

func TestRebuildWaitsForAppDatabases(t *testing.T) {
	setUp := func(t *testing.T) (*inPlaceWorld, *databaseRestores) {
		t.Helper()
		w := setUpInPlaceTest(t)
		savedTimeout := databaseRestoreTimeout
		t.Cleanup(func() { databaseRestoreTimeout = savedTimeout })
		databaseRestoreTimeout = 20 * time.Millisecond
		keycloak := unfinishedKeycloak().Databases[0]
		return w, &databaseRestores{plan: recoveryPlan{Databases: []databaseRestore{keycloak, crmRestore()}}}
	}

	t.Run("restored", func(t *testing.T) {
		w, run := setUp(t)
		require.NoError(t, w.client.Create(context.Background(), databaseCluster(testCRM, "new", 4, 3, "")))
		_, err := run.waitForAppDatabases(context.Background(), w.client)
		require.NoError(t, err)
		assert.Empty(t, run.left)
		assert.Equal(t, []string{"base backup crm"}, w.events, "Keycloak was waited for while its app started")
	})

	t.Run("not there, and left for now", func(t *testing.T) {
		w, run := setUp(t)
		w.answer(t, nil, leaveForNow)
		_, err := run.waitForAppDatabases(context.Background(), w.client)
		require.NoError(t, err)
		require.Len(t, run.left, 1)
		assert.Equal(t, "crm", run.left[0].Instance)
		assert.Equal(t, []string{"ask crm"}, w.events)
	})
}

// The key of an app's bucket is never saved, so a run that carries on asks for it again.
func TestCarryingOnAsksForTheBucketKeyAgain(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	savedPlan, savedRead, savedAsk := readUnfinishedPlanFn, readDatabaseInventoryFn, askBucketKeys
	t.Cleanup(func() {
		readUnfinishedPlanFn, readDatabaseInventoryFn, askBucketKeys = savedPlan, savedRead, savedAsk
		typedBucketKeys = map[backupsBucket]config.S3Credentials{}
	})
	readUnfinishedPlanFn = func(context.Context, recoverKind) (*recoveryPlan, error) {
		return &recoveryPlan{Databases: []databaseRestore{crmRestore()}}, nil
	}
	readDatabaseInventoryFn = func(_ context.Context, database backedUpDatabase, _ int) (databaseInventory, error) {
		if _, typed := typedBucketKeys[database.bucket()]; !typed {
			return databaseInventory{}, errors.New("access denied")
		}
		return databaseInventory{backedUpDatabase: database}, nil
	}
	askBucketKeys = func(string, string) (*config.S3Credentials, error) {
		return &config.S3Credentials{AccessKeyID: "id", SecretAccessKey: "s"}, nil
	}

	_, refusal := unfinishedRebuild(context.Background(), false)
	assert.Contains(t, refusal, "access denied", "nobody to ask")
	plan, refusal := unfinishedRebuild(context.Background(), true)
	assert.Empty(t, refusal)
	assert.NotNil(t, plan)
}

// TestKubeAidAppDatabases checks that the databases of KubeAid's own charts are found, and that they
// take the settings of a restore.
func TestKubeAidAppDatabases(t *testing.T) {
	kubeAidDir := os.Getenv(envKubeAidDir)
	if kubeAidDir == "" {
		t.Skip(envKubeAidDir + " isn't set : run make check-kubeaid-charts")
	}
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	files := map[string]string{}
	for _, app := range []string{"gitea", "harbor", "nextcloud"} {
		files["config/k8s/demo/argocd-apps/templates/"+app+".yaml"] = testApp(app, kubeAidSource(app, "values-"+app+".yaml"))
		files["config/k8s/demo/argocd-apps/values-"+app+".yaml"] = "global: {postgresql: {revision: 2, backups: " +
			"{enabled: true, provider: aws, destinationPath: \"s3://acme-backups/cnpg/" + app + "\", aws: {enableKube2IAMIntegration: false}}}}\n"
	}
	// Without backups, its Postgres is only listed.
	files["config/k8s/demo/argocd-apps/values-nextcloud.yaml"] = ""
	files["config/k8s/demo/argocd-apps/templates/matomo.yaml"] = testApp("matomo", kubeAidSource("matomo", "values-matomo.yaml"))
	files["config/k8s/demo/argocd-apps/values-matomo.yaml"] = ""
	repos := writeRepos(t, files)
	repos.kubeAidDir = kubeAidDir

	data, err := findData(context.Background(), repos)
	require.NoError(t, err)
	assert.Empty(t, data.unread)
	require.Len(t, data.databases, 2)
	for i, app := range []string{"gitea", "harbor"} {
		assert.Equal(t, app, data.databases[i].instance)
		assert.Equal(t, 2, data.databases[i].revision)
		assert.Equal(t, "cnpg/"+app+"/revision-2/", data.databases[i].backupFolder(2))
	}
	assert.Contains(t, data.unrestored, unrestoredDatabase{name: "nextcloud", engine: "Postgres"})
	assert.True(t, slices.ContainsFunc(data.unrestored, func(d unrestoredDatabase) bool { return d.engine == engineMariaDB }))
}
