// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coreV1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/urlprotocol"
	gitUtils "github.com/Obmondo/clusteraid/pkg/utils/git"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

const (
	testCopyZone  = "copy.example.net"
	testCopyToken = "token-of-the-copy"
	testLiveToken = "live-dns-token"
)

func TestDrillAppScreens(t *testing.T) {
	apps := true
	view := focusedView(startAppsQuestion(&apps))
	assertFitsScreen(t, view)
	assert.Contains(t, view, "Databases only   prove that the backups restore")
	assert.Contains(t, view, "Apps too         open them under their own names")

	var zone, token string
	for _, input := range []*huh.Input{copyZoneQuestion([]string{"example.com"}, &zone), copyTokenQuestion(testCopyZone, &token)} {
		input.Focus()
		assertFitsScreen(t, input.View())
	}
	assert.Contains(t, copyZoneQuestion(nil, &zone).View(), "It must not be the live cluster's zone.")
}

func TestCopyZone(t *testing.T) {
	live := []string{"zone.example.com", "example.org"}
	for _, zone := range []string{testCopyZone, "drill.example.com", "myexample.org"} {
		assert.Empty(t, copyZoneProblem(zone, live), zone)
	}
	for zone, want := range map[string]string{
		"zone.example.com": "that's the live", "a.example.org": "it's in the live", "example.com": "is in it",
		"": "write a DNS zone", "com": "write a DNS zone", "co.uk": "write a DNS zone", "a b.net": "write a DNS zone",
		"https://copy.example.net": "write a DNS zone",
	} {
		assert.Contains(t, copyZoneProblem(zone, live), want, zone)
	}
}

func TestToCopyZone(t *testing.T) {
	live := []string{"zone.example.com", "example.com"}
	for text, want := range map[string]string{
		"https://keycloak.example.com/realms": "https://keycloak.copy.example.net/realms",
		"a.zone.example.com,EXAMPLE.com.":     "a.copy.example.net,copy.example.net.",
		"ops@example.com":                     "ops@copy.example.net",
		"notexample.com my-example.com":       "notexample.com my-example.com",
		"example.com.evil.org":                "example.com.evil.org",
	} {
		assert.Equal(t, want, toCopyZone(text, live, testCopyZone))
	}
}

func TestLiveMarksAreFoundInAnyForm(t *testing.T) {
	marks := liveMarks{zones: []string{"example.com"}, buckets: []string{"demo-backups"}, tokens: []liveToken{{"DNS token", testLiveToken}}}
	for text, want := range map[string]string{
		"x: a.Example.com":                         "live zone example.com",
		`Host: a\.example\.com`:                    "live zone example.com",
		"redirect=https%3A%2F%2Fa%2Eexample%2Ecom": "live zone example.com",
		"auth: " + base64.StdEncoding.EncodeToString([]byte("host=a.example.com;")): "live zone example.com",
		"s3://demo-backups/x":                                    "live bucket demo-backups",
		"a" + testLiveToken + "b":                                "live DNS token",
		base64.StdEncoding.EncodeToString([]byte(testLiveToken)): "live DNS token",
	} {
		left := marks.leftIn(text)
		require.Len(t, left, 1, text)
		assert.Contains(t, left[0], want)
		assert.NotContains(t, left[0], testLiveToken)
	}
	assert.Empty(t, marks.leftIn("a.copy.example.net"))
}

func TestObjectHostnames(t *testing.T) {
	objects, err := parseObjects([]byte(`kind: Ingress
spec: {rules: [{host: a.example.com}], tls: [{hosts: [b.example.com]}]}
---
kind: HTTPRoute
spec: {hostnames: [c.example.com]}
---
kind: Gateway
spec: {listeners: [{hostname: "*.d.example.com"}]}
---
kind: IngressRoute
spec: {routes: [{match: "Host(` + "`e.example.com`) || (Host(`f.example.com`, `g.example.com`) && PathPrefix(`/x`))" + `"}]}
---
kind: IngressRouteTCP
spec: {routes: [{match: "HostSNI(` + "`h.example.com`)" + `"}, {match: "HostSNI(` + "`*`)" + `"}]}
`))
	require.NoError(t, err)
	var names []string
	for i := range objects {
		names = append(names, objectHostnames(&objects[i])...)
	}
	assert.Equal(t, []string{
		"a.example.com", "b.example.com", "c.example.com", "*.d.example.com",
		"e.example.com", "f.example.com", "g.example.com", "h.example.com",
	}, names)
}

const crmObjects = `apiVersion: apps/v1
kind: Deployment
metadata: {name: crm}
spec:
  template:
    spec:
      containers:
        - name: crm
          image: registry.example.com/crm:1
          env:
            - {name: URL, value: "https://crm.example.com"}
            - {name: KEY, valueFrom: {secretKeyRef: {name: crm-secret, key: key}}}
---
apiVersion: v1
kind: Service
metadata: {name: crm, annotations: {external-dns.alpha.kubernetes.io/hostname: crm.example.com}}
spec: {type: LoadBalancer, loadBalancerIP: 192.0.2.1, ports: [{port: 80, nodePort: 30080}]}
---
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata: {name: crm, annotations: {cert-manager.io/cluster-issuer: live}}
spec: {ingressClassName: nginx, rules: [{host: crm.example.com}], tls: [{hosts: [crm.example.com], secretName: crm-tls}]}
---
apiVersion: v1
kind: Secret
metadata: {name: made-by-the-chart}
stringData: {url: "https://crm.example.com"}
---
apiVersion: batch/v1
kind: CronJob
metadata: {name: crm-logical-backup}
spec: {jobTemplate: {spec: {template: {spec: {containers: [{name: dump, env: [{valueFrom: {secretKeyRef: {name: crm-backup-creds}}}]}]}}}}}
---
apiVersion: monitoring.coreos.com/v1
kind: ServiceMonitor
metadata: {name: crm}
---
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata: {name: crm-pgsql}
spec: {bootstrap: {initdb: {secret: {name: crm-db}}}}
`

func testLiveApp(t *testing.T, name, manifests string) liveApp {
	t.Helper()
	objects, err := parseObjects([]byte(manifests))
	require.NoError(t, err)
	app := liveApp{objects: objects}
	app.app.Name, app.app.Spec.Destination.Namespace = name, name+"-ns"
	return app
}

func testSecret(namespace, name, key, value string) drillSecret {
	return drillSecret{namespace: namespace, name: name, data: map[string]string{key: value}}
}

// crmReader is a live cluster with one app, crm, and the Secrets it and cert-manager use.
func crmReader(t *testing.T) (reader *drillAppReader, app liveApp) {
	t.Helper()
	reader = &drillAppReader{
		live: useDrillConfig(t), restores: []databaseRestore{crmRestore()}, secrets: map[string]drillSecret{},
		found: &drillApps{zone: testCopyZone, token: testCopyToken, operatorIP: "192.0.2.7"},
	}
	reader.restores[0].database = testCRM
	reader.restores[0].database.namespace = "crm-ns"
	for _, secret := range []drillSecret{
		testSecret("crm-ns", "crm-secret", "key", "https://crm.example.com?x=1"),
		testSecret("crm-ns", "crm-db", "password", "a-database-password"),
		testSecret("crm-ns", "crm-backup-creds", "secret-key", "a-live-backup-key"),
		testSecret("crm-ns", "unused", "key", "example.com"),
		testSecret("cert-manager", "cloudflare", "api-token", testLiveToken),
	} {
		reader.secrets[secret.namespace+"/"+secret.name] = secret
	}
	app = testLiveApp(t, "crm", crmObjects)
	reader.zones = zonesOf(reader.live, []liveApp{app})
	return reader, app
}

func TestDrillMovesAnApp(t *testing.T) {
	reader, live := crmReader(t)
	require.NoError(t, reader.read([]liveApp{live}, nil))
	require.Len(t, reader.found.apps, 1, reader.found.leftOut)
	app := reader.found.apps[0]

	assert.Equal(t, []string{"crm.copy.example.net"}, app.hostnames)
	assert.Equal(t, []string{"crm"}, app.databases)
	kinds := map[string]*unstructured.Unstructured{}
	for i := range app.objects {
		kinds[app.objects[i].GetKind()] = &app.objects[i]
	}
	assert.Len(t, kinds, 3, "no backup, monitoring, database or plain Secret")
	assert.Contains(t, asText(t, kinds["Deployment"].Object), "image: registry.example.com/crm:1", "the nodes pull it as before")
	assert.Contains(t, asText(t, kinds["Deployment"].Object), "https://crm.copy.example.net")
	service := asText(t, kinds["Service"].Object)
	for _, text := range []string{"LoadBalancer", "loadBalancerIP", "nodePort", "external-dns"} {
		assert.NotContains(t, service, text)
	}
	assert.Equal(t, drillIssuer, kinds["Ingress"].GetAnnotations()["cert-manager.io/cluster-issuer"])
	assert.Equal(t, "traefik", subMap(t, kinds["Ingress"].Object, "spec")["ingressClassName"])

	secrets := map[string]drillSecret{}
	for _, secret := range app.secrets {
		secrets[secret.name] = secret
	}
	assert.Len(t, secrets, 2, "only the ones it uses")
	assert.Equal(t, "https://crm.copy.example.net?x=1", secrets["crm-secret"].data["key"])
	assert.Equal(t, "https://crm.copy.example.net", secrets["made-by-the-chart"].data["url"])
	assert.Equal(t, "a-database-password", reader.found.databaseLogins["crm"].data["password"])
}

func TestDrillStopsOnWhatIsLive(t *testing.T) {
	for name, testCase := range map[string]struct{ value, want string }{
		"the DNS token":       {testLiveToken, "the Secret crm-ns/crm-secret has the live DNS token of cert-manager/cloudflare in key"},
		"a token from config": {"token-in-secrets-yaml", "has the live Cloudflare token"},
		"a backup key":        {"a-live-backup-key", "has the live backup key of crm-ns/crm-backup-creds"},
		"a bucket":            {"s3://demo-backups/crm", "has the live bucket demo-backups"},
		"an encoded name":     {base64.StdEncoding.EncodeToString([]byte("https://crm.example.com")), "a name in the live zone example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			reader, app := crmReader(t)
			reader.secrets["crm-ns/crm-secret"] = testSecret("crm-ns", "crm-secret", "key", testCase.value)
			err := reader.read([]liveApp{app}, []liveToken{{"Cloudflare token", "token-in-secrets-yaml"}})
			require.ErrorContains(t, err, testCase.want)
			require.ErrorContains(t, err, "pick Databases only")
			assert.NotContains(t, err.Error(), testLiveToken)
			assert.NotContains(t, err.Error(), "a-live-backup-key")
		})
	}
}

func TestDrillLeavesAppsOut(t *testing.T) {
	deployment := "kind: Deployment\nmetadata: {name: x}\nspec: {template: {spec: {%s}}}\n"
	for want, manifests := range map[string]string{
		"it needs a ClusterRole":           "kind: ClusterRole\nmetadata: {name: x}\n",
		"it uses the namespace other too":  "kind: ConfigMap\nmetadata: {name: x, namespace: other}\n",
		"it uses the node's network":       strings.ReplaceAll(deployment, "%s", "hostNetwork: true"),
		"it uses the node's files":         strings.ReplaceAll(deployment, "%s", "volumes: [{hostPath: {path: /}}]"),
		"it uses the node's ports":         strings.ReplaceAll(deployment, "%s", "containers: [{ports: [{hostPort: 1}]}]"),
		"it runs privileged":               strings.ReplaceAll(deployment, "%s", "containers: [{securityContext: {privileged: true}}]"),
		"no key opens its secret locked":   strings.ReplaceAll(deployment, "%s", "volumes: [{secret: {secretName: locked}}]"),
		"its database shop isn't restored": "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata: {name: shop-pgsql}\n",
		"it has nothing to start":          "kind: ServiceMonitor\nmetadata: {name: x}\n",
	} {
		reader, crm := crmReader(t)
		reader.closed = []string{"other-ns/locked"}
		require.NoError(t, reader.read([]liveApp{crm, testLiveApp(t, "other", manifests)}, nil), want)
		assert.Equal(t, []leftOutApp{{"other", want}}, reader.found.leftOut)
	}

	reader, crm := crmReader(t)
	infra := testLiveApp(t, "velero", "kind: ConfigMap\nmetadata: {name: x}\n")
	infra.app.Spec.Destination.Namespace = "cert-manager"
	require.NoError(t, reader.read([]liveApp{infra, crm}, nil))
	assert.Empty(t, reader.found.leftOut, "what the copy has its own of isn't worth a line")

	reader, crm = crmReader(t)
	reader.closed = []string{"cert-manager/dns"}
	require.ErrorContains(t, reader.read([]liveApp{crm}, nil), "no backed-up key opens the SealedSecret cert-manager/dns")

	reader, _ = crmReader(t)
	require.ErrorContains(t, reader.read(nil, nil), "can start none")
}

func TestDrillRefusesTwoAppsOnOneName(t *testing.T) {
	reader, crm := crmReader(t)
	other := testLiveApp(t, "other", "kind: Ingress\nmetadata: {name: x}\nspec: {rules: [{host: crm.zone.example.com}]}\n")
	require.ErrorContains(t, reader.read([]liveApp{crm, other}, nil), "would both answer on crm.copy.example.net")
}

// useCloudflare answers for a token that sees only the zones.
func useCloudflare(t *testing.T, zones ...string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testCopyToken {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"success":false}`))
			return
		}
		assert.Equal(t, "/zones", r.URL.Path)
		for _, zone := range zones {
			if zone == r.URL.Query().Get("name") {
				_, _ = w.Write([]byte(`{"success":true,"result":[{"name":"` + zone + `"}]}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"success":true,"result":[]}`))
	}))
	saved := cloudflareAPI
	t.Cleanup(func() { server.Close(); cloudflareAPI = saved })
	cloudflareAPI = server.URL
}

func TestCopyTokenIsForTheCopyOnly(t *testing.T) {
	apps := &drillApps{zone: testCopyZone, token: testCopyToken, marks: liveMarks{tokens: []liveToken{{"Cloudflare token", testLiveToken}}}}
	live := []string{"zone.example.com"}

	useCloudflare(t, testCopyZone)
	require.NoError(t, checkCopyToken(t.Context(), apps, live))
	useCloudflare(t)
	require.ErrorContains(t, checkCopyToken(t.Context(), apps, live), "sees no Cloudflare zone named copy.example.net")
	useCloudflare(t, testCopyZone, "example.com")
	require.ErrorContains(t, checkCopyToken(t.Context(), apps, live), "also reaches the live zone example.com")

	apps.token = testLiveToken
	require.ErrorContains(t, checkCopyToken(t.Context(), apps, live), "that's the live Cloudflare token")
	apps.token = "refused"
	err := checkCopyToken(t.Context(), apps, live)
	require.ErrorContains(t, err, "403 Forbidden")
}

func TestOperatorIP(t *testing.T) {
	answer := "fl=1\nip=192.0.2.7\nts=1\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(answer)) }))
	saved := cloudflareTrace
	t.Cleanup(func() { server.Close(); cloudflareTrace = saved })
	cloudflareTrace = server.URL

	ip, err := operatorIP(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "192.0.2.7", ip)
	for _, bad := range []string{"<html>", "ip=0.0.0.0/0\n", "ip=2001:db8::1\n"} {
		answer = bad
		_, err = operatorIP(t.Context())
		require.Error(t, err, bad)
	}
}

// renderDrillApps renders a drill that starts the crm app too.
func renderDrillApps(t *testing.T) (live *config.GeneralConfig, plan drillPlan, clusterDir string, sealed map[string]string) {
	t.Helper()
	reader, app := crmReader(t)
	live = reader.live
	require.NoError(t, reader.read([]liveApp{app}, []liveToken{{"Hetzner token", "live-token"}}))
	plan = testDrillPlan(t, live)
	plan.Databases = reader.restores
	plan.keys = map[backupsBucket]config.S3Credentials{crmBucket: {AccessKeyID: "crm-id", SecretAccessKey: "crm-secret"}}
	plan.apps = reader.found

	saved := sealDrillSecretFn
	t.Cleanup(func() { sealDrillSecretFn = saved })
	sealed = map[string]string{}
	clusterDir = filepath.Join(t.TempDir(), "k8s", testDrill)
	sealDrillSecretFn = func(_ context.Context, file string, plaintext []byte) error {
		name, err := filepath.Rel(clusterDir, file)
		require.NoError(t, err)
		sealed[name] = string(plaintext)
		return os.WriteFile(file, []byte("kind: SealedSecret\nmetadata:\n  name: sealed\n"), 0o600)
	}
	config.ParsedGeneralConfig = drillConfig(live, plan)
	config.ParsedSecretsConfig = &config.SecretsConfig{
		Hetzner: &config.HetznerCredentials{APIToken: "live-token"}, ACME: &config.ACMECredentials{CloudflareAPIToken: testCopyToken},
	}
	database := drillDatabase{restore: plan.Databases[0], values: map[string]any{"global": map[string]any{"postgresql": map[string]any{
		"instanceName": "crm", "recover": map[string]any{"enabled": true}, "backups": map[string]any{"enabled": false},
		"logicalbackup": map[string]any{"enabled": false}, "monitoring": map[string]any{"enablePodMonitor": false},
	}}}, backups: drillBackups{destination: drillDestination(live, plan.Databases[0].database)}}
	run := &drillRun{plan: plan, live: live, databases: []drillDatabase{database}}
	require.NoError(t, run.render(t.Context(), clusterDir))
	return live, plan, clusterDir, sealed
}

func TestDrillAppFiles(t *testing.T) {
	live, plan, clusterDir, sealed := renderDrillApps(t)
	require.NoError(t, checkDrillFiles(clusterDir, plan, live))

	for _, name := range []string{"dns/token.yaml", "sealed-secrets/cert-manager/cloudflare-api-token.yaml"} {
		require.Contains(t, sealed, name)
	}
	assert.Contains(t, sealed["sealed-secrets/cert-manager/cloudflare-api-token.yaml"], testCopyToken)
	assert.Contains(t, sealed["dns/token.yaml"], base64.StdEncoding.EncodeToString([]byte(testCopyToken)))
	assert.Contains(t, sealed, "databases/crm/login.yaml")
	for name, plaintext := range sealed {
		assert.NotContains(t, plaintext, testLiveToken, name)
	}

	dns := subMap(t, readYAML(t, filepath.Join(clusterDir, "argocd-apps/values-external-dns.yaml")), "external-dns")
	assert.Equal(t, []any{testCopyZone}, dns["domainFilters"])
	assert.Equal(t, testDrill, dns["txtOwnerId"])
	assert.Contains(t, asText(t, readYAML(t, filepath.Join(clusterDir, "network/open-to-the-operator.yaml"))), "192.0.2.7/32")

	service := filepath.Join(clusterDir, "apps/crm/001-service.yaml")
	for want, content := range map[string]string{
		"has a name in the live zone example.com": "kind: Service\nmetadata: {name: crm.example.com}\n",
		"has a Secret":       "kind: Secret\nmetadata: {name: x}\n",
		"isn't one manifest": "a: b\n",
	} {
		require.NoError(t, os.WriteFile(service, []byte(content), 0o600))
		require.ErrorContains(t, checkDrillFiles(clusterDir, plan, live), want)
	}

	plan.apps = nil
	require.Error(t, checkDrillFiles(clusterDir, plan, live), "a databases-only drill has none of these")
}

func TestStartDrillApps(t *testing.T) {
	savedSync, savedHealthy := syncArgoCDAppFn, waitForAppHealthyFn
	t.Cleanup(func() { syncArgoCDAppFn, waitForAppHealthyFn = savedSync, savedHealthy })
	var synced []string
	syncArgoCDAppFn = func(_ context.Context, app string, _ []*argoCDV1Alpha1.SyncOperationResource) error {
		synced = append(synced, app)
		return nil
	}
	waitForAppHealthyFn = func(_ context.Context, app string) error {
		if app == "drill-app-broken" {
			return errors.New("timeout")
		}
		return nil
	}
	crm := crmRestore()
	run := &drillRun{plan: drillPlan{apps: &drillApps{apps: []drillApp{
		{name: "crm", databases: []string{"crm"}}, {name: "broken"}, {name: "wiki"},
	}}}}

	results, err := run.startApps(t.Context(), []drillResult{{restore: crm, problem: "timeout"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"drill-network", "traefik", "external-dns", "drill-app-broken", "drill-app-wiki"}, synced, "closed off first")
	require.Len(t, results, 3)
	assert.Equal(t, "its database crm didn't come back", results[0].problem)
	assert.Equal(t, "it isn't healthy in Argo CD", results[1].problem)
	assert.Empty(t, results[2].problem)

	syncArgoCDAppFn = func(context.Context, string, []*argoCDV1Alpha1.SyncOperationResource) error { return errors.New("no") }
	results, err = run.startApps(t.Context(), nil)
	require.NoError(t, err, "the databases' result still counts")
	require.Len(t, results, 3)
	assert.Equal(t, "not started: drill-network isn't healthy in Argo CD", results[2].problem)
}

func TestDrillAppBoxes(t *testing.T) {
	plan := testDrillPlan(t, useDrillConfig(t))
	app := drillApp{name: "keycloakx", hostnames: []string{"keycloak.copy.example.net"}}
	plan.apps = &drillApps{zone: testCopyZone, operatorIP: "192.0.2.7", apps: []drillApp{app}, leftOut: []leftOutApp{{"netbird", "it needs a ClusterRole"}}}

	box := ui.RenderBox("Drill plan", ui.Accent, drillPlanLines(plan)...)
	assertFitsScreen(t, box)
	for _, want := range []string{"keycloakx", "netbird (it needs a ClusterRole)", "192.0.2.7 only", "the DNS token of the copy"} {
		assert.Contains(t, box, want)
	}
	box = ui.RenderBox("Apps", ui.Accent, drillAppLines(plan, []drillAppResult{{app: app}, {app: drillApp{name: "wiki"}, problem: "it isn't healthy in Argo CD"}})...)
	t.Log("\n" + box)
	assertFitsScreen(t, box)
	assert.Contains(t, box, "https://keycloak.copy.example.net")
	assert.Contains(t, box, "Names stored inside a database don't change")
}

func TestDrillAsksForTheApps(t *testing.T) {
	messages, _, steps, _ := setUpDrill(t)
	require.Empty(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }))
	assert.NotContains(t, *steps, "apps", "databases only is the default")

	messages, _, steps, _ = setUpDrill(t)
	askToStartApps = func() (bool, error) { return true, nil }
	readDrillAppsFn = func(context.Context, drillPlan) (*drillApps, error) {
		return &drillApps{zone: testCopyZone, token: testCopyToken}, nil
	}
	startDrillAppsFn = func(*drillRun, context.Context, []drillResult) ([]drillAppResult, error) {
		assert.Equal(t, testCopyToken, config.ParsedSecretsConfig.ACME.CloudflareAPIToken)
		*steps = append(*steps, "apps")
		return nil, nil
	}
	require.Empty(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }))
	assert.Equal(t, []string{"restore", "apps"}, (*steps)[3:5])

	var provider *fakeDrillCloud
	messages, provider, steps, _ = setUpDrill(t)
	askToStartApps = func() (bool, error) { return true, nil }
	readDrillAppsFn = func(context.Context, drillPlan) (*drillApps, error) {
		return nil, errors.New("crm has the live DNS token")
	}
	assert.Contains(t, runStopping(t, messages, func() { runDrill(t.Context(), drillArgs{yes: true}) }), "crm has the live DNS token. Nothing was created.")
	assert.Empty(t, *steps)
	assert.Empty(t, provider.keys)
}

// The whole reading, from the clone and the key backups on.
func TestReadDrillApps(t *testing.T) {
	setUpDrill(t)
	savedZone, savedToken, savedIP, savedKeys := askCopyZone, askCopyToken, operatorIPFn, readSealedSecretsKeyBackupsFn
	t.Cleanup(func() {
		askCopyZone, askCopyToken, operatorIPFn, readSealedSecretsKeyBackupsFn = savedZone, savedToken, savedIP, savedKeys
	})
	config.ParsedGeneralConfig.Forks.KubeaidConfigFork.URL = testConfigURL
	config.ParsedGeneralConfig.Forks.KubeaidFork.URL = testKubeAidURL
	for url, parsed := range map[string]**urlprotocol.Parsed{
		"https://git.acme.test/acme/kubeaid-config": &config.ParsedGeneralConfig.Forks.KubeaidConfigFork.ParsedURL,
		"https://github.com/Obmondo/kubeaid":        &config.ParsedGeneralConfig.Forks.KubeaidFork.ParsedURL,
	} {
		var err error
		*parsed, err = gitUtils.ParseURL(url)
		require.NoError(t, err)
	}
	readClusterFolderFn = func(context.Context) (clusterFolder, error) {
		repos := clusterAppRepos()
		for file, content := range map[string]string{
			filepath.Join(repos.clusterDir, "argocd-apps/Chart.yaml"):                   "apiVersion: v2\nname: root\nversion: 1.0.0\n",
			filepath.Join(repos.clusterDir, "argocd-apps/values-wiki.yaml"):             "a: b\n",
			filepath.Join(repos.clusterDir, "argocd-apps/templates/wiki.yaml"):          testApp("wiki", strings.ReplaceAll(kubeAidSource("wiki", "values-wiki.yaml"), "k8s/demo/", "k8s/"+filepath.Base(repos.clusterDir)+"/")),
			filepath.Join(repos.kubeAidDir, "argocd-helm-charts/wiki/Chart.yaml"):       "apiVersion: v2\nname: wiki\nversion: 1.0.0\n",
			filepath.Join(repos.kubeAidDir, "argocd-helm-charts/wiki/templates/a.yaml"): "apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata: {name: wiki}\nspec: {rules: [{host: wiki.example.org}]}\n",
		} {
			require.NoError(t, os.MkdirAll(filepath.Dir(file), 0o750))
			require.NoError(t, os.WriteFile(file, []byte(content), 0o600))
		}
		return clusterFolder{}, nil
	}
	readSealedSecretsKeyBackupsFn = func(context.Context) ([]kubernetes.SealedSecretsKeyBackup, error) { return nil, nil }
	askCopyZone = func(live []string) (string, error) {
		assert.Contains(t, live, "example.org", "from the app's Ingress")
		assert.Contains(t, live, "example.com")
		return testCopyZone, nil
	}
	askCopyToken = func(string) (string, error) { return testCopyToken, nil }
	operatorIPFn = func(context.Context) (string, error) { return "192.0.2.7", nil }
	useCloudflare(t, testCopyZone)

	apps, err := readDrillApps(t.Context(), drillPlan{})
	require.NoError(t, err)
	assert.Equal(t, []string{"wiki.copy.example.net"}, apps.hostnames())
	assert.Equal(t, "192.0.2.7", apps.operatorIP)
}

func TestRegistryLoginStays(t *testing.T) {
	login := drillSecret{name: "pull", kind: coreV1.SecretTypeDockerConfigJson, data: map[string]string{".dockerconfigjson": `{"auths":{"registry.example.com":{}}}`}}
	assert.Equal(t, login, login.moved([]string{"example.com"}, testCopyZone))
	apps := &drillApps{marks: liveMarks{zones: []string{"example.com"}}, apps: []drillApp{{secrets: []drillSecret{login}}}}
	require.NoError(t, apps.check())
}
