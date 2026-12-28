// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

const readingVeleroBackups = "Reading the Velero backups"

// veleroValuesFile is Velero's values file in the cluster's folder.
const veleroValuesFile = "argocd-apps/values-velero.yaml"

// volumeRestore is where a rebuild's disks come from.
type volumeRestore struct {
	// Backup is the Velero backup's name, or empty when the disks start empty.
	Backup string     `yaml:"backup"`
	Taken  *time.Time `yaml:"taken,omitempty"`
	// Namespaces are the ones with a disk in the backup.
	Namespaces []string `yaml:"namespaces,omitempty"`
	// FileCopies are the disks Velero copied file by file, as namespace/name.
	FileCopies []string `yaml:"fileCopies,omitempty"`
}

// veleroSettings is how the rebuilt cluster's Velero is set up in kubeaid-config.
type veleroSettings struct {
	// bucket and prefix are empty when its values file doesn't set them.
	bucket, prefix string
	// readOnly is set when Velero may not change the bucket, so it deletes no expired backup either.
	readOnly bool
	// nodeAgent is set when Velero's node agent runs, which copies disks back file by file.
	nodeAgent bool
}

func readVeleroSettings(clusterDir string) (veleroSettings, error) {
	contents, err := os.ReadFile(path.Join(clusterDir, veleroValuesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return veleroSettings{}, nil
	}
	if err != nil {
		return veleroSettings{}, fmt.Errorf("reading %s: %w", veleroValuesFile, err)
	}
	var values struct {
		Velero struct {
			DeployNodeAgent bool `yaml:"deployNodeAgent"`
			Configuration   struct {
				BackupStorageLocation []struct {
					Bucket     string `yaml:"bucket"`
					Prefix     string `yaml:"prefix"`
					AccessMode string `yaml:"accessMode"`
				} `yaml:"backupStorageLocation"`
			} `yaml:"configuration"`
		} `yaml:"velero"`
	}
	if err := yaml.Unmarshal(contents, &values); err != nil {
		return veleroSettings{}, fmt.Errorf("parsing %s: %w", veleroValuesFile, err)
	}

	settings := veleroSettings{nodeAgent: values.Velero.DeployNodeAgent}
	if locations := values.Velero.Configuration.BackupStorageLocation; len(locations) > 0 {
		settings.bucket, settings.prefix = locations[0].Bucket, locations[0].Prefix
		settings.readOnly = locations[0].AccessMode == "ReadOnly"
	}
	return settings, nil
}

// expiryMargin is how long a backup must still last: a rebuild waits for people too.
const expiryMargin = 24 * time.Hour

// lastingBackups leaves out the backups the new cluster's Velero may delete before they're restored,
// and counts them.
func lastingBackups(backups []kubernetes.VeleroBackup, now time.Time) (lasting []kubernetes.VeleroBackup, expiring int) {
	for _, backup := range backups {
		if !backup.Expires.IsZero() && backup.Expires.Before(now.Add(expiryMargin)) {
			expiring++
			continue
		}
		lasting = append(lasting, backup)
	}
	return lasting, expiring
}

// readVolumeBackups reads which Velero backups the disks can come from, and returns a refusal when
// the run must stop.
func (s *recoveryScope) readVolumeBackups(ctx context.Context) (refusal string) {
	if !s.volumes {
		return ""
	}
	var backups []kubernetes.VeleroBackup
	var err error
	progress.While(os.Stderr, readingVeleroBackups, func() { backups, err = readVeleroBackupsFn(ctx, s.velero) })
	if err != nil {
		return "Couldn't read the Velero backups: " + err.Error() + ". Nothing was changed."
	}

	s.backups = backups
	if !s.velero.readOnly {
		s.backups, s.expiring = lastingBackups(backups, time.Now())
	}
	if len(s.backups) == 0 && s.expiring > 0 {
		return "Every finished Velero backup expires within a day, or has already. The new cluster's Velero would delete " +
			"them, maybe before they're restored. Nothing was changed.\n  In kubeaid-config, set accessMode: ReadOnly on " +
			"velero.configuration.backupStorageLocation in " + clusterFolderFile(veleroValuesFile) + ", then run recover again."
	}
	s.volumes = len(s.backups) > 0
	return ""
}

func clusterFolderFile(file string) string {
	return path.Join("k8s", config.ParsedGeneralConfig.Forks.KubeaidConfigFork.Directory, file)
}

// newVolumeRestore asks which Velero backup the disks come from, or with yes, takes the first. It's
// nil when there is none.
func newVolumeRestore(ctx context.Context, scope *recoveryScope, yes bool) (*volumeRestore, error) {
	if len(scope.backups) == 0 {
		return nil, nil
	}
	picked := 0
	if !yes {
		var err error
		if picked, err = askVolumes(scope.backups, scope.expiring); err != nil {
			return nil, err
		}
	}
	if picked == withoutVolumes {
		return &volumeRestore{}, nil
	}

	backup := scope.backups[picked]
	var disks kubernetes.VeleroBackupDisks
	var err error
	progress.While(os.Stderr, readingVeleroBackups, func() { disks, err = readVeleroBackupDisksFn(ctx, scope.velero, backup.Name) })
	if err != nil {
		return nil, fmt.Errorf("reading which disks are in the Velero backup %s: %w", backup.Name, err)
	}
	return &volumeRestore{Backup: backup.Name, Taken: &backup.Taken, Namespaces: disks.Namespaces, FileCopies: disks.FileCopies}, nil
}

// unfinishedVolumesRefusal says why an unfinished rebuild's disks can't be restored again, or "". The
// new cluster takes a backup of its own once its apps are up, and going back would lose what was
// written since.
func unfinishedVolumesRefusal(ctx context.Context, settings veleroSettings, plan recoveryPlan) string {
	if plan.Volumes == nil || plan.Volumes.Backup == "" {
		return ""
	}
	var backups []kubernetes.VeleroBackup
	var err error
	progress.While(os.Stderr, readingVeleroBackups, func() { backups, err = readVeleroBackupsFn(ctx, settings) })
	if err != nil {
		return "Couldn't read the Velero backups: " + err.Error() + ". This run changed nothing."
	}
	for _, backup := range backups {
		if strings.HasPrefix(backup.Name, initialVeleroBackupPrefix) && backup.Taken.After(plan.Created) {
			return fmt.Sprintf("The recovery planned on %s UTC already brought the disks back, and Velero has a new backup since. "+
				"Nothing was changed. Finish that recovery first: merge its last pull request, or remove %s and the "+
				"global.postgresql.recover settings from kubeaid-config in one of your own. Then run recover again.",
				shortTime(plan.Created), recoveryPlanFile)
		}
	}
	return ""
}

// withoutVolumes is picked to let the disks start empty. The newest backup is 0, the zero value: huh
// hides the options above that one.
const withoutVolumes = -1

// listedVeleroBackups is how many backups the list shows before it scrolls, and backupNameWidth how
// much of their names.
const (
	listedVeleroBackups = 8
	backupNameWidth     = 24
)

// askVolumes returns the index of the backup to restore the disks from, or withoutVolumes. Tests
// replace it.
var askVolumes = func(backups []kubernetes.VeleroBackup, expiring int) (int, error) {
	var picked int
	question := volumesQuestion(backups, expiring, time.Now(), &picked)
	if err := ui.NewForm(huh.NewGroup(question)).Run(); err != nil {
		return 0, err
	}
	answer := "the disks start empty"
	if picked != withoutVolumes {
		answer = "the disks come from " + backups[picked].Name + ", " + shortTime(backups[picked].Taken) + " UTC"
	}
	fmt.Println(ui.Hang("  ✓ ", answer, ui.BoxContentWidth()) + "\n")
	return picked, nil
}

func volumesQuestion(backups []kubernetes.VeleroBackup, expiring int, now time.Time, picked *int) *huh.Select[int] {
	var options []huh.Option[int]
	hasErrors := false
	for i, backup := range backups {
		note := ""
		if i == 0 {
			note = "newest"
		}
		if backup.HasErrors {
			hasErrors, note = true, "errors"
		}
		line := fmt.Sprintf("%-*s  %s  %-12s  %s", backupNameWidth, nameEnd(backup.Name), shortTime(backup.Taken), ago(now.Sub(backup.Taken)), note)
		options = append(options, huh.NewOption(strings.TrimRight(line, " "), i))
	}
	options = append(options, huh.NewOption("Don't restore volumes: they start empty", withoutVolumes))

	notes := []string{"Never the databases' own disks."}
	if hasErrors {
		notes = append(notes, "One with errors may miss something.")
	}
	if expiring > 0 {
		verb := "aren't"
		if expiring == 1 {
			verb = "isn't"
		}
		notes = append(notes, pluralize(expiring, "backup")+" "+verb+" listed: about to expire.")
	}
	question := huh.NewSelect[int]().
		Title("Restore volumes from   (times in UTC)").
		Description(strings.Join(notes, "\n")).
		Options(options...).
		Value(picked)
	if len(options) > listedVeleroBackups {
		// The title and the notes count too.
		question.Height(listedVeleroBackups + 1 + len(notes))
	}
	return question
}

// nameEnd shortens a long backup's name to its end, where Velero puts the time.
func nameEnd(name string) string {
	if len(name) <= backupNameWidth {
		return name
	}
	return "…" + name[len(name)-backupNameWidth+1:]
}

// lossRow says what's gone of the disks.
func (s recoveryScope) lossRow(plan recoveryPlan, now time.Time) scopeRow {
	switch {
	case plan.Volumes != nil && plan.Volumes.Backup == "":
		return scopeRow{"Other disks", "everything: you chose not to restore them"}
	case !s.volumes:
		return scopeRow{"Other disks", "everything"}
	case plan.Volumes == nil || plan.Volumes.Taken == nil:
		return scopeRow{"Other disks", "changes after the newest Velero backup"}
	}
	taken := *plan.Volumes.Taken
	return scopeRow{"Other disks", fmt.Sprintf("changes after %s UTC (%s)", exactTime(taken), ago(now.Sub(taken)))}
}

// fileCopyRows names the disks that need Velero's node agent, when the new cluster won't have it.
func (s recoveryScope) fileCopyRows(plan recoveryPlan) []scopeRow {
	if s.velero.nodeAgent || plan.Volumes == nil || len(plan.Volumes.FileCopies) == 0 {
		return nil
	}
	return []scopeRow{{"File copies", ui.Warning("everything on " + someNames(plan.Volumes.FileCopies) +
		": only Velero's node agent can restore them. To have it, stop here and set velero.deployNodeAgent: true in " +
		path.Base(veleroValuesFile))}}
}

func (s recoveryScope) diskStep(plan recoveryPlan) string {
	if plan.Volumes == nil || plan.Volumes.Taken == nil {
		return "The disks are restored from the newest Velero backup"
	}
	return "The disks are restored from the Velero backup of " + shortTime(*plan.Volumes.Taken) + " UTC"
}

// namedDisks is how many disks a line names.
const namedDisks = 5

func someNames(names []string) string {
	if len(names) <= namedDisks {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:namedDisks], ", "), len(names)-namedDisks)
}

// addDisks says what came back of the disks that aren't a restored database's.
func (r *recoveryReport) addDisks(scope recoveryScope, plan recoveryPlan) {
	disks := scope.disks
	if plan.Volumes != nil && plan.Volumes.Backup == "" {
		r.notRestored = append(r.notRestored, scopeRow{"Other disks", "started empty, as you chose"})
		return
	}
	if !scope.volumes || disks.Taken.IsZero() {
		r.notRestored = append(r.notRestored, scopeRow{"Other disks", "no backup, so they started empty"})
		return
	}

	from := "from the Velero backup of " + shortTime(disks.Taken) + " UTC"
	if disks.Incomplete {
		r.notRestored = append(r.notRestored, scopeRow{"Other disks", "some are missing: the restore " + from + " had errors"})
	} else {
		r.rows = append(r.rows, scopeRow{"Other disks", "✓ " + from})
	}
	if len(disks.FilesMissing) == 0 {
		return
	}
	why := "Velero copied their files, and they didn't all come back"
	if disks.NoNodeAgent {
		why = "copied file by file, and this Velero has no node agent to copy them back"
	}
	r.notRestored = append(r.notRestored, scopeRow{"File copies", someNames(disks.FilesMissing) + ": " + why})
}

// diskSteps is what the operator does about the disks after a rebuild.
func diskSteps(scope recoveryScope) []ui.Step {
	var steps []ui.Step
	if len(scope.disks.FilesMissing) > 0 && !scope.disks.NoNodeAgent {
		steps = append(steps, ui.Step{
			Text:     "See why the files of some disks didn't come back:",
			Commands: []string{"kubectl get podvolumerestores -n velero -L velero.io/restore-name"},
		})
	}
	if scope.volumes && scope.velero.readOnly {
		steps = append(steps, ui.Step{
			Text: "Set accessMode back to ReadWrite in " + clusterFolderFile(veleroValuesFile) + ". Until then, Velero makes no new backups.",
		})
	}
	return steps
}
