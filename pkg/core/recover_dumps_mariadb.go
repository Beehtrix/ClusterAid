// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	batchV1 "k8s.io/api/batch/v1"
	coreV1 "k8s.io/api/core/v1"
	k8sAPIErrors "k8s.io/apimachinery/pkg/api/errors"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	mariaDBGroup     = "k8s.mariadb.com"
	mariaDBDumpImage = "mariadb-logical-backup"

	whyPhysical     = "it has only copies of its disk, no dump"
	whyNoDatabases  = "its dump holds every database, and its app doesn't say which are its own"
	whyDatabaseName = "one of its databases has an unusual name"
)

var (
	mariaDBGVK        = schema.GroupVersionKind{Group: mariaDBGroup, Version: "v1alpha1", Kind: engineMariaDB}
	mariaDBRestoreGVK = schema.GroupVersionKind{Group: mariaDBGroup, Version: "v1alpha1", Kind: "Restore"}

	// mariaDBKinds are what a MariaDB needs before its dump is loaded.
	mariaDBKinds = []string{engineMariaDB, "Database", "User", "Grant"}

	// plainDatabaseName is a name that means the same in SQL and in a shell.
	plainDatabaseName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// mariaDBBackup is the mariadb-operator's own Backup, which its Restore reads.
type mariaDBBackup struct {
	spec map[string]any
	// databases are restored one by one. Without any, the dump holds only the app's databases, and is
	// loaded whole. A dump of every database holds the old root password too.
	databases []string
}

// mariaDBDump is how a MariaDB is backed up. backedUp is false when it isn't.
func mariaDBDump(
	database *unstructured.Unstructured, objects []unstructured.Unstructured,
) (dump dumpedDatabase, why string, backedUp bool) {
	physical := false
	for i := range objects {
		object := &objects[i]
		of, _, _ := unstructured.NestedString(object.Object, "spec", "mariaDbRef", "name")
		if object.GroupVersionKind().Group != mariaDBGroup || of != database.GetName() {
			continue
		}
		switch object.GetKind() {
		case "Backup":
			dump, why = operatorDump(database, object, objects)
			return dump, why, true
		case "PhysicalBackup":
			// A suspended one is a template for new replicas.
			suspended, _, _ := unstructured.NestedBool(object.Object, "spec", "schedule", "suspend")
			physical = physical || !suspended
		}
	}
	for i := range objects {
		if objects[i].GetKind() != kindCronJob {
			continue
		}
		pod := backupPodOf(objects[i:i+1], objects[i].GetName())
		if !runsImage(pod, mariaDBDumpImage) || !isHostOf(literalEnv(pod.Spec.Containers[0].Env)["MARIADB_HOST"], database.GetName()) {
			continue
		}
		dump, why = mariaDBJobDump(database, pod)
		return dump, why, true
	}
	return dumpedDatabase{}, whyPhysical, physical
}

func isHostOf(host, name string) bool {
	service, _, _ := strings.Cut(host, ".")
	return service == name || service == name+"-primary"
}

func mariaDBJobFolder(env map[string]string) string {
	return cmp.Or(env["CLUSTER_NAME_LABEL"], "mariadb-cluster") + "/" + env["LOGICAL_BACKUP_S3_BUCKET_SCOPE_SUFFIX"] + "/logical_backups/"
}

func mariaDBJobDump(database *unstructured.Unstructured, pod *coreV1.PodTemplateSpec) (dump dumpedDatabase, why string) {
	env := literalEnv(pod.Spec.Containers[0].Env)
	dump = dumpedDatabase{
		kind: mariaDBGVK, objectName: database.GetName(),
		bucket: backupsBucket{env["LOGICAL_BACKUP_S3_ENDPOINT"], env["LOGICAL_BACKUP_S3_BUCKET"]},
		region: env["LOGICAL_BACKUP_S3_REGION"], folder: mariaDBJobFolder(env), parseName: epochDumpTime(".sql.gz"),
		backupPod: *pod, command: []string{"bash", "-c", mariaDBRestoreScript},
	}
	switch {
	case env["LOGICAL_BACKUP_PROVIDER"] == "az":
		return dump, whyAzure
	case dump.bucket.name == "":
		return dump, whyNoBucket
	}
	return dump, ""
}

func operatorDump(database, backup *unstructured.Unstructured, objects []unstructured.Unstructured) (dump dumpedDatabase, why string) {
	spec, _, _ := unstructured.NestedMap(backup.Object, "spec")
	bucket, region, folder := mariaDBBucket(backup)
	if bucket.name == "" {
		return dump, whyNoBucket
	}
	whole, _, _ := unstructured.NestedStringSlice(spec, "databases")
	mariaDB := &mariaDBBackup{spec: spec}
	if len(whole) == 0 || slices.Contains(whole, "mysql") {
		mariaDB.databases = appDatabases(database, objects)
		if len(mariaDB.databases) == 0 {
			return dump, whyNoDatabases
		}
	}
	if slices.ContainsFunc(mariaDB.databases, func(name string) bool { return !plainDatabaseName.MatchString(name) }) {
		return dump, whyDatabaseName
	}
	return dumpedDatabase{
		kind: mariaDBGVK, objectName: database.GetName(), bucket: bucket, region: region, folder: folder,
		parseName: mariaDBDumpTime, mariaDB: mariaDB,
	}, ""
}

func mariaDBBucket(backup *unstructured.Unstructured) (bucket backupsBucket, region, folder string) {
	store, _, _ := unstructured.NestedMap(backup.Object, "spec", "storage", "s3")
	bucket.name, _ = store["bucket"].(string)
	region, _ = store["region"].(string)
	folder, _ = store["prefix"].(string)
	if folder = strings.Trim(folder, "/"); folder != "" {
		folder += "/"
	}
	host, _ := store["endpoint"].(string)
	bucket.endpoint = "http://" + host
	if secure, _, _ := unstructured.NestedBool(store, "tls", "enabled"); secure {
		bucket.endpoint = "https://" + host
	}
	return bucket, region, folder
}

// appDatabases are the databases the app asks the operator for.
func appDatabases(database *unstructured.Unstructured, objects []unstructured.Unstructured) []string {
	var names []string
	if name, _, _ := unstructured.NestedString(database.Object, "spec", "database"); name != "" {
		names = append(names, name)
	}
	for i := range objects {
		of, _, _ := unstructured.NestedString(objects[i].Object, "spec", "mariaDbRef", "name")
		if objects[i].GroupVersionKind().Group != mariaDBGroup || objects[i].GetKind() != "Database" || of != database.GetName() {
			continue
		}
		name, _, _ := unstructured.NestedString(objects[i].Object, "spec", "name")
		name = cmp.Or(name, objects[i].GetName())
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

var mariaDBDumpName = regexp.MustCompile(`^backup\.([^.]+)\.(sql|sql\.gz|sql\.bz2|gzip\.sql|bzip2\.sql)$`)

func mariaDBDumpTime(name string) (time.Time, bool) {
	match := mariaDBDumpName.FindStringSubmatch(name)
	if match == nil {
		return time.Time{}, false
	}
	taken, err := time.Parse(time.RFC3339, match[1])
	return taken.UTC(), err == nil
}

// mariaDBRestores are the operator's Restores that load the dump: one, or one per database. The
// operator picks the dump that was taken at the time they name.
func (d dumpedDatabase) mariaDBRestores() []*unstructured.Unstructured {
	databases := d.mariaDB.databases
	if len(databases) == 0 {
		databases = []string{""}
	}
	var restores []*unstructured.Unstructured
	for i, database := range databases {
		storage, _, _ := unstructured.NestedMap(d.mariaDB.spec, "storage", "s3")
		spec := map[string]any{
			"mariaDbRef":         map[string]any{"name": d.objectName},
			"s3":                 storage,
			"targetRecoveryTime": d.taken.Format(time.RFC3339),
			"backoffLimit":       int64(1),
		}
		if database != "" {
			spec["database"] = database
		}
		// What lets the backup's pod run and reach the database and the bucket.
		for _, field := range []string{
			"podMetadata", "imagePullSecrets", "podSecurityContext", "securityContext", "serviceAccountName",
			"affinity", "nodeSelector", "tolerations", "priorityClassName", "stagingStorage", "inheritMetadata",
		} {
			if value, found, _ := unstructured.NestedFieldCopy(d.mariaDB.spec, field); found {
				spec[field] = value
			}
		}
		restore := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
		restore.SetGroupVersionKind(mariaDBRestoreGVK)
		restore.SetNamespace(d.namespace)
		name := d.jobName()
		restore.SetName(fmt.Sprintf("%s-%d", strings.TrimRight(name[:min(len(name), 50)], "-."), i+1))
		restores = append(restores, restore)
	}
	return restores
}

// restoreState reads how a Restore ended. The operator calls a failed one complete too.
func restoreState(restore *unstructured.Unstructured) (done bool, problem error) {
	conditions, _, _ := unstructured.NestedSlice(restore.Object, "status", "conditions")
	for _, item := range conditions {
		condition, _ := item.(map[string]any)
		if condition["type"] != "Complete" || condition["status"] != string(metaV1.ConditionTrue) {
			continue
		}
		if condition["reason"] == "JobComplete" {
			return true, nil
		}
		return true, fmt.Errorf("its restore job %s failed", restore.GetName())
	}
	return false, nil
}

// loadMariaDB checks that the database is empty, then has the operator load the dump. The Restores
// of an earlier run are waited for. Failed ones are made again, if they left nothing behind.
func (d dumpedDatabase) loadMariaDB(ctx context.Context, clusterClient client.Client) error {
	var missing []*unstructured.Unstructured
	var databases []string
	restores := d.mariaDBRestores()
	for i, restore := range restores {
		found := restore.DeepCopy()
		err := clusterClient.Get(ctx, client.ObjectKeyFromObject(restore), found)
		if client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("looking for an earlier restore: %w", err)
		}
		if err == nil {
			_, failed := restoreState(found)
			if failed == nil {
				continue
			}
			if err := deleteAndWait(ctx, clusterClient, found); err != nil {
				return err
			}
		}
		missing = append(missing, restore)
		if len(d.mariaDB.databases) > 0 {
			databases = append(databases, d.mariaDB.databases[i])
		}
	}

	if len(missing) > 0 {
		if err := d.checkMariaDBEmpty(ctx, clusterClient, databases); err != nil {
			return err
		}
	}
	for _, restore := range missing {
		if err := clusterClient.Create(ctx, restore.DeepCopy()); err != nil && !k8sAPIErrors.IsAlreadyExists(err) {
			return fmt.Errorf("starting the restore: %w", err)
		}
	}
	for _, restore := range restores {
		if err := waitForMariaDBRestore(ctx, clusterClient, restore); err != nil {
			return err
		}
	}
	return nil
}

func waitForMariaDBRestore(ctx context.Context, clusterClient client.Client, restore *unstructured.Unstructured) error {
	var result error
	err := waitFor(ctx, dumpLoadTimeout, func(ctx context.Context) (done bool, err error) {
		current := restore.DeepCopy()
		if err := clusterClient.Get(ctx, client.ObjectKeyFromObject(restore), current); err != nil {
			return false, err
		}
		done, result = restoreState(current)
		return done, nil
	})
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("its restore job %s isn't done yet: %w", restore.GetName(), err)
	}
	return cmp.Or(err, result)
}

// checkMariaDBEmpty runs a Job in the database's own image, since the operator would load a dump over
// data that's there.
func (d dumpedDatabase) checkMariaDBEmpty(ctx context.Context, clusterClient client.Client, databases []string) error {
	server := &unstructured.Unstructured{}
	server.SetGroupVersionKind(mariaDBGVK)
	if err := clusterClient.Get(ctx, client.ObjectKey{Namespace: d.namespace, Name: d.objectName}, server); err != nil {
		return fmt.Errorf("reading the MariaDB: %w", err)
	}
	job, err := d.emptyCheckJob(server, databases)
	if err != nil {
		return err
	}
	// An earlier check says nothing about the data there now.
	if err := deleteAndWait(ctx, clusterClient, job.DeepCopy()); err != nil {
		return err
	}
	return runRestoreJob(ctx, clusterClient, job)
}

func (d dumpedDatabase) emptyCheckJob(server *unstructured.Unstructured, databases []string) (*batchV1.Job, error) {
	image, _, _ := unstructured.NestedString(server.Object, "spec", "image")
	secret, _, _ := unstructured.NestedString(server.Object, "spec", "rootPasswordSecretKeyRef", "name")
	key, _, _ := unstructured.NestedString(server.Object, "spec", "rootPasswordSecretKeyRef", "key")
	if image == "" || secret == "" {
		return nil, errors.New("couldn't check that it's empty: the MariaDB names no image or no root password")
	}
	port, found, _ := unstructured.NestedInt64(server.Object, "spec", "port")
	if !found {
		port = 3306
	}
	labels, _, _ := unstructured.NestedStringMap(d.mariaDB.spec, "podMetadata", "labels")

	pod := coreV1.PodTemplateSpec{
		ObjectMeta: metaV1.ObjectMeta{Labels: labels},
		Spec: coreV1.PodSpec{RestartPolicy: coreV1.RestartPolicyNever, Containers: []coreV1.Container{{
			Name: "check", Image: image, Command: []string{"bash", "-c", mariaDBEmptyScript},
			Env: []coreV1.EnvVar{
				{Name: "RESTORE_HOST", Value: d.objectName + "." + d.namespace + ".svc"},
				{Name: "RESTORE_PORT", Value: fmt.Sprint(port)},
				{Name: "RESTORE_DATABASES", Value: strings.Join(databases, ",")},
				{Name: "MYSQL_PWD", ValueFrom: &coreV1.EnvVarSource{SecretKeyRef: &coreV1.SecretKeySelector{
					LocalObjectReference: coreV1.LocalObjectReference{Name: secret}, Key: key,
				}}},
			},
		}}},
	}
	return &batchV1.Job{
		ObjectMeta: metaV1.ObjectMeta{Namespace: d.namespace, Name: d.jobName()},
		Spec:       batchV1.JobSpec{BackoffLimit: ptr.To(int32(0)), Template: pod},
	}, nil
}
