// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchV1 "k8s.io/api/batch/v1"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

func testMongoDump(t *testing.T) dumpedDatabase {
	t.Helper()
	return dumpedDatabase{
		name: "events", engine: engineMongoDB, app: "graylog", namespace: "graylog", kind: mongoDBGVK, objectName: "events",
		bucket: backupsBucket{"https://s3.acme.test", "acme-dumps"}, folder: "graylog/",
		backupPod: coreV1.PodTemplateSpec{Spec: coreV1.PodSpec{Containers: []coreV1.Container{{Name: "backup", Image: "mongodb-backup"}}}},
		command:   []string{"python3"}, key: "graylog/2026-12-26_03-45-00_UTC.gz", taken: mustUTC(t, "2026-12-26T03:45:00Z"),
	}
}

// dumpWorld is a new cluster in which each restore Job ends with exitCode as soon as it's made.
type dumpWorld struct {
	client   client.Client
	events   []string
	exitCode int32
	message  string
}

func setUpDumpTest(t *testing.T) *dumpWorld {
	t.Helper()
	savedSync, savedHealthy, savedResources, savedCRDs := syncArgoCDAppFn, waitForAppHealthyFn, appResourcesFn, appsWithCRDsFn
	savedPoll, savedReady, savedStart, savedLog := restorePollInterval, dumpDatabaseTimeout, dumpPodStartTimeout, globals.LogFilePath
	t.Cleanup(func() {
		syncArgoCDAppFn, waitForAppHealthyFn, appResourcesFn, appsWithCRDsFn = savedSync, savedHealthy, savedResources, savedCRDs
		restorePollInterval, dumpDatabaseTimeout, dumpPodStartTimeout, globals.LogFilePath = savedPoll, savedReady, savedStart, savedLog
	})
	restorePollInterval, dumpDatabaseTimeout, dumpPodStartTimeout = time.Millisecond, 50*time.Millisecond, 50*time.Millisecond
	globals.LogFilePath = filepath.Join(t.TempDir(), "run.log")

	w := &dumpWorld{}
	w.client = fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			job, isJob := obj.(*batchV1.Job)
			if !isJob {
				return c.Create(ctx, obj, opts...)
			}
			w.events = append(w.events, "restore "+job.Name)
			condition := batchV1.JobComplete
			if w.exitCode != 0 {
				condition = batchV1.JobFailed
			}
			job.Status.Conditions = []batchV1.JobCondition{{Type: condition, Status: coreV1.ConditionTrue}}
			if err := c.Create(ctx, job); err != nil {
				return err
			}
			return client.IgnoreAlreadyExists(c.Create(ctx, &coreV1.Pod{
				ObjectMeta: metaV1.ObjectMeta{
					Namespace: job.Namespace, Name: job.Name + "-x", Labels: map[string]string{batchV1.JobNameLabel: job.Name},
				},
				Status: coreV1.PodStatus{ContainerStatuses: []coreV1.ContainerStatus{{State: coreV1.ContainerState{
					Terminated: &coreV1.ContainerStateTerminated{ExitCode: w.exitCode, Message: w.message},
				}}}},
			}))
		},
	}).Build()

	appsWithCRDsFn = func(_ context.Context, crds []string) ([]string, error) {
		assert.Contains(t, crds, "mongodbcommunity.mongodbcommunity.mongodb.com")
		return []string{"mongodb-operator"}, nil
	}
	appResourcesFn = func(_ context.Context, app string) ([]argoCDV1Alpha1.ResourceStatus, error) {
		if app == secretsApp {
			return []argoCDV1Alpha1.ResourceStatus{
				{Kind: "SealedSecret", Namespace: "graylog", Name: "backup"}, {Kind: "SealedSecret", Namespace: "other", Name: "other"},
			}, nil
		}
		return []argoCDV1Alpha1.ResourceStatus{
			{Kind: "MongoDBCommunity", Name: "events"},
			{Kind: "Deployment", Name: "graylog"},
			{Kind: "CronJob", Name: "events-backup"},
			{Kind: "Secret", Name: "hook", Hook: true},
		}, nil
	}
	syncArgoCDAppFn = func(ctx context.Context, app string, resources []*argoCDV1Alpha1.SyncOperationResource) error {
		var names []string
		for _, resource := range resources {
			names = append(names, resource.Name)
			if resource.Kind != mongoDBGVK.Kind {
				continue
			}
			database := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"phase": "Running"}}}
			database.SetGroupVersionKind(mongoDBGVK)
			database.SetNamespace("graylog")
			database.SetName(resource.Name)
			require.NoError(t, client.IgnoreAlreadyExists(w.client.Create(ctx, database)))
		}
		w.events = append(w.events, strings.TrimSpace("sync "+app+" "+strings.Join(names, " ")))
		return nil
	}
	waitForAppHealthyFn = func(context.Context, string) error { return nil }
	return w
}

func dumpScope(dumps ...dumpedDatabase) *recoveryScope {
	scope := newRecoveryScope(nil, nil, clusterFolder{data: foundData{dumps: dumps}})
	return &scope
}

func TestLoadDumpBeforeTheApp(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	w := setUpDumpTest(t)
	scope := dumpScope(testMongoDump(t))
	steps := scope.dumpSteps(w.client)
	require.Len(t, steps, 1)

	require.NoError(t, steps[0].BeforeSync(t.Context()))
	want := []string{"sync mongodb-operator", "sync secrets backup", "sync graylog events", "restore clusteraid-restore-mongodb-events"}
	assert.Equal(t, want, w.events, "only the database is there while its dump is loaded")
	assert.False(t, scope.dumpsLeft())
	assert.Equal(t, scopeRow{"events", "✓ back to its dump of 26 Dec 03:45 UTC"}, scope.dumps[0].reportRow())

	t.Run("a rerun doesn't load it again", func(t *testing.T) {
		require.NoError(t, scope.dumpSteps(w.client)[0].BeforeSync(t.Context()))
		assert.Equal(t, want, w.events)
	})
}

func TestDumpThatFails(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	w := setUpDumpTest(t)
	w.exitCode, w.message = 1, "the dump isn't complete"
	scope := dumpScope(testMongoDump(t))

	err := scope.dumpSteps(w.client)[0].BeforeSync(t.Context())
	require.ErrorIs(t, err, kubernetes.ErrHoldApp, "the app would fill the empty database")
	report := rendered(t, rebuildReport(*scope, &databaseRestores{}, time.Hour, ""))
	for _, want := range []string{
		"not everything is back", "✗ not restored: the dump isn't complete", "job/clusteraid-restore-mongodb-events",
		"kubectl replace --force -f", "graylog isn't started", "The dumps are untouched",
	} {
		assert.Contains(t, report, want)
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(globals.LogFilePath), "*.yaml"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	info, err := os.Stat(files[0])
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	t.Run("a rerun makes the failed job again", func(t *testing.T) {
		w.exitCode = 0
		require.NoError(t, scope.dumpSteps(w.client)[0].BeforeSync(t.Context()))
		assert.False(t, scope.dumpsLeft())
		assert.Len(t, slices.DeleteFunc(slices.Clone(w.events), func(event string) bool {
			return !strings.HasPrefix(event, "restore ")
		}), 2)
	})
}

func TestDatabaseWithDataIsLeftAlone(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	w := setUpDumpTest(t)
	w.exitCode = exitAlreadyHasData
	scope := dumpScope(testMongoDump(t))

	require.NoError(t, scope.dumpSteps(w.client)[0].BeforeSync(t.Context()), "its app has what it needs")
	report := rendered(t, rebuildReport(*scope, &databaseRestores{}, time.Hour, ""))
	assert.Contains(t, report, "not restored: it already had data")
	assert.NotContains(t, report, "kubectl replace")
}

func TestDatabaseThatNeverStarts(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	w := setUpDumpTest(t)
	appResourcesFn = func(context.Context, string) ([]argoCDV1Alpha1.ResourceStatus, error) { return nil, nil }
	scope := dumpScope(testMongoDump(t))

	require.ErrorIs(t, scope.dumpSteps(w.client)[0].BeforeSync(t.Context()), kubernetes.ErrHoldApp)
	assert.ErrorContains(t, scope.dumps[0].left, "the database didn't get ready")
	assert.NotContains(t, w.events, "restore clusteraid-restore-mongodb-events")
}

// Other apps write to OpenSearch, and its keys and repository come with its own app.
func TestOpenSearchIsLoadedFirstAndAfterItsApp(t *testing.T) {
	search := dumpedDatabase{name: "logs", engine: engineOpenSearch, app: "opensearch"}
	steps := dumpScope(testMongoDump(t), search).dumpSteps(nil)
	require.Len(t, steps, 2)
	assert.Equal(t, "opensearch", steps[0].Name)
	assert.Nil(t, steps[0].BeforeSync)
	assert.NotNil(t, steps[0].AfterSync)
	assert.Equal(t, "graylog", steps[1].Name)
}

func TestRestorePodThatDoesntStart(t *testing.T) {
	state := restorePodState([]coreV1.Pod{{Status: coreV1.PodStatus{ContainerStatuses: []coreV1.ContainerStatus{{
		State: coreV1.ContainerState{Waiting: &coreV1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "not found"}},
	}}}}})
	assert.False(t, state.started)
	assert.Equal(t, "ImagePullBackOff: not found", state.waiting)
}

func TestDumpsInThePlan(t *testing.T) {
	useRecoveryConfig(t, "42.1.0")
	search := testMongoDump(t)
	search.name, search.engine = "opensearch", engineOpenSearch
	scope := dumpScope(testMongoDump(t), search)

	overview := strings.Join(scope.overviewLines(68), "\n")
	assertFitsScreen(t, overview)
	assert.Contains(t, overview, "MongoDB: from its newest dump, 26 Dec 03:45 UTC")
	assert.Contains(t, overview, "opensearch   from its newest snapshot, 26 Dec 03:45 UTC")

	plan := strings.Join(scope.planLines(recoveryPlan{}, false, mustUTC(t, "2026-12-26T04:45:00Z"), 64), "\n")
	assert.Contains(t, plan, "changes after")
	assert.Contains(t, plan, "The apps start, and the databases are restored")
	assert.NotContains(t, plan, "recovery settings")
}

// A rerun must know when the recovery began: a later snapshot is the new, empty cluster's own.
func TestDumpsAloneSaveThePlan(t *testing.T) {
	messages, bootstraps, commits := setUpVolumesTest(t)
	savedFolder, savedNewest := readClusterFolderFn, newestDumpFn
	t.Cleanup(func() { readClusterFolderFn, newestDumpFn = savedFolder, savedNewest })
	readClusterFolderFn = func(context.Context) (clusterFolder, error) {
		return clusterFolder{data: foundData{dumps: []dumpedDatabase{{name: "search", engine: engineOpenSearch, app: "search"}}}}, nil
	}
	newestDumpFn = func(context.Context, dumpedDatabase) (string, time.Time, error) { return "daily", time.Now(), nil }

	assert.Empty(t, rebuildWithYes(t, messages))
	require.Len(t, *bootstraps, 1)
	assert.Equal(t, []string{"recovery settings"}, *commits)
	assert.NotNil(t, (*bootstraps)[0].AfterAppsUp, "the plan is removed again")
}
