// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	batchV1 "k8s.io/api/batch/v1"
	coreV1 "k8s.io/api/core/v1"
	k8sAPIErrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// secretsApp is the ArgoCD App with the cluster's SealedSecrets.
const secretsApp = "secrets"

// exitAlreadyHasData is how a restore script ends when it left a database with data alone.
const exitAlreadyHasData = 3

// Tests replace these.
var (
	appResourcesFn = kubernetes.GetArgoCDAppResources
	appsWithCRDsFn = kubernetes.AppsWithCRDs

	dumpDatabaseTimeout = 20 * time.Minute
	dumpPodStartTimeout = 10 * time.Minute
	dumpLoadTimeout     = 2 * time.Hour
)

// errAlreadyHasData is a database that was left as it is.
var errAlreadyHasData = errors.New("it already had data")

// dumpRestore is how loading a database's dump went.
type dumpRestore struct {
	dumpedDatabase

	// left is why the database isn't restored. held is set when its app wasn't started either.
	left error
	held bool
}

// databaseKinds are what an app's databases need, without the app itself or anything that backs
// them up again.
var databaseKinds = []string{
	"MongoDBCommunity", "Cluster", kindObjectStore, "Secret", kindSealedSecret, "ConfigMap", "ServiceAccount",
	"Role", "RoleBinding", "Service", "PersistentVolumeClaim", "NetworkPolicy", "Certificate", "Issuer",
}

// databaseCRDs are the kinds an operator must have set up before a database can be made.
var databaseCRDs = map[string]string{
	engineMongoDB:  "mongodbcommunity.mongodbcommunity.mongodb.com",
	enginePostgres: "clusters.postgresql.cnpg.io",
	engineMariaDB:  "mariadbs.k8s.mariadb.com",
}

// dumpSteps are the apps whose databases are loaded from a dump. Each database is made and loaded
// before its app starts. OpenSearch comes first, since other apps write to it, and is loaded once
// its own app has synced.
func (s *recoveryScope) dumpSteps(clusterClient client.Client) []kubernetes.AppSyncStep {
	var search, others []kubernetes.AppSyncStep
	for _, app := range s.dumpApps() {
		step := kubernetes.AppSyncStep{Name: app}
		before, after := s.dumpsOf(app)
		if len(before) > 0 {
			step.BeforeSync = func(ctx context.Context) error { return loadBeforeApp(ctx, clusterClient, app, before) }
		}
		if len(after) == 0 {
			others = append(others, step)
			continue
		}
		step.AfterSync = func(ctx context.Context) error {
			for _, dump := range after {
				dump.left = loadDump(ctx, clusterClient, dump.dumpedDatabase)
			}
			return ctx.Err()
		}
		search = append(search, step)
	}
	return append(search, others...)
}

func (s *recoveryScope) dumpApps() []string {
	var apps []string
	for _, dump := range s.dumps {
		if !slices.Contains(apps, dump.app) {
			apps = append(apps, dump.app)
		}
	}
	return apps
}

func (s *recoveryScope) dumpsOf(app string) (before, after []*dumpRestore) {
	for i := range s.dumps {
		switch {
		case s.dumps[i].app != app:
		case s.dumps[i].engine == engineOpenSearch:
			after = append(after, &s.dumps[i])
		default:
			before = append(before, &s.dumps[i])
		}
	}
	return before, after
}

// loadBeforeApp makes an app's databases without the app, and loads their dumps. When one isn't
// loaded, the app is held back: started on an empty database, it would fill it with new data.
func loadBeforeApp(ctx context.Context, clusterClient client.Client, app string, dumps []*dumpRestore) error {
	loaded, err := allLoaded(ctx, clusterClient, dumps)
	if err == nil && loaded {
		return nil
	}
	if err == nil {
		err = startDatabases(ctx, clusterClient, app, dumps)
	}

	hold := false
	for _, dump := range dumps {
		dump.left = err
		if err == nil {
			dump.left = loadDump(ctx, clusterClient, dump.dumpedDatabase)
		}
		hold = hold || (dump.left != nil && !errors.Is(dump.left, errAlreadyHasData))
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !hold {
		return nil
	}
	for _, dump := range dumps {
		dump.held = true
	}
	progress.FromCtx(ctx).Substep("Held back " + app + ": its database isn't restored")
	return kubernetes.ErrHoldApp
}

func allLoaded(ctx context.Context, clusterClient client.Client, dumps []*dumpRestore) (bool, error) {
	for _, dump := range dumps {
		loaded, err := dump.loaded(ctx, clusterClient)
		if err != nil {
			return false, fmt.Errorf("looking for an earlier restore: %w", err)
		}
		if !loaded {
			return false, nil
		}
	}
	return true, nil
}

func (d dumpedDatabase) loaded(ctx context.Context, clusterClient client.Client) (bool, error) {
	if d.mariaDB == nil {
		job := &batchV1.Job{}
		err := clusterClient.Get(ctx, client.ObjectKey{Namespace: d.namespace, Name: d.jobName()}, job)
		return err == nil && jobHas(job, batchV1.JobComplete), client.IgnoreNotFound(err)
	}
	for _, restore := range d.mariaDBRestores() {
		err := clusterClient.Get(ctx, client.ObjectKeyFromObject(restore), restore)
		if err != nil {
			return false, ignoreNoSuchKind(err)
		}
		if done, failed := restoreState(restore); !done || failed != nil {
			return false, nil
		}
	}
	return true, nil
}

// ignoreNoSuchKind also ignores a kind whose operator isn't there yet.
func ignoreNoSuchKind(err error) error {
	if meta.IsNoMatchError(err) {
		return nil
	}
	return client.IgnoreNotFound(err)
}

// startDatabases starts the databases' operators, then has ArgoCD make the app's databases only.
func startDatabases(ctx context.Context, clusterClient client.Client, app string, dumps []*dumpRestore) error {
	// Databases can ask cert-manager for their certificates.
	crds := []string{"certificates.cert-manager.io"}
	for _, dump := range dumps {
		if crd := databaseCRDs[dump.engine]; !slices.Contains(crds, crd) {
			crds = append(crds, crd)
		}
	}
	operators, err := appsWithCRDsFn(ctx, crds)
	if err != nil {
		return err
	}
	for _, operator := range operators {
		if operator == app {
			continue
		}
		if err := startApp(ctx, operator, func(ctx context.Context) error { return waitForAppHealthyFn(ctx, operator) }); err != nil {
			return err
		}
	}

	var namespaces []string
	for _, dump := range dumps {
		if slices.Contains(namespaces, dump.namespace) {
			continue
		}
		namespaces = append(namespaces, dump.namespace)
		if err := kubernetes.CreateNamespace(ctx, dump.namespace, clusterClient); err != nil {
			return err
		}
		// Its first sync may have come before the namespace.
		err := syncResourcesOf(ctx, secretsApp, func(resource argoCDV1Alpha1.ResourceStatus) bool {
			return resource.Kind == kindSealedSecret && resource.Namespace == dump.namespace
		})
		if err != nil {
			slog.WarnContext(ctx, "Couldn't sync a namespace's SealedSecrets",
				slog.String("namespace", dump.namespace), logger.Error(err))
		}
	}

	err = syncResourcesOf(ctx, app, func(resource argoCDV1Alpha1.ResourceStatus) bool {
		kinds := databaseKinds
		if resource.Group == mariaDBGroup {
			kinds = mariaDBKinds
		}
		return !resource.Hook && slices.Contains(kinds, resource.Kind)
	})
	if err != nil {
		return fmt.Errorf("making the database: %w", err)
	}
	return nil
}

func syncResourcesOf(ctx context.Context, app string, wanted func(argoCDV1Alpha1.ResourceStatus) bool) error {
	resources, err := appResourcesFn(ctx, app)
	if err != nil {
		return err
	}
	var picked []*argoCDV1Alpha1.SyncOperationResource
	for _, resource := range resources {
		if wanted(resource) {
			picked = append(picked, &argoCDV1Alpha1.SyncOperationResource{
				Group: resource.Group, Kind: resource.Kind, Name: resource.Name, Namespace: resource.Namespace,
			})
		}
	}
	if len(picked) == 0 {
		return nil
	}
	return syncArgoCDAppFn(ctx, app, picked)
}

// loadDump waits for the database, then loads its dump with a Job.
func loadDump(ctx context.Context, clusterClient client.Client, dump dumpedDatabase) error {
	bar := progress.FromCtx(ctx)
	release := bar.InProgress("Waiting for the " + dump.engine + " " + dump.name)
	err := waitForDumpDatabase(ctx, clusterClient, dump)
	release()
	if err != nil {
		return err
	}

	release = bar.InProgress("Loading " + dump.name + " from its newest " + dump.backup())
	if dump.mariaDB != nil {
		err = dump.loadMariaDB(ctx, clusterClient)
	} else {
		err = runRestoreJob(ctx, clusterClient, dump.job())
	}
	release()
	if err != nil {
		slog.WarnContext(ctx, "Couldn't restore a database", slog.String("database", dump.name), logger.Error(err))
		return err
	}
	bar.Substep("Loaded " + dump.name + " from its newest " + dump.backup())
	return nil
}

func waitForDumpDatabase(ctx context.Context, clusterClient client.Client, dump dumpedDatabase) error {
	state := "it isn't there yet"
	err := waitFor(ctx, dumpDatabaseTimeout, func(ctx context.Context) (bool, error) {
		object := &unstructured.Unstructured{}
		object.SetGroupVersionKind(dump.kind)
		if err := clusterClient.Get(ctx, client.ObjectKey{Namespace: dump.namespace, Name: dump.objectName}, object); err != nil {
			return false, err
		}
		var ready bool
		ready, state = dumpDatabaseReady(object)
		return ready, nil
	})
	if err != nil {
		return fmt.Errorf("the database didn't get ready (%s): %w", cmp.Or(state, "no status yet"), err)
	}
	return nil
}

func dumpDatabaseReady(object *unstructured.Unstructured) (ready bool, state string) {
	switch object.GetKind() {
	case cnpgClusterGVK.Kind:
		return databaseReady(object)
	case statefulSetGVK.Kind:
		wanted, found, _ := unstructured.NestedInt64(object.Object, "spec", "replicas")
		if !found {
			wanted = 1
		}
		running, _, _ := unstructured.NestedInt64(object.Object, "status", "readyReplicas")
		return running > 0 && running >= wanted, fmt.Sprintf("%d of %d pods are ready", running, wanted)
	case mariaDBGVK.Kind:
		return readyCondition(object)
	}
	phase, _, _ := unstructured.NestedString(object.Object, "status", "phase")
	return phase == "Running", phase
}

func readyCondition(object *unstructured.Unstructured) (ready bool, state string) {
	conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")
	for _, item := range conditions {
		if condition, _ := item.(map[string]any); condition["type"] == string(coreV1.PodReady) {
			state, _ = condition["message"].(string)
			return condition["status"] == string(metaV1.ConditionTrue), state
		}
	}
	return false, ""
}

func (d dumpedDatabase) jobName() string {
	name := "clusteraid-restore-" + strings.ToLower(d.engine) + "-" + d.objectName
	return strings.TrimRight(name[:min(len(name), 63)], "-.")
}

// job is the backup job's pod with another command, so it has the bucket's settings and keys and
// gets through the same network policies.
func (d dumpedDatabase) job() *batchV1.Job {
	pod := *d.backupPod.DeepCopy()
	pod.Name, pod.Namespace = "", ""
	pod.Spec.RestartPolicy = coreV1.RestartPolicyNever
	pod.Spec.ActiveDeadlineSeconds = nil

	container := &pod.Spec.Containers[0]
	container.Command, container.Args = slices.Clone(d.command), nil
	// A restore needs more memory than the backup.
	container.Resources.Limits = nil
	container.TerminationMessagePath = coreV1.TerminationMessagePathDefault
	container.LivenessProbe, container.ReadinessProbe, container.StartupProbe = nil, nil, nil
	container.Env = append(container.Env, coreV1.EnvVar{Name: "RESTORE_KEY", Value: d.key})
	container.Env = append(container.Env, d.env...)

	return &batchV1.Job{
		TypeMeta: metaV1.TypeMeta{APIVersion: batchV1.SchemeGroupVersion.String(), Kind: "Job"},
		ObjectMeta: metaV1.ObjectMeta{
			Namespace: d.namespace, Name: d.jobName(),
			Annotations: map[string]string{"clusteraid.io/restores": d.key},
		},
		Spec: batchV1.JobSpec{BackoffLimit: ptr.To(int32(0)), Template: pod},
	}
}

func jobHas(job *batchV1.Job, condition batchV1.JobConditionType) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(has batchV1.JobCondition) bool {
		return has.Type == condition && has.Status == coreV1.ConditionTrue
	})
}

// runRestoreJob runs the Job until it ends. One that's done isn't run again, one that's still
// running is waited for, and a failed one is made again.
func runRestoreJob(ctx context.Context, clusterClient client.Client, job *batchV1.Job) error {
	found := &batchV1.Job{}
	err := clusterClient.Get(ctx, client.ObjectKeyFromObject(job), found)
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("looking for an earlier restore: %w", err)
	}
	if err == nil && jobHas(found, batchV1.JobComplete) {
		return nil
	}
	if err == nil && jobHas(found, batchV1.JobFailed) {
		if err := deleteAndWait(ctx, clusterClient, found); err != nil {
			return err
		}
	}
	if err := clusterClient.Create(ctx, job.DeepCopy()); err != nil && !k8sAPIErrors.IsAlreadyExists(err) {
		return fmt.Errorf("starting the restore: %w", err)
	}
	return waitForRestoreJob(ctx, clusterClient, job)
}

func deleteAndWait(ctx context.Context, clusterClient client.Client, object client.Object) error {
	err := clusterClient.Delete(ctx, object, client.PropagationPolicy(metaV1.DeletePropagationForeground))
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting the earlier restore job: %w", err)
	}
	err = waitFor(ctx, databaseDeleteTimeout, func(ctx context.Context) (bool, error) {
		err := clusterClient.Get(ctx, client.ObjectKeyFromObject(object), object)
		return k8sAPIErrors.IsNotFound(err), client.IgnoreNotFound(err)
	})
	if err != nil {
		return fmt.Errorf("deleting the earlier restore job: %w", err)
	}
	return nil
}

func waitForRestoreJob(ctx context.Context, clusterClient client.Client, job *batchV1.Job) error {
	started := time.Now()
	var result error
	err := waitFor(ctx, dumpLoadTimeout, func(ctx context.Context) (bool, error) {
		current := &batchV1.Job{}
		if err := clusterClient.Get(ctx, client.ObjectKeyFromObject(job), current); err != nil {
			return false, err
		}
		if jobHas(current, batchV1.JobComplete) {
			return true, nil
		}

		pods := &coreV1.PodList{}
		err := clusterClient.List(ctx, pods, client.InNamespace(job.Namespace), client.MatchingLabels{batchV1.JobNameLabel: job.Name})
		if err != nil {
			return false, err
		}
		state := restorePodState(pods.Items)
		if jobHas(current, batchV1.JobFailed) {
			result = cmp.Or(state.failed, errors.New("its restore job failed"))
			return true, nil
		}
		if !state.started && time.Since(started) > dumpPodStartTimeout {
			result = errors.New("its restore job doesn't start: " + cmp.Or(state.waiting, "no pod runs yet"))
			return true, nil
		}
		return false, nil
	})
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("its restore job isn't done yet: %w", err)
	}
	return cmp.Or(err, result)
}

// podState is how far a restore Job's pod is.
type podState struct {
	started bool
	waiting string
	failed  error
}

func restorePodState(pods []coreV1.Pod) podState {
	var state podState
	for _, pod := range pods {
		for _, condition := range pod.Status.Conditions {
			if condition.Type == coreV1.PodScheduled && condition.Status == coreV1.ConditionFalse {
				state.waiting = condition.Message
			}
		}
		for _, container := range pod.Status.ContainerStatuses {
			switch {
			case container.State.Running != nil:
				state.started = true
			case container.State.Waiting != nil:
				state.waiting = strings.TrimSuffix(container.State.Waiting.Reason+": "+container.State.Waiting.Message, ": ")
			case container.State.Terminated != nil:
				state.started = true
				state.failed = scriptProblem(container.State.Terminated)
			}
		}
	}
	return state
}

func scriptProblem(ended *coreV1.ContainerStateTerminated) error {
	switch {
	case ended.ExitCode == 0:
		return nil
	case ended.ExitCode == exitAlreadyHasData:
		return errAlreadyHasData
	case strings.TrimSpace(ended.Message) != "":
		return errors.New(strings.TrimSpace(ended.Message))
	}
	return fmt.Errorf("its restore job ended with %s (%d)", cmp.Or(ended.Reason, "an error"), ended.ExitCode)
}

// reportRow says whether the database is back.
func (d *dumpRestore) reportRow() scopeRow {
	if d.left != nil {
		return scopeRow{d.name, ui.Warning("✗ not restored: " + d.left.Error())}
	}
	return scopeRow{d.name, "✓ back to its " + d.backup() + " of " + shortTime(d.taken) + " UTC"}
}

func (s recoveryScope) dumpsLeft() bool {
	return slices.ContainsFunc(s.dumps, func(dump dumpRestore) bool { return dump.left != nil && !s.cameWithDisk(&dump) })
}

// cameWithDisk reports whether the database has data because Velero restored its disk.
func (s recoveryScope) cameWithDisk(dump *dumpRestore) bool {
	return dump.engine == engineMariaDB && s.volumes && !s.disks.Taken.IsZero() && errors.Is(dump.left, errAlreadyHasData)
}

func (s recoveryScope) dumpRow(dump *dumpRestore) scopeRow {
	if s.cameWithDisk(dump) {
		return scopeRow{dump.name, "✓ back with its disk, from the Velero backup of " + shortTime(s.disks.Taken) + " UTC"}
	}
	return dump.reportRow()
}

// leftDumpSteps is how to bring back the databases whose dumps weren't loaded.
func (s recoveryScope) leftDumpSteps() []ui.Step {
	var steps []ui.Step
	for _, dump := range s.dumps {
		if dump.left == nil || s.cameWithDisk(&dump) {
			continue
		}
		if errors.Is(dump.left, errAlreadyHasData) {
			steps = append(steps, ui.Step{
				Text:  "Check the data of " + dump.name + ". Recover doesn't load a " + dump.backup() + " over data that's there.",
				Notes: []string{"Its " + dump.backup() + " is " + dump.key + " in " + dump.location() + "."},
			})
			continue
		}
		steps = append(steps, dump.loadAgainStep())
	}
	return steps
}

func (d *dumpRestore) loadAgainStep() ui.Step {
	step := ui.Step{
		Text:     "Find out what stopped " + d.name + ":",
		Commands: d.logCommands(),
		Notes:    []string{"The " + d.backup() + "s are untouched."},
	}
	if file := d.saveJob(); file != "" {
		step.Text = "Find out what stopped " + d.name + ", fix it, then load its " + d.backup() + " again:"
		step.Commands = append(step.Commands, "kubectl replace --force -f "+file)
	}
	if d.held {
		step.Notes = append(step.Notes, d.app+" isn't started, so that it doesn't fill the empty database. "+
			"Sync it in ArgoCD once the database is back.")
	}
	return step
}

func (d *dumpRestore) logCommands() []string {
	logs := "kubectl logs --all-containers -n " + d.namespace + " job/"
	commands := []string{logs + d.jobName()}
	if d.mariaDB != nil {
		for _, restore := range d.mariaDBRestores() {
			commands = append(commands, logs+restore.GetName())
		}
	}
	return commands
}

// saveJob writes the restore Job next to the run's log, for the operator to run again. The backup
// job's settings can hold keys, so only this user can read it.
func (d *dumpRestore) saveJob() string {
	if globals.LogFilePath == "" {
		return ""
	}
	var content []byte
	for _, object := range d.restoreObjects() {
		document, err := yaml.Marshal(object)
		if err != nil {
			return ""
		}
		content = append(append(content, "---\n"...), document...)
	}
	file := strings.TrimSuffix(globals.LogFilePath, ".log") + "-" + d.namespace + "-" + d.jobName() + ".yaml"
	if err := os.WriteFile(file, content, 0o600); err != nil {
		slog.Warn("Couldn't save a restore job", logger.Error(err))
		return ""
	}
	return absolutePath(file)
}

func (d *dumpRestore) restoreObjects() []any {
	if d.mariaDB == nil {
		return []any{d.job()}
	}
	var objects []any
	for _, restore := range d.mariaDBRestores() {
		objects = append(objects, restore.Object)
	}
	return objects
}
