// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/huh"
	"golang.org/x/net/publicsuffix"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// Tests replace these.
var (
	askToStartApps = func() (bool, error) {
		apps := false
		err := ui.NewForm(huh.NewGroup(startAppsQuestion(&apps))).Run()
		return apps, err
	}
	askCopyZone = func(liveZones []string) (string, error) {
		var zone string
		err := ui.NewForm(huh.NewGroup(copyZoneQuestion(liveZones, &zone))).Run()
		return cleanZone(zone), err
	}
	askCopyToken = func(zone string) (string, error) {
		var token string
		err := ui.NewForm(huh.NewGroup(copyTokenQuestion(zone, &token))).Run()
		token = strings.TrimSpace(token)
		failure.AddSecret(token)
		return token, err
	}

	readDrillAppsFn = readDrillApps
	operatorIPFn    = operatorIP

	cloudflareAPI = "https://api.cloudflare.com/client/v4"
	// cloudflareTrace answers with the address it was asked from.
	cloudflareTrace = "https://cloudflare.com/cdn-cgi/trace"
)

func startAppsQuestion(apps *bool) *huh.Select[bool] {
	return huh.NewSelect[bool]().
		Title("Start the apps in the copy too?").
		Options(
			huh.NewOption("Databases only   prove that the backups restore", false),
			huh.NewOption("Apps too         open them under their own names", true),
		).
		Value(apps)
}

func copyZoneQuestion(liveZones []string, zone *string) *huh.Input {
	return huh.NewInput().
		Title("DNS zone for the copy").
		Description("It must not be the live cluster's zone.").
		Value(zone).
		Validate(func(value string) error {
			if problem := copyZoneProblem(cleanZone(value), liveZones); problem != "" {
				return errors.New(problem)
			}
			return nil
		})
}

func copyTokenQuestion(zone string, token *string) *huh.Input {
	return huh.NewInput().
		Title("Cloudflare API token for " + zone).
		EchoMode(huh.EchoModePassword).
		Value(token).
		Validate(func(value string) error {
			if strings.TrimSpace(value) == "" {
				return errors.New("the copy needs a token of its own")
			}
			return nil
		})
}

func cleanZone(zone string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(zone), "."))
}

// pickApps asks whether to start the apps too, and reads what the copy would run. It returns nil for
// databases only.
func pickApps(ctx context.Context, plan drillPlan) (*drillApps, error) {
	start, err := askToStartApps()
	if err != nil || !start {
		return nil, err
	}
	return readDrillAppsFn(ctx, plan)
}

// readDrillApps reads the live apps from a temporary clone, asks for the copy's own zone and token,
// and moves the apps there. It changes nothing.
func readDrillApps(ctx context.Context, plan drillPlan) (*drillApps, error) {
	live := config.ParsedGeneralConfig
	leaveScratch, err := useScratchWorkspace()
	if err != nil {
		return nil, fmt.Errorf("making a temporary folder: %w", err)
	}
	defer leaveScratch()

	var apps []liveApp
	var backups []kubernetes.SealedSecretsKeyBackup
	progress.While(os.Stderr, "Reading the live cluster's apps", func() {
		if _, err = readClusterFolderFn(ctx); err != nil {
			return
		}
		if apps, err = renderLiveApps(ctx, clusterAppRepos()); err != nil {
			return
		}
		if recovery := live.Cloud.DisasterRecovery; recovery != nil && recovery.SealedSecretsBackups.BucketName != "" {
			backups, err = readSealedSecretsKeyBackupsFn(ctx)
		}
	})
	if err != nil {
		return nil, err
	}

	reader := &drillAppReader{live: live, restores: plan.restores(), zones: zonesOf(live, apps), found: &drillApps{}}
	if err := reader.liveSecrets(clusterAppRepos().clusterDir, backups); err != nil {
		return nil, err
	}
	if reader.found.zone, err = askCopyZone(reader.zones); err != nil {
		return nil, err
	}
	if problem := copyZoneProblem(reader.found.zone, reader.zones); problem != "" {
		return nil, fmt.Errorf("the copy can't use the zone %s: %s", reader.found.zone, problem)
	}
	if reader.found.token, err = askCopyToken(reader.found.zone); err != nil {
		return nil, err
	}
	if err := reader.read(apps, liveTokens(config.ParsedSecretsConfig)); err != nil {
		return nil, err
	}
	progress.While(os.Stderr, "Checking the copy's DNS token", func() {
		err = checkCopyToken(ctx, reader.found, reader.zones)
	})
	if err != nil {
		return nil, err
	}
	reader.found.operatorIP, err = operatorIPFn(ctx)
	return reader.found, err
}

// liveTokens are the live cluster's tokens in secrets.yaml that no app of the copy may have.
func liveTokens(secrets *config.SecretsConfig) []liveToken {
	marks := &liveMarks{}
	if secrets.ACME != nil {
		marks.addToken("Cloudflare token", secrets.ACME.CloudflareAPIToken)
	}
	if secrets.Hetzner != nil {
		marks.addToken("Hetzner token", secrets.Hetzner.APIToken)
	}
	if recovery := secrets.DisasterRecovery; recovery != nil {
		for _, keys := range []*config.S3Credentials{recovery.DatabaseBackups, recovery.SealedSecretsBackups} {
			if keys != nil {
				marks.addToken("backup key", keys.SecretAccessKey)
			}
		}
	}
	return marks.tokens
}

// checkCopyToken refuses a token of the live cluster, or one that can't see the copy's zone or can
// see a live one. external-dns only works in a zone that has exactly the name it's given.
func checkCopyToken(ctx context.Context, apps *drillApps, liveZones []string) error {
	for _, live := range apps.marks.tokens {
		if live.value == apps.token {
			return fmt.Errorf("that's the live %s. Make a Cloudflare token for %s only", live.name, apps.zone)
		}
	}
	visible, err := cloudflareZoneVisible(ctx, apps.token, apps.zone)
	if err != nil {
		return err
	}
	if !visible {
		return fmt.Errorf("that token sees no Cloudflare zone named %s. The zone must be on Cloudflare under exactly that name, "+
			"and the token needs Zone Read and DNS Edit for it", apps.zone)
	}
	for _, zone := range withParents(liveZones) {
		visible, err := cloudflareZoneVisible(ctx, apps.token, zone)
		if err != nil {
			return err
		}
		if visible {
			return fmt.Errorf("that token also reaches the live zone %s. Make one for %s only", zone, apps.zone)
		}
	}
	return nil
}

// withParents adds the domains the zones are in, because Cloudflare may hold them there.
func withParents(zones []string) []string {
	all := slices.Clone(zones)
	for _, zone := range zones {
		registered, err := publicsuffix.EffectiveTLDPlusOne(zone)
		for err == nil && zone != registered {
			_, zone, _ = strings.Cut(zone, ".")
			if !slices.Contains(all, zone) {
				all = append(all, zone)
			}
		}
	}
	return all
}

// cloudflareZoneVisible reports whether the token can see a zone with exactly this name.
func cloudflareZoneVisible(ctx context.Context, token, zone string) (bool, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, cloudflareAPI+"/zones?name="+zone, nil)
	if err != nil {
		return false, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		return false, fmt.Errorf("asking Cloudflare about the zone %s: %w", zone, err)
	}
	defer func() { _ = response.Body.Close() }()
	var answer struct {
		Success bool `json:"success"`
		Result  []struct {
			Name string `json:"name"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&answer); err != nil || !answer.Success {
		return false, fmt.Errorf("asking Cloudflare about the zone %s: it answered %s. Check the token", zone, response.Status)
	}
	for _, found := range answer.Result {
		if strings.EqualFold(found.Name, zone) {
			return true, nil
		}
	}
	return false, nil
}

// operatorIP is the IPv4 address this machine reaches the internet from. The copy's servers have no IPv6.
func operatorIP(ctx context.Context) (string, error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	browser := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", address)
		},
	}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, cloudflareTrace, nil)
	if err != nil {
		return "", err
	}
	response, err := browser.Do(request)
	if err != nil {
		return "", fmt.Errorf("finding the address you'd open the apps from: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	lines := bufio.NewScanner(io.LimitReader(response.Body, 1<<16))
	for lines.Scan() {
		address, found := strings.CutPrefix(lines.Text(), "ip=")
		if !found {
			continue
		}
		if ip, err := netip.ParseAddr(address); err == nil && ip.Is4() {
			return ip.String(), nil
		}
	}
	return "", errors.New("couldn't find the address you'd open the apps from, so nothing could be opened to it alone")
}
