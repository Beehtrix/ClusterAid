// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/charmbracelet/huh"
	"gopkg.in/yaml.v3"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// The defaults of KubeAid's etcd-backup chart.
const (
	etcdBackupValuesFile       = "values-etcd-backup.yaml"
	defaultEtcdSnapshotsPrefix = "etcd"
	etcdbrctlRepository        = "europe-docker.pkg.dev/gardener-project/releases/gardener/etcdbrctl"
	defaultEtcdbrctlTag        = "v0.45.3"
)

// etcdBackups is where the cluster's etcd snapshots are, and the image that restores them.
type etcdBackups struct {
	Endpoint, Region, Bucket, Prefix string
	Image                            string
}

// folder is where etcdbrctl keeps its snapshots under a prefix.
func (b etcdBackups) folder() string { return path.Join(strings.Trim(b.Prefix, "/"), "v2") + "/" }

// readEtcdBackupsFn reads where the snapshots are from kubeaid-config. Tests replace it.
var readEtcdBackupsFn = func(ctx context.Context) (etcdBackups, error) {
	auth, err := gitAuthMethodFn(ctx)
	if err != nil {
		return etcdBackups{}, fmt.Errorf("setting up git: %w", err)
	}
	_ = git.CloneRepo(ctx, config.ParsedGeneralConfig.Forks.KubeaidConfigFork.URL, auth)
	values, err := os.ReadFile(path.Join(utils.GetClusterDir(), "argocd-apps", etcdBackupValuesFile))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return etcdBackups{}, fmt.Errorf("reading %s: %w", etcdBackupValuesFile, err)
	}
	return parseEtcdBackups(values)
}

// parseEtcdBackups reads the etcd-backup chart's values, with the chart's defaults for what they
// don't set.
func parseEtcdBackups(contents []byte) (etcdBackups, error) {
	var values struct {
		S3 struct {
			Bucket   string `yaml:"bucket"`
			Prefix   string `yaml:"prefix"`
			Endpoint string `yaml:"endpoint"`
		} `yaml:"s3"`
		Image struct {
			Repository string `yaml:"repository"`
			Tag        string `yaml:"tag"`
		} `yaml:"image"`
	}
	if err := yaml.Unmarshal(contents, &values); err != nil {
		return etcdBackups{}, fmt.Errorf("parsing %s: %w", etcdBackupValuesFile, err)
	}
	return etcdBackups{
		Endpoint: values.S3.Endpoint,
		Bucket:   values.S3.Bucket,
		Prefix:   cmp.Or(values.S3.Prefix, defaultEtcdSnapshotsPrefix),
		Image: cmp.Or(values.Image.Repository, etcdbrctlRepository) + ":" +
			cmp.Or(values.Image.Tag, defaultEtcdbrctlTag),
	}, nil
}

// etcdSnapshot is one object etcdbrctl wrote: a full snapshot, or the changes since the one before.
type etcdSnapshot struct {
	key, name   string
	full        bool
	first, last int64 // etcd revisions
	taken       time.Time
}

// etcdbrctl names a snapshot <kind>-<first revision>-<last revision>-<unix time><compression><.final>.
var etcdSnapshotName = regexp.MustCompile(`^(Full|Incr)-(\d+)-(\d+)-(\d+)(\.[A-Za-z]+)*$`)

func parseEtcdSnapshot(key string) (etcdSnapshot, bool) {
	name := path.Base(key)
	parts := etcdSnapshotName.FindStringSubmatch(name)
	if parts == nil {
		return etcdSnapshot{}, false
	}
	var numbers [3]int64
	for i := range numbers {
		number, err := strconv.ParseInt(parts[i+2], 10, 64)
		if err != nil {
			return etcdSnapshot{}, false
		}
		numbers[i] = number
	}
	return etcdSnapshot{
		key: key, name: name, full: parts[1] == "Full",
		first: numbers[0], last: numbers[1], taken: time.Unix(numbers[2], 0).UTC(),
	}, true
}

// etcdRestorePoint is a full snapshot with the deltas that follow it without a hole.
type etcdRestorePoint struct {
	full   etcdSnapshot
	deltas []etcdSnapshot
	// gap is set when there are later deltas, but one before them is missing.
	gap bool
}

func (p etcdRestorePoint) snapshots() []etcdSnapshot {
	return append([]etcdSnapshot{p.full}, p.deltas...)
}

// at is the time the cluster goes back to.
func (p etcdRestorePoint) at() time.Time {
	all := p.snapshots()
	return all[len(all)-1].taken
}

func (p etcdRestorePoint) describe() string {
	text := "full " + p.full.taken.Format("15:04")
	if len(p.deltas) > 0 {
		text += " + " + pluralize(len(p.deltas), "delta")
	}
	if p.gap {
		text += ", then a gap"
	}
	return text
}

// readEtcdRestorePoints lists what etcd can be restored to, newest first.
func readEtcdRestorePoints(ctx context.Context, client awsServices.S3API, backups etcdBackups) ([]etcdRestorePoint, error) {
	var fulls, deltas []etcdSnapshot
	err := listObjects(ctx, client, backups.Bucket, backups.folder(), func(key string, _ time.Time) {
		snapshot, ok := parseEtcdSnapshot(key)
		if !ok {
			return
		}
		if snapshot.full {
			fulls = append(fulls, snapshot)
			return
		}
		deltas = append(deltas, snapshot)
	})
	if err != nil {
		return nil, err
	}

	byTime := func(a, b etcdSnapshot) int {
		return cmp.Or(a.taken.Compare(b.taken), cmp.Compare(a.last, b.last))
	}
	slices.SortFunc(fulls, byTime)
	slices.SortFunc(deltas, byTime)

	var points []etcdRestorePoint
	for i, full := range fulls {
		point := etcdRestorePoint{full: full}
		next := full.last + 1
		for _, delta := range deltas {
			if delta.taken.Before(full.taken) || (i+1 < len(fulls) && !delta.taken.Before(fulls[i+1].taken)) {
				continue
			}
			if delta.first != next {
				point.gap = true
				break
			}
			point.deltas = append(point.deltas, delta)
			next = delta.last + 1
		}
		points = append(points, point)
	}
	slices.Reverse(points)
	return points, nil
}

// openEtcdSnapshot returns a snapshot's content, and the name etcdbrctl reads it under. That name
// says how it's packed, so what OpenBackup unpacked is left out of it.
func openEtcdSnapshot(ctx context.Context, client awsServices.S3API, bucket string, snapshot etcdSnapshot) (string, io.ReadCloser, error) {
	object, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(snapshot.key)})
	if err != nil {
		return "", nil, fmt.Errorf("getting %s: %w", snapshot.key, err)
	}
	name := strings.TrimSuffix(snapshot.name, ".final")
	content, err := objectstore.OpenBackup(name, object.Body)
	if err != nil {
		_ = object.Body.Close()
		return "", nil, fmt.Errorf("opening %s: %w", snapshot.key, err)
	}
	return strings.TrimSuffix(name, constants.GzippedFilenameSuffix), openedObject{content, object.Body}, nil
}

// openedObject closes the download along with what reads it.
type openedObject struct {
	io.ReadCloser
	download io.Closer
}

func (o openedObject) Close() error { return errors.Join(o.ReadCloser.Close(), o.download.Close()) }

// askEtcdBackups asks where the snapshots are and for keys that read them. Tests replace it.
var askEtcdBackups = func(backups *etcdBackups, keys *config.S3Credentials, problem string) error {
	if err := ui.NewForm(huh.NewGroup(etcdBackupsQuestions(backups, keys, problem)...)).Run(); err != nil {
		return err
	}
	for _, value := range []*string{
		&backups.Endpoint, &backups.Region, &backups.Bucket, &backups.Prefix, &keys.AccessKeyID, &keys.SecretAccessKey,
	} {
		*value = strings.TrimSpace(*value)
	}
	failure.AddSecret(keys.AccessKeyID)
	failure.AddSecret(keys.SecretAccessKey)
	return nil
}

func etcdBackupsQuestions(backups *etcdBackups, keys *config.S3Credentials, problem string) []huh.Field {
	required := func(value string) error {
		if strings.TrimSpace(value) == "" {
			return errors.New("this can't be empty")
		}
		return nil
	}
	description := "Read-only keys are enough. They're used in this run only."
	if problem != "" {
		description = problem
	}
	return []huh.Field{
		huh.NewNote().Title("The bucket with the etcd snapshots").Description(description),
		huh.NewInput().Title("Endpoint   (empty for AWS)").Value(&backups.Endpoint),
		huh.NewInput().Title("Region").Placeholder(constants.DefaultS3Region).Value(&backups.Region),
		huh.NewInput().Title("Bucket").Value(&backups.Bucket).Validate(required),
		huh.NewInput().Title("Folder").Value(&backups.Prefix),
		huh.NewInput().Title("Access key ID").Value(&keys.AccessKeyID).Validate(required),
		huh.NewInput().Title("Secret access key").EchoMode(huh.EchoModePassword).
			Value(&keys.SecretAccessKey).Validate(required),
	}
}

// listedRestorePoints is how many rows of the list show at once.
const listedRestorePoints = 10

// askEtcdRestorePoint returns the index of the picked point. Tests replace it.
var askEtcdRestorePoint = func(points []etcdRestorePoint) (int, error) {
	picked := 0
	err := ui.NewForm(huh.NewGroup(etcdRestorePointQuestion(points, time.Now(), &picked))).Run()
	return picked, err
}

func etcdRestorePointQuestion(points []etcdRestorePoint, now time.Time, picked *int) *huh.Select[int] {
	var options []huh.Option[int]
	for i, point := range points {
		options = append(options, huh.NewOption(
			fmt.Sprintf("%-16s %-15s %s", exactTime(point.at()), ago(now.Sub(point.at())), point.describe()), i))
	}
	question := huh.NewSelect[int]().
		Title("Go back to which snapshot?   (times in UTC)").
		Description("What changed in Kubernetes after it is lost. Disks and the\ndatabases on them stay as they are now.").
		Options(options...).
		Value(picked)
	if len(points) > listedRestorePoints {
		question = question.Height(listedRestorePoints + 3)
	}
	return question
}
