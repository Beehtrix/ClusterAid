// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	helmValues "helm.sh/helm/v3/pkg/cli/values"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

// With the drill's values the real chart must restore each database from the drill's ObjectStore, and
// render nothing that writes a backup.
func TestKubeAidDrillDatabases(t *testing.T) {
	kubeAidDir := os.Getenv(envKubeAidDir)
	if kubeAidDir == "" {
		t.Skip(envKubeAidDir + " isn't set : run make check-kubeaid-charts")
	}
	live := useDrillConfig(t)
	plan := testDrillPlan(t, live)

	liveDir := t.TempDir()
	values := chartTestValues(t)
	for _, name := range []string{"argocd-apps/values-keycloakx.yaml", "argocd-apps/values-netbird.yaml"} {
		createFileFromTemplate(t.Context(), filepath.Join(liveDir, name), name+".tmpl", values)
	}
	databases, err := drillDatabases(t.Context(), plan, live, appRepos{kubeAidDir: kubeAidDir, clusterDir: liveDir})
	require.NoError(t, err)
	require.Len(t, databases, 2)

	for _, database := range databases {
		instance := database.restore.Instance
		t.Run(instance, func(t *testing.T) {
			objects := renderKubeAidChart(t, "kubeaid-addons", database.values)
			for name, object := range objects {
				kind, _, _ := strings.Cut(name, "/")
				assert.NotContains(t, []string{"ScheduledBackup", "Backup", "ObjectStore", "CronJob", "Job", "PodMonitor", "Ingress"}, kind, name)
				assert.NotContains(t, asText(t, object), "example.com", name)
				assert.NotContains(t, asText(t, object), testBackupsBucket, name)
			}

			cluster := objects["Cluster/"+instance+"-pgsql"]
			require.NotNil(t, cluster, "the wait looks for this name")
			spec := subMap(t, cluster, "spec")
			assert.NotContains(t, spec, "plugins", "the plugin archives the WAL when it's listed here")
			assert.NotContains(t, spec, "backup")
			assert.EqualValues(t, 1, spec["instances"])
			assert.Contains(t, subMap(t, spec, "bootstrap"), "recovery")

			external, _ := spec["externalClusters"].([]any)
			require.Len(t, external, 1)
			source, _ := external[0].(map[string]any)
			parameters := subMap(t, subMap(t, source, "plugin"), "parameters")
			assert.Equal(t, instance+"-pgsql-backups", parameters["barmanObjectName"])
			assert.Contains(t, parameters["serverName"], "revision-")
		})
	}
}

func TestKubeAidDrillAppCharts(t *testing.T) {
	apps := &drillApps{zone: testCopyZone, operatorIP: "192.0.2.7", apps: []drillApp{{hostnames: []string{"a.copy.example.net", "b.copy.example.net"}}}}

	traefik := renderKubeAidChart(t, "traefik", traefikValues(apps))
	service := traefik["Service/traefik"]
	require.NotNil(t, service)
	assert.Equal(t, "NodePort", subMap(t, service, "spec")["type"])
	assert.Equal(t, "Local", subMap(t, service, "spec")["externalTrafficPolicy"])
	assert.Contains(t, asText(t, service), "external-dns.alpha.kubernetes.io/hostname: a.copy.example.net,b.copy.example.net")
	daemonSet := asText(t, traefik["DaemonSet/traefik"])
	assert.Contains(t, daemonSet, "hostPort: 80\n")
	assert.Contains(t, daemonSet, "hostPort: 443\n")
	assert.Contains(t, daemonSet, "ingressendpoint.hostname="+testCopyZone)
	assert.NotContains(t, daemonSet, "proxyprotocol")
	assert.NotContains(t, daemonSet, "publishedservice")

	dns := asText(t, renderKubeAidChart(t, "external-dns", externalDNSValues(testDrill, testCopyZone))["Deployment/external-dns"])
	for _, want := range []string{
		"--domain-filter=" + testCopyZone, "--txt-owner-id=" + testDrill, "--provider=cloudflare", "--source=service", "CF_API_TOKEN", dnsTokenSecret,
	} {
		assert.Contains(t, dns, want)
	}
	assert.Equal(t, 1, strings.Count(dns, "--domain-filter="))
	assert.Equal(t, 1, strings.Count(dns, "--source="))

	issuer := asText(t, renderKubeAidChart(t, "cert-manager", certManagerValues(testCopyZone))["ClusterIssuer/"+drillIssuer])
	assert.Contains(t, issuer, "email: \"\"")
	assert.Contains(t, issuer, "- "+testCopyZone)
	assert.NotContains(t, issuer, "http01")

	for _, charts := range []map[string]map[string]any{traefik, renderKubeAidChart(t, "external-dns", externalDNSValues(testDrill, testCopyZone))} {
		for name := range charts {
			assert.NotContains(t, name, "ServiceMonitor/", "the copy has no Prometheus")
		}
	}
}

// ClusterAid's own apps, with the values a live cluster gives them.
func TestKubeAidDrillStartsKeycloak(t *testing.T) {
	kubeAidDir := os.Getenv(envKubeAidDir)
	if kubeAidDir == "" {
		t.Skip(envKubeAidDir + " isn't set : run make check-kubeaid-charts")
	}
	reader, _ := crmReader(t)
	reader.restores = testDrillPlan(t, reader.live).Databases
	values := chartTestValues(t)
	var apps []liveApp
	for name, namespace := range map[string]string{"keycloakx": constants.NamespaceKeycloak, "netbird": constants.NamespaceNetBird} {
		file := filepath.Join(t.TempDir(), "values.yaml")
		createFileFromTemplate(t.Context(), file, "argocd-apps/values-"+name+".yaml.tmpl", values)
		app := liveApp{}
		app.app.Name, app.app.Spec.Destination.Namespace = name, namespace
		app.objects, app.err = renderChart(t.Context(), filepath.Join(kubeAidDir, "argocd-helm-charts", name), name, namespace, &helmValues.Options{ValueFiles: []string{file}})
		require.NoError(t, app.err)
		apps = append(apps, app)
	}
	reader.zones = zonesOf(reader.live, apps)
	require.NoError(t, reader.read(apps, nil), reader.found.leftOut)
	t.Log("left out:", reader.found.leftOut)
	for _, app := range reader.found.apps {
		t.Log(app.name, app.hostnames, app.databases)
	}
	assert.Contains(t, reader.found.hostnames(), "keycloak."+testCopyZone)
}
