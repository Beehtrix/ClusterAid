// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// maxDrillNameLength leaves room for "mgmt-" in a k3d cluster name, which has at most 32 characters.
const maxDrillNameLength = 27

var drillNamePattern = regexp.MustCompile(`^[a-z]([a-z0-9-]*[a-z0-9])?$`)

// drillPlan is what a drill will build.
type drillPlan struct {
	Name, Live string
	Branch     string
	Created    time.Time
	// Databases has every backed up database. The ones that aren't restored are left out of the copy.
	Databases []databaseRestore

	worker config.HCloudAutoScalableNodeGroup

	// notTested are the databases a drill can't restore, and unread the apps whose charts couldn't be
	// read, so their databases aren't known.
	notTested []unrestoredDatabase
	unread    []string

	// keys read each backups bucket from inside the copy. liveKeys is set when some are the live
	// cluster's, which can also write. typedKeys names the buckets with keys the operator typed to
	// read the backups.
	keys      map[backupsBucket]config.S3Credentials
	liveKeys  bool
	typedKeys []string

	// apps is what the copy runs besides its databases, or nil for databases only.
	apps *drillApps
}

func (p drillPlan) k3dName() string { return constants.ManagementClusterNamePrefix + p.Name }

// restores are the databases the drill brings back.
func (p drillPlan) restores() []databaseRestore {
	var restores []databaseRestore
	for _, restore := range p.Databases {
		if restore.pointInTime() {
			restores = append(restores, restore)
		}
	}
	return restores
}

func defaultDrillName(live string) string {
	const suffix = "-drill"
	base := strings.ToLower(live)
	if len(base)+len(suffix) > maxDrillNameLength {
		base = strings.TrimRight(base[:maxDrillNameLength-len(suffix)], "-")
	}
	return base + suffix
}

// checkDrillName refuses a name the cleanup couldn't tell from the live cluster's.
func checkDrillName(name, live string) error {
	if !drillNamePattern.MatchString(name) {
		return errors.New("use lowercase letters, digits and dashes, starting with a letter")
	}
	if len(name) > maxDrillNameLength {
		return fmt.Errorf("use at most %d characters", maxDrillNameLength)
	}
	if strings.EqualFold(name, live) {
		return errors.New("that's the live cluster's name")
	}
	if strings.HasPrefix(strings.ToLower(live), name+"-") {
		return fmt.Errorf("%s starts with it, so their servers would look alike", live)
	}
	return nil
}

// Tests replace these screens.
var (
	askDrillName = func(live string) (string, error) {
		name := defaultDrillName(live)
		err := ui.NewForm(huh.NewGroup(drillNameQuestion(live, &name))).Run()
		return strings.TrimSpace(name), err
	}

	// askDrillBucketKeys returns nil when the operator has no read-only keys.
	askDrillBucketKeys = func(bucket string) (*config.S3Credentials, error) {
		var id, secret string
		if err := ui.NewForm(huh.NewGroup(drillKeysQuestions(bucket, &id, &secret)...)).Run(); err != nil {
			return nil, err
		}
		keys := &config.S3Credentials{AccessKeyID: strings.TrimSpace(id), SecretAccessKey: strings.TrimSpace(secret)}
		if keys.AccessKeyID == "" {
			return nil, nil
		}
		failure.AddSecret(keys.AccessKeyID)
		failure.AddSecret(keys.SecretAccessKey)
		return keys, nil
	}

	askToUseLiveKeys = func(live string) error {
		var typed string
		return ui.NewForm(huh.NewGroup(liveKeysQuestion(live, &typed))).Run()
	}

	askToStartDrill = func(name string) (bool, error) {
		agreed := false
		err := ui.NewForm(huh.NewGroup(ui.NewConfirm().
			Title("Create " + name + " now?").
			Affirmative("Yes, start the drill").
			Negative("No").
			Value(&agreed))).Run()
		return agreed, err
	}

	// checkDrillBucketKeys reads each picked database's folder with the keys the copy gets.
	checkDrillBucketKeys = func(ctx context.Context, plan drillPlan) error {
		return checkBackupsReadable(ctx, drillBucketClient, plan)
	}
)

func checkBackupsReadable(
	ctx context.Context, clientOf func(backupsBucket, config.S3Credentials) awsServices.S3API, plan drillPlan,
) error {
	for _, restore := range plan.restores() {
		bucket := drillBucket(restore.database)
		folder := restore.database.backupFolder(restore.FromRevision) + "base/"
		backups, err := readBaseBackups(ctx, clientOf(bucket, plan.keys[bucket]), bucket.name, folder)
		if err != nil {
			return err
		}
		if len(backups) == 0 {
			return fmt.Errorf("they see no finished backup in %s of the bucket %s", folder, bucket.name)
		}
	}
	return nil
}

func drillNameQuestion(live string, name *string) *huh.Input {
	return huh.NewInput().
		Title("Name for the drill cluster").
		Description("Its servers, network and git branch carry this name.\n" + live + " keeps running and isn't changed.").
		Value(name).
		Validate(func(value string) error { return checkDrillName(strings.TrimSpace(value), live) })
}

func drillKeysQuestions(bucket string, id, secret *string) []huh.Field {
	return []huh.Field{
		huh.NewInput().
			Title("Access key ID that can only read " + bucket).
			Description("The copy gets it instead of the live keys, so it can't write\nto the live backups. Leave it empty if you have none.").
			Value(id),
		huh.NewInput().
			Title("Its secret access key").
			EchoMode(huh.EchoModePassword).
			Value(secret).
			Validate(func(value string) error {
				if (strings.TrimSpace(value) == "") != (strings.TrimSpace(*id) == "") {
					return errors.New("fill in both, or neither")
				}
				return nil
			}),
	}
}

func liveKeysQuestion(live string, typed *string) *huh.Input {
	return huh.NewInput().
		Title("Type " + live + " to put its own bucket keys in the copy").
		Description("They can write to the live backups. The copy runs no backup,\nbut only read-only keys would stop one.").
		Value(typed).
		Validate(func(value string) error {
			if strings.TrimSpace(value) != live {
				return errors.New("that isn't " + live)
			}
			return nil
		})
}

func drillField(label, value string) string {
	return ui.Hang(ui.Field(label, 11, ""), value, ui.BoxContentWidth())
}

// notTestedLines are the databases the drill says nothing about, each with why.
func (p drillPlan) notTestedLines() []string {
	var lines []string
	if len(p.notTested) > 0 {
		lines = append(lines, drillField("Not tested", notListedNames(p.notTested)))
	}
	if len(p.unread) > 0 {
		lines = append(lines, drillField("Not read", strings.Join(p.unread, ", ")+": couldn't read their charts"))
	}
	return lines
}

// drillPlanLines is the plan, as the box before the confirm shows it.
func drillPlanLines(plan drillPlan) []string {
	lines := []string{
		drillField("Copy", plan.Name),
		drillField("Live", plan.Live+" keeps running, unchanged"),
	}
	for _, restore := range plan.Databases {
		lines = append(lines, drillField(strings.ToUpper(restore.Instance), restore.describe()))
	}
	lines = append(lines, plan.notTestedLines()...)

	disks := "1 disk"
	if count := len(plan.restores()); count > 1 {
		disks = fmt.Sprintf("%d disks", count)
	}
	holds := []string{"the live Hetzner token"}
	if plan.liveKeys {
		holds = append(holds, "the live bucket keys")
	}
	for _, bucket := range plan.typedKeys {
		holds = append(holds, "your keys for "+bucket)
	}
	off := "apps, backups, DNS, certificates, alerts"
	if plan.apps != nil {
		off = "backups, alerts, the apps' outgoing traffic"
		holds = append(holds, "the DNS token of the copy")
		lines = append(lines, plan.apps.planLines()...)
		disks += ", and the apps'"
	}
	return append(lines,
		"",
		drillField("Creates", "2 servers, 1 load balancer, "+disks),
		drillField("Costs", "Hetzner bills them until you delete the drill"),
		drillField("Off", off),
		drillField("Holds", joinNames(holds)),
		drillField("Open", "its API is on the internet, behind login,"),
		drillField("", "and it holds a copy of the live data"),
	)
}

// drillResult is how one database's restore went.
type drillResult struct {
	restore databaseRestore
	took    time.Duration
	// problem is why it didn't come back, or "".
	problem string
}

func failedDatabases(results []drillResult) []string {
	var failed []string
	for _, result := range results {
		if result.problem != "" {
			failed = append(failed, result.restore.Instance)
		}
	}
	return failed
}

// drillEnding is how a drill got to its cleanup. The zero value is a drill that stopped on the way.
type drillEnding int

const (
	drillStopped drillEnding = iota
	drillPartlyRestored
	drillRestored
)

func endingOf(results []drillResult) drillEnding {
	if len(failedDatabases(results)) > 0 {
		return drillPartlyRestored
	}
	return drillRestored
}

func drillResultTitle(results []drillResult) string {
	failed := len(failedDatabases(results))
	switch {
	case failed > 0 && len(results) == 1:
		return "✗ The database didn't come back"
	case failed > 0:
		return fmt.Sprintf("✗ %d of %d databases didn't come back", failed, len(results))
	case len(results) == 1:
		return "✓ The backup restores"
	}
	return "✓ The backups restore"
}

func drillResultColour(results []drillResult) lipgloss.TerminalColor {
	if len(failedDatabases(results)) > 0 {
		return ui.ErrorColour
	}
	return ui.Success
}

// drillResultLines is each database's outcome, then what that does and doesn't prove.
func drillResultLines(plan drillPlan, results []drillResult) []string {
	var lines, restored []string
	for _, result := range results {
		name := strings.ToUpper(result.restore.Instance)
		if result.problem != "" {
			lines = append(lines, drillField(name, "didn't come back"), drillField("", result.problem))
			continue
		}
		restored = append(restored, result.restore.Instance)
		lines = append(lines, drillField(name, "came back in "+progress.FormatDuration(result.took)))
	}
	for _, restore := range plan.Databases {
		if !restore.pointInTime() {
			lines = append(lines, drillField(strings.ToUpper(restore.Instance), "left out, not tested"))
		}
	}
	lines = append(append(lines, plan.notTestedLines()...), "")

	switch {
	case len(restored) == 0:
		return append(lines, "Find out what went wrong before you delete the drill.")
	case len(restored) < len(results):
		return append(lines,
			"Postgres started for "+joinNames(restored)+" only. The rows aren't",
			"checked. Find out what went wrong before you delete the drill.")
	}
	from := "the backup"
	switch {
	case len(restored) == 2:
		from = "both backups"
	case len(restored) > 2:
		from = "all the backups"
	}
	return append(lines,
		"Postgres started from "+from+". The rows aren't",
		"checked: look at them before you delete the drill.")
}

// planLines are the apps the copy starts, the ones it doesn't, and who can open them.
func (a *drillApps) planLines() []string {
	var names []string
	for _, app := range a.apps {
		names = append(names, app.name)
	}
	lines := []string{"", drillField("Apps", joinNames(names))}
	if len(a.leftOut) > 0 {
		lines = append(lines, drillField("Left out", strings.Join(leftOutNames(a.leftOut), ", ")))
	}
	return append(lines,
		drillField("Zone", a.zone+", with a real certificate per name"),
		drillField("Opens for", a.operatorIP+" only, your address now"),
	)
}

// drillAppLines is where each app of the copy answers, and what differs from the live one.
func drillAppLines(plan drillPlan, results []drillAppResult) []string {
	var lines []string
	for _, result := range results {
		name := strings.ToUpper(result.app.name)
		if result.problem != "" {
			lines = append(lines, drillField(name, "doesn't work: "+result.problem))
			continue
		}
		where := "runs, with no name to open it by"
		if len(result.app.hostnames) > 0 {
			where = "https://" + strings.Join(result.app.hostnames, ", https://")
		}
		lines = append(lines, drillField(name, where))
	}
	if len(plan.apps.leftOut) > 0 {
		lines = append(lines, drillField("Left out", strings.Join(leftOutNames(plan.apps.leftOut), ", ")))
	}
	return append(lines, "",
		"Names stored inside a database don't change, like Keycloak's",
		"redirect URLs, so a login can still go to a live name.",
		"The apps' own disks started empty, and their outgoing",
		"traffic is blocked. Deleting the drill leaves its records in",
		plan.apps.zone+". Remove them on Cloudflare.")
}
