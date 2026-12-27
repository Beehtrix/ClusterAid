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

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/getter"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// readDrillBackups reads the backups of every Postgres a rebuild can restore, and shows what they
// hold. data has what a drill can't test.
func readDrillBackups(ctx context.Context) (inventories []databaseInventory, data foundData, err error) {
	if len(backedUpDatabases()) > 0 {
		progress.While(os.Stderr, readingDatabaseBackups, func() { inventories, err = takeDatabaseInventoryFn(ctx) })
		if err != nil {
			return nil, foundData{}, err
		}
	}

	folder, folderErr := readFolderForDrill(ctx)
	if folderErr != nil && len(inventories) == 0 {
		return nil, foundData{}, fmt.Errorf("looking for the apps' databases: %w", folderErr)
	}
	if folderErr != nil {
		// ClusterAid's own databases don't need the apps' charts.
		fmt.Println(ui.Hang("  ", ui.Warning("Couldn't look for the apps' databases: "+folderErr.Error()), ui.BoxContentWidth()) + "\n")
	}
	if inventories, err = folder.addAppInventories(ctx, inventories, true); err != nil {
		return nil, foundData{}, err
	}
	for _, dump := range folder.data.dumps {
		folder.data.unrestored = append(folder.data.unrestored, dump.planned(""))
	}
	checkBackupsForDrill(ctx, folder, folderErr, inventories)
	return inventories, folder.data, nil
}

func readFolderForDrill(ctx context.Context) (folder clusterFolder, err error) {
	leaveScratch, err := useScratchWorkspace()
	if err != nil {
		return clusterFolder{}, fmt.Errorf("making a temporary folder: %w", err)
	}
	defer leaveScratch()
	progress.While(os.Stderr, readingClusterFolder, func() { folder, err = readClusterFolderFn(ctx) })
	return folder, err
}

func nothingToTest(notTested []unrestoredDatabase) string {
	text := "No Postgres that a drill can restore has a finished backup, so there's nothing to test."
	if names := notListedNames(notTested); names != "" {
		text += " It found " + names + "."
	}
	return text
}

// drillBucket is the bucket with a live database's backups.
func drillBucket(database backedUpDatabase) backupsBucket {
	return drillBucketIn(config.ParsedGeneralConfig, database)
}

func drillBucketIn(live *config.GeneralConfig, database backedUpDatabase) backupsBucket {
	if database.App != "" {
		return database.bucket()
	}
	backups := live.Cloud.DisasterRecovery.DatabaseBackups
	return backupsBucket{backups.Endpoint, backups.BucketName}
}

// drillDestination is the folder that holds the database's revision-N folders.
func drillDestination(live *config.GeneralConfig, database backedUpDatabase) string {
	folder := "cnpg/" + database.instance
	if database.App != "" {
		folder = database.Folder
	}
	destination := "s3://" + drillBucketIn(live, database).name
	if folder != "" {
		destination += "/" + folder
	}
	return destination
}

// buckets are the ones the picked databases restore from.
func (p drillPlan) buckets() []backupsBucket {
	var buckets []backupsBucket
	for _, restore := range p.restores() {
		if bucket := drillBucket(restore.database); !slices.Contains(buckets, bucket) {
			buckets = append(buckets, bucket)
		}
	}
	return buckets
}

// pickKeys asks for keys that can only read, bucket by bucket. The keys the operator typed to read a
// bucket go into the copy too, and the plan says so.
func (p *drillPlan) pickKeys() error {
	p.keys = map[backupsBucket]config.S3Credentials{}
	var withLiveKeys []backupsBucket
	for _, bucket := range p.buckets() {
		if typed, ok := typedBucketKeys[bucket]; ok {
			p.keys[bucket], p.typedKeys = typed, append(p.typedKeys, bucket.name)
			continue
		}
		keys, err := askDrillBucketKeys(bucket.name)
		if err != nil {
			return err
		}
		if keys == nil {
			withLiveKeys = append(withLiveKeys, bucket)
			continue
		}
		p.keys[bucket] = *keys
	}
	if len(withLiveKeys) == 0 {
		return nil
	}

	live := config.ParsedSecretsConfig.DisasterRecovery
	if live == nil || live.DatabaseBackups == nil {
		return errors.New("secrets.yaml has no disasterRecovery.databaseBackups keys to use instead")
	}
	if err := askToUseLiveKeys(p.Live); err != nil {
		return err
	}
	for _, bucket := range withLiveKeys {
		p.keys[bucket] = *live.DatabaseBackups
	}
	p.liveKeys = true
	return nil
}

func drillBucketClient(bucket backupsBucket, keys config.S3Credentials) awsServices.S3API {
	location := awsServices.S3Location{
		Endpoint: bucket.endpoint, Region: constants.DefaultS3Region,
		AccessKeyID: keys.AccessKeyID, SecretAccessKey: keys.SecretAccessKey,
	}
	if databaseBackupsEnabled() {
		backups := config.ParsedGeneralConfig.Cloud.DisasterRecovery.DatabaseBackups
		if bucket.endpoint == backups.Endpoint && backups.Region != "" {
			location.Region = backups.Region
		}
	}
	return awsServices.NewS3Client(location)
}

// appPostgresValues are an app's Postgres settings as Argo CD installs them: its chart's defaults,
// and every value the app sets over them.
func appPostgresValues(ctx context.Context, name string, repos appRepos) (map[string]any, error) {
	apps, err := clusterApps(ctx, repos)
	if err != nil {
		return nil, err
	}
	index := slices.IndexFunc(apps, func(app argoCDV1Alpha1.Application) bool { return app.Name == name })
	if index < 0 {
		return nil, fmt.Errorf("kubeaid-config has no Argo CD app %s", name)
	}

	app := &apps[index]
	refs := map[string]string{}
	for _, source := range app.Spec.GetSources() {
		if dir, known := repos.dirOf(source.RepoURL); known && source.Ref != "" {
			refs["$"+source.Ref] = dir
		}
	}
	for _, source := range app.Spec.GetSources() {
		dir, known := repos.dirOf(source.RepoURL)
		sourceDir := filepath.Join(dir, source.Path)
		if _, err := os.Stat(filepath.Join(sourceDir, "Chart.yaml")); !known || source.Path == "" || err != nil {
			continue
		}
		values, err := chartValues(app, source, sourceDir, dir, refs)
		if err != nil {
			return nil, fmt.Errorf("reading %s's database settings: %w", name, err)
		}
		if postgres, err := values.Table("global.postgresql"); err == nil {
			return postgres, nil
		}
	}
	return nil, fmt.Errorf("%s has no global.postgresql settings", name)
}

// chartValues are all the values Argo CD installs the chart with, its defaults included.
func chartValues(
	app *argoCDV1Alpha1.Application, source argoCDV1Alpha1.ApplicationSource, sourceDir, repoDir string, refs map[string]string,
) (chartutil.Values, error) {
	_, options, removeFiles, err := chartOptions(app, source, sourceDir, repoDir, refs, "")
	defer removeFiles()
	if err != nil {
		return nil, err
	}
	set, err := options.MergeValues(getter.Providers{})
	if err != nil {
		return nil, err
	}
	chart, err := loader.Load(sourceDir)
	if err != nil {
		return nil, err
	}
	return chartutil.CoalesceValues(chart, set)
}
