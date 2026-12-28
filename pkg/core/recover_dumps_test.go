// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3Types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

const (
	mongoBackupValues = `global:
  mongodb:
    logicalbackup: {enabled: true, provider: s3, secretName: mongo-backup, awsAccessKeyIdSecretName: mongo-backup,
      s3bucket: acme-dumps, s3backuppath: graylog, s3endpoint: "https://s3.acme.test"}
`
	openSearchBackupValues = `backup: {enable: true, repository: acme-snapshots, retention: 30,
  labels: {app: curator}}
opensearch:
  config:
    opensearch.yml: |
      cluster.name: logs
      s3.client.default.endpoint: s3.acme.test
      s3:
        client:
          default:
            region: eu-1
`
	giteaBackupValues = `global:
  postgresql:
    logicalbackup: {enabled: true, provider: s3, s3bucket: acme-dumps, s3endpoint: "https://s3.acme.test", s3region: eu-1,
      s3bucketscopesuffix: gitea, usePgDump: true}
`
)

// kubeAidDumpRepos has KubeAid's own charts, each with the backup its values turn on.
func kubeAidDumpRepos(t *testing.T, values map[string]string) appRepos {
	t.Helper()
	kubeAidDir := os.Getenv(envKubeAidDir)
	if kubeAidDir == "" {
		t.Skip(envKubeAidDir + " isn't set : run make check-kubeaid-charts")
	}
	files := map[string]string{}
	for app, content := range values {
		files["config/k8s/demo/argocd-apps/templates/"+app+".yaml"] = testApp(app, kubeAidSource(app, "values-"+app+".yaml"))
		files["config/k8s/demo/argocd-apps/values-"+app+".yaml"] = content
	}
	repos := writeRepos(t, files)
	repos.kubeAidDir = kubeAidDir
	return repos
}

// TestKubeAidDumps checks that the backup jobs of KubeAid's own charts are the ones recover knows.
func TestKubeAidDumps(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	repos := kubeAidDumpRepos(t, map[string]string{
		"graylog": mongoBackupValues, "opensearch": openSearchBackupValues, "gitea": giteaBackupValues,
	})

	data, err := findData(context.Background(), repos)
	require.NoError(t, err)
	assert.Empty(t, data.unread)
	require.Len(t, data.dumps, 3, "%+v", data.unrestored)
	slices.SortFunc(data.dumps, func(a, b dumpedDatabase) int { return strings.Compare(a.name, b.name) })
	gitea, mongo, search := data.dumps[0], data.dumps[1], data.dumps[2]

	assert.Equal(t, "cnpg/gitea/logical_backups/", gitea.folder)
	assert.Equal(t, backupsBucket{"https://s3.acme.test", "acme-dumps"}, gitea.bucket)
	assert.Equal(t, "gitea-pgsql", gitea.objectName)
	assert.Equal(t, "graylog/", mongo.folder)
	assert.Equal(t, "mongodb-replica-set", mongo.objectName)
	assert.Equal(t, "graylog-ns", mongo.namespace)
	assert.Equal(t, "opensearch", search.name)
	assert.Equal(t, backupsBucket{"https://s3.acme.test", "acme-snapshots"}, search.bucket)
	assert.Equal(t, "eu-1", search.region)

	t.Run("the job is the backup job with another command", func(t *testing.T) {
		mongo.key, mongo.taken = "graylog/2026-12-05_03-00-00_UTC.gz", mustUTC(t, "2026-12-05T03:00:00Z")
		job := mongo.job()
		pod := job.Spec.Template
		container := pod.Spec.Containers[0]
		assert.Equal(t, "ghcr.io/obmondo/mongodb-backup:v1.3.0", container.Image)
		assert.Equal(t, "mongodb-replica-set-backup", pod.Labels["app"], "the network policies go by it")
		assert.Equal(t, "Never", string(pod.Spec.RestartPolicy))
		assert.Equal(t, int32(0), *job.Spec.BackoffLimit)
		assert.Empty(t, container.Resources.Limits, "the backup's 256 MiB are too few for a restore")
		assert.Contains(t, container.Command[2], "mongorestore")
		assert.Equal(t, mongo.key, literalEnv(container.Env)["RESTORE_KEY"])
		user := container.Env[len(container.Env)-1]
		assert.Equal(t, "RESTORE_URI_1", user.Name)
		assert.Equal(t, "mongodb-replica-set-graylog-graylog-user", user.ValueFrom.SecretKeyRef.Name)
		assert.True(t, *user.ValueFrom.SecretKeyRef.Optional)
	})
}

// An app that only turns its dumps on gets ones of its own database, in a folder of its own.
func TestKubeAidDumpsByDefault(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	values := strings.Replace(giteaBackupValues, ",\n      s3bucketscopesuffix: gitea, usePgDump: true", "", 1)
	require.NotEqual(t, giteaBackupValues, values)

	data, err := findData(context.Background(), kubeAidDumpRepos(t, map[string]string{"gitea": values}))
	require.NoError(t, err)
	require.Len(t, data.dumps, 1, "%+v", data.unrestored)
	assert.Equal(t, "cnpg/gitea/logical_backups/", data.dumps[0].folder)
	_, isPgDump := data.dumps[0].parseName("1796518800.dump.gz")
	assert.True(t, isPgDump)
}

// What recover can't confirm stays planned, with the reason.
func TestKubeAidDumpsThatStayPlanned(t *testing.T) {
	useRecoveryConfig(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	for name, test := range map[string]struct {
		app, values, engine, why string
	}{
		"Azure": {"graylog", strings.Replace(mongoBackupValues, "provider: s3", "provider: az", 1), engineMongoDB, "Azure"},
		"another image": {
			"graylog", strings.Replace(mongoBackupValues, "provider: s3", "provider: s3, image: {repository: acme/dumper}", 1),
			engineMongoDB, "doesn't know its backup job",
		},
		"another server": {
			"gitea", strings.Replace(giteaBackupValues, "usePgDump: true", "host: db.acme.test", 1), enginePostgres, "another server",
		},
		"another curator image": {
			"opensearch", strings.Replace(openSearchBackupValues, "enable: true", "enable: true, image: acme/curator", 1),
			engineOpenSearch, "doesn't know its backup job",
		},
	} {
		t.Run(name, func(t *testing.T) {
			data, err := findData(context.Background(), kubeAidDumpRepos(t, map[string]string{test.app: test.values}))
			require.NoError(t, err)
			assert.Empty(t, data.dumps)
			i := slices.IndexFunc(data.unrestored, func(d unrestoredDatabase) bool { return d.engine == test.engine })
			require.GreaterOrEqual(t, i, 0)
			assert.Contains(t, data.unrestored[i].restoreText(), "planned")
			assert.Contains(t, data.unrestored[i].restoreText(), test.why)
		})
	}
}

// Two backup jobs that write to one folder leave no way to tell whose dump the newest one is.
func TestDumpsInOneFolderStayPlanned(t *testing.T) {
	bucket := backupsBucket{"https://s3.acme.test", "dumps"}
	dump := func(name, folder string) dumpedDatabase {
		return dumpedDatabase{name: name, namespace: name, engine: enginePostgres, bucket: bucket, folder: folder}
	}
	data := foundData{
		dumps:       []dumpedDatabase{dump("chat", "cnpg/logicalbackup/logical_backups/"), dump("crm", "cnpg/crm/"), dump("wiki", "cnpg/wiki/")},
		dumpFolders: map[string]int{"https://s3.acme.test/dumps/cnpg/logicalbackup/logical_backups/": 2, "https://s3.acme.test/dumps/cnpg/crm/": 1},
	}
	data.listShared()
	require.Len(t, data.dumps, 2)
	require.Len(t, data.unrestored, 1)
	assert.Contains(t, data.unrestored[0].restoreText(), "shares its folder")

	data = foundData{dumps: []dumpedDatabase{dump("chat", "cnpg/logicalbackup/logical_backups/")}, unread: []string{"vendor"}}
	data.listShared()
	assert.Empty(t, data.dumps, "the app that couldn't be read may use the chart's default folder too")
}

// dumpBucket is a bucket in memory.
type dumpBucket struct {
	awsServices.S3API
	objects map[string]string
}

func (b dumpBucket) ListObjectsV2(_ context.Context, input *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	output := &s3.ListObjectsV2Output{}
	for key := range b.objects {
		if strings.HasPrefix(key, aws.ToString(input.Prefix)) {
			output.Contents = append(output.Contents, s3Types.Object{Key: aws.String(key)})
		}
	}
	return output, nil
}

func (b dumpBucket) GetObject(_ context.Context, input *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	content, found := b.objects[aws.ToString(input.Key)]
	if !found {
		return nil, &s3Types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(strings.NewReader(content))}, nil
}

func TestNewestDump(t *testing.T) {
	bucket := dumpBucket{objects: map[string]string{
		"graylog/2026-12-04_03-45-00_UTC.gz": "", "graylog/2026-12-05_03-45-01_UTC.gz": "", "graylog/notes.txt": "",
		"graylog/old/2026-12-09_03-45-01_UTC.gz":        "",
		"cnpg/gitea/logical_backups/1796432400.dump.gz": "", "cnpg/gitea/logical_backups/1796518800.dump.gz": "",
		"cnpg/gitea/logical_backups/1796605200.sql.gz": "",
	}}
	mongo := dumpedDatabase{engine: engineMongoDB, folder: "graylog/", parseName: mongoDumpTime}
	key, taken, err := newestDump(context.Background(), bucket, mongo)
	require.NoError(t, err)
	assert.Equal(t, "graylog/2026-12-05_03-45-01_UTC.gz", key)
	assert.Equal(t, mustUTC(t, "2026-12-05T03:45:01Z"), taken)

	gitea := dumpedDatabase{engine: enginePostgres, folder: "cnpg/gitea/logical_backups/", parseName: epochDumpTime(".dump.gz")}
	key, taken, err = newestDump(context.Background(), bucket, gitea)
	require.NoError(t, err)
	assert.Equal(t, "cnpg/gitea/logical_backups/1796518800.dump.gz", key, "the other kind of dump needs other settings")
	assert.Equal(t, int64(1796518800), taken.Unix())
}

func TestNewestSnapshot(t *testing.T) {
	generation := make([]byte, 8)
	binary.BigEndian.PutUint64(generation, 12)
	bucket := dumpBucket{objects: map[string]string{
		"index.latest": string(generation),
		"index-12": `{"snapshots":[{"name":"opensearch-backup-202612050525","uuid":"b","state":1},` +
			`{"name":"opensearch-backup-202612060525","uuid":"c","state":3},{"name":"opensearch-backup-202612040525","uuid":"a","state":1}],"indices":{}}`,
	}}
	search := dumpedDatabase{engine: engineOpenSearch}
	key, taken, err := newestDump(context.Background(), bucket, search)
	require.NoError(t, err)
	assert.Equal(t, "opensearch-backup-202612050525", key, "a snapshot that isn't complete is no backup")
	assert.Equal(t, mustUTC(t, "2026-12-05T05:25:00Z"), taken)

	_, _, err = newestDump(context.Background(), dumpBucket{}, search)
	assert.ErrorIs(t, err, errNoSnapshotRepository)
}

func TestReadDumps(t *testing.T) {
	saved := newestDumpFn
	t.Cleanup(func() { newestDumpFn = saved })
	taken := mustUTC(t, "2026-12-05T03:45:00Z")
	newestDumpFn = func(_ context.Context, dump dumpedDatabase) (string, time.Time, error) {
		switch dump.name {
		case "closed":
			return "", time.Time{}, errors.New("access denied")
		case "never":
			return "", time.Time{}, nil
		case "search":
			return "", time.Time{}, errNoSnapshotRepository
		}
		return dump.folder + "x.gz", taken, nil
	}
	folder := clusterFolder{data: foundData{}}
	for _, name := range []string{"events", "closed", "never", "search"} {
		folder.data.dumps = append(folder.data.dumps, dumpedDatabase{
			name: name, engine: engineMongoDB, bucket: backupsBucket{"", "dumps"}, folder: name + "/",
		})
	}
	folder.data.dumps[3].engine = engineOpenSearch

	require.NoError(t, folder.addDumps(context.Background(), false, time.Time{}))
	require.Len(t, folder.data.dumps, 1)
	assert.Equal(t, "events/x.gz", folder.data.dumps[0].key)
	texts := map[string]string{}
	for _, database := range folder.data.unrestored {
		texts[database.name] = database.restoreText()
	}
	assert.Contains(t, texts["closed"], "can't be read")
	assert.Contains(t, texts["never"], "no dump in s3://dumps/never yet, it starts empty")
	assert.Contains(t, texts["search"], "planned")
	assert.Contains(t, texts["search"], "doesn't say which bucket")
}
