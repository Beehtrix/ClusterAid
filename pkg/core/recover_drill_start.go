// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

const (
	drillAppsFolder    = "apps"
	drillNetworkFolder = "network"
	drillDNSFolder     = "dns"

	drillNetworkApp = "drill-network"
	drillIssuer     = "letsencrypt"

	dnsTokenSecret = "cloudflare-api-token" //nolint:gosec // A Secret's name, not a secret.
	dnsTokenKey    = "api-token"

	podNamespaceLabel = "k8s:io.kubernetes.pod.namespace"
)

// drillInfraCharts are what the copy needs to open its apps, besides what every drill installs.
var drillInfraCharts = []string{constants.NamespaceTraefik, namespaceExternalDNS}

// renderApps writes the apps, already moved to the copy's zone, and what opens them: Traefik,
// external-dns, an issuer and the network rules.
func (r *drillRun) renderApps(ctx context.Context, clusterDir string) error {
	apps := r.plan.apps
	for file, values := range map[string]map[string]any{
		"values-cert-manager.yaml": certManagerValues(apps.zone),
		"values-traefik.yaml":      traefikValues(apps),
		"values-external-dns.yaml": externalDNSValues(r.plan.Name, apps.zone),
	} {
		if err := writeYAML(path.Join(clusterDir, "argocd-apps", file), values); err != nil {
			return err
		}
	}
	for name, policy := range map[string]map[string]any{
		"open-to-the-operator.yaml": openToOperatorPolicy(apps.operatorIP),
		"outgoing-traffic.yaml":     outgoingTrafficPolicy(),
		"database-backups.yaml":     databaseBackupsPolicy(r.plan.buckets()),
	} {
		if err := writeYAML(path.Join(clusterDir, drillNetworkFolder, name), policy); err != nil {
			return err
		}
	}
	token := drillSecret{namespace: namespaceExternalDNS, name: dnsTokenSecret, data: map[string]string{dnsTokenKey: apps.token}}
	if err := sealSecret(ctx, path.Join(clusterDir, drillDNSFolder, "token.yaml"), token); err != nil {
		return err
	}

	for _, app := range []struct {
		name, namespace string
		sources         []any
	}{
		{drillNetworkApp, namespaceKubeSystem, []any{r.folderSource(drillNetworkFolder)}},
		{constants.NamespaceTraefik, constants.NamespaceTraefik, r.chartSources(constants.NamespaceTraefik, "argocd-apps/values-traefik.yaml")},
		{namespaceExternalDNS, namespaceExternalDNS, append(
			r.chartSources(namespaceExternalDNS, "argocd-apps/values-external-dns.yaml"), r.folderSource(drillDNSFolder),
		)},
	} {
		if err := r.writeApp(clusterDir, app.name, app.namespace, app.sources); err != nil {
			return err
		}
	}
	for _, app := range apps.apps {
		if err := r.renderApp(ctx, clusterDir, app); err != nil {
			return err
		}
	}
	return nil
}

func (r *drillRun) renderApp(ctx context.Context, clusterDir string, app drillApp) error {
	folder := path.Join(drillAppsFolder, app.name)
	for i := range app.objects {
		file := fmt.Sprintf("%03d-%s.yaml", i, strings.ToLower(app.objects[i].GetKind()))
		if err := writeYAML(path.Join(clusterDir, folder, file), app.objects[i].Object); err != nil {
			return err
		}
	}
	for i, secret := range app.secrets {
		file := path.Join(clusterDir, folder, fmt.Sprintf("secret-%03d.yaml", i))
		if err := sealSecret(ctx, file, secret); err != nil {
			return err
		}
	}
	return r.writeApp(clusterDir, app.appName(), app.namespace, []any{r.folderSource(folder)})
}

// sealSecret seals the Secret to sync before what reads it.
func sealSecret(ctx context.Context, file string, secret drillSecret) error {
	kind := string(secret.kind)
	if kind == "" {
		kind = "Opaque"
	}
	data := map[string]any{}
	for key, value := range secret.data {
		data[key] = base64.StdEncoding.EncodeToString([]byte(value))
	}
	plaintext, err := yaml.Marshal(map[string]any{
		"apiVersion": "v1",
		"kind":       kindSecret,
		"metadata":   map[string]any{"name": secret.name, "namespace": secret.namespace},
		"type":       kind,
		"data":       data,
	})
	if err != nil {
		return err
	}
	if err := sealDrillSecret(ctx, file, plaintext); err != nil {
		return err
	}
	return yqEdit(ctx, file, `.metadata.annotations."argocd.argoproj.io/sync-wave" = "-1"`)
}

func certManagerValues(zone string) map[string]any {
	// The chart writes the address as it is, and an empty one keeps the live one out.
	const noEmail = `""`
	return map[string]any{
		"cert-manager": map[string]any{"prometheus": map[string]any{"enabled": false}},
		"issuer": map[string]any{
			"enabled": true, "name": drillIssuer, "production": true, "issuerEmail": noEmail, "secret": drillIssuer + "-account-key",
			"solvers": []any{map[string]any{
				"type": "dns", "cloudProvider": "cloudflare", "issuerEmail": noEmail, "dnsZones": []any{zone},
				"cloudProviderSecretRef": map[string]any{"name": dnsTokenSecret, "key": dnsTokenKey},
			}},
		},
	}
}

// traefikValues has Traefik answer on the worker's own ports, with no load balancer. The Service only
// tells external-dns the names, and where Traefik runs.
func traefikValues(apps *drillApps) map[string]any {
	service := map[string]any{"spec": map[string]any{"type": "NodePort", "externalTrafficPolicy": "Local"}}
	if names := apps.hostnames(); len(names) > 0 {
		service["annotations"] = map[string]any{"external-dns.alpha.kubernetes.io/hostname": strings.Join(names, ",")}
	}
	return map[string]any{"traefik": map[string]any{
		"deployment": map[string]any{"kind": "DaemonSet"},
		"ports": map[string]any{
			"web":       map[string]any{"hostPort": 80},
			"websecure": map[string]any{"hostPort": 443},
		},
		"service": service,
		// No load balancer sends the PROXY header, and believing one lets anyone claim an address.
		"additionalArguments": []any{},
		"providers": map[string]any{"kubernetesIngress": map[string]any{
			"publishedService": map[string]any{"enabled": false},
			// Argo CD waits until each Ingress has an address.
			"ingressEndpoint": map[string]any{"hostname": apps.zone},
		}},
		"metrics":             map[string]any{"prometheus": map[string]any{"serviceMonitor": map[string]any{"enabled": false}}},
		"podDisruptionBudget": map[string]any{"enabled": false},
	}}
}

func externalDNSValues(drill, zone string) map[string]any {
	return map[string]any{"external-dns": map[string]any{
		"provider":      map[string]any{"name": "cloudflare"},
		"sources":       []any{"service"},
		"domainFilters": []any{zone},
		"txtOwnerId":    drill,
		"env": []any{map[string]any{
			"name":      "CF_API_TOKEN",
			"valueFrom": map[string]any{"secretKeyRef": map[string]any{"name": dnsTokenSecret, "key": dnsTokenKey}},
		}},
		"serviceMonitor": map[string]any{"enabled": false},
	}}
}

func clusterwidePolicy(name string, spec map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "cilium.io/v2",
		"kind":       "CiliumClusterwideNetworkPolicy",
		"metadata":   map[string]any{"name": name},
		"spec":       spec,
	}
}

func labelIs(key, operator string, values ...string) map[string]any {
	expression := map[string]any{"key": key, "operator": operator}
	if len(values) > 0 {
		list := make([]any, 0, len(values))
		for _, value := range values {
			list = append(list, value)
		}
		expression["values"] = list
	}
	return expression
}

func podsWhere(expressions ...any) map[string]any {
	return map[string]any{"matchExpressions": expressions}
}

// openToOperatorPolicy lets only the operator and the copy's own pods reach Traefik.
func openToOperatorPolicy(operatorIP string) map[string]any {
	return clusterwidePolicy("drill-open-to-the-operator", map[string]any{
		"endpointSelector": podsWhere(labelIs(podNamespaceLabel, "In", constants.NamespaceTraefik)),
		"ingress": []any{
			map[string]any{"fromCIDR": []any{operatorIP + "/32"}},
			map[string]any{"fromEndpoints": []any{podsWhere(labelIs(podNamespaceLabel, "Exists"))}},
		},
	})
}

// outgoingTrafficPolicy keeps every pod inside the copy, except in the namespaces that order
// certificates, write DNS and read git.
func outgoingTrafficPolicy() map[string]any {
	return clusterwidePolicy("drill-outgoing-traffic", map[string]any{
		"endpointSelector": podsWhere(
			labelIs(podNamespaceLabel, "Exists"),
			labelIs(podNamespaceLabel, "NotIn", copyNamespaces()...),
		),
		"egress": []any{map[string]any{"toEntities": []any{"cluster", "kube-apiserver"}}},
	})
}

// databaseBackupsPolicy lets the databases read the buckets they're restored from.
func databaseBackupsPolicy(buckets []backupsBucket) map[string]any {
	names := []any{}
	var allowed []string
	for _, bucket := range buckets {
		host, port := bucketHost(bucket.endpoint)
		names = append(names, map[string]any{"matchName": host}, map[string]any{"matchPattern": "*." + host})
		allowed = append(allowed, port)
	}
	slices.Sort(allowed)
	ports := []any{}
	for _, port := range slices.Compact(allowed) {
		ports = append(ports, map[string]any{"port": port, "protocol": "TCP"})
	}
	if slices.ContainsFunc(buckets, func(bucket backupsBucket) bool { return bucket.endpoint == "" }) {
		names = append(names, map[string]any{"matchPattern": "*.s3.amazonaws.com"}, map[string]any{"matchPattern": "*.s3.*.amazonaws.com"},
			map[string]any{"matchPattern": "s3.*.amazonaws.com"})
	}
	return clusterwidePolicy("drill-database-backups", map[string]any{
		"endpointSelector": podsWhere(labelIs("k8s:cnpg.io/cluster", "Exists")),
		"egress": []any{
			map[string]any{
				"toEndpoints": []any{map[string]any{"matchLabels": map[string]any{podNamespaceLabel: namespaceKubeSystem, "k8s:k8s-app": "kube-dns"}}},
				"toPorts": []any{map[string]any{
					"ports": []any{map[string]any{"port": "53", "protocol": "ANY"}},
					"rules": map[string]any{"dns": []any{map[string]any{"matchPattern": "*"}}},
				}},
			},
			map[string]any{"toFQDNs": names, "toPorts": []any{map[string]any{"ports": ports}}},
		},
	})
}

func bucketHost(endpoint string) (host, port string) {
	if endpoint == "" {
		return "amazonaws.com", "443"
	}
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	address, err := url.Parse(endpoint)
	if err != nil {
		return endpoint, "443"
	}
	if port = address.Port(); port != "" {
		return address.Hostname(), port
	}
	if address.Scheme == "http" {
		return address.Hostname(), "80"
	}
	return address.Hostname(), "443"
}

// folderSource, chartSources and writeApp make the drill's Argo CD apps, which follow its own branch
// and sync only when the CLI says so.
func (r *drillRun) folderSource(folder string) map[string]any {
	return map[string]any{
		"repoURL": r.live.Forks.KubeaidConfigFork.URL, "targetRevision": r.plan.Branch, "path": path.Join("k8s", r.plan.Name, folder),
	}
}

func (r *drillRun) chartSources(chart, valuesFile string) []any {
	forks := config.ParsedGeneralConfig.Forks
	return []any{
		map[string]any{
			"repoURL": forks.KubeaidFork.URL, "path": "argocd-helm-charts/" + chart, "targetRevision": forks.KubeaidFork.Version,
			"helm": map[string]any{"valueFiles": []any{"$values/" + path.Join("k8s", r.plan.Name, valuesFile)}},
		},
		map[string]any{"repoURL": forks.KubeaidConfigFork.URL, "targetRevision": r.plan.Branch, "ref": "values"},
	}
}

func (r *drillRun) writeApp(clusterDir, name, namespace string, sources []any) error {
	return writeYAML(path.Join(clusterDir, "argocd-apps/templates", name+".yaml"), map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       kindApplication,
		"metadata": map[string]any{
			"name":      name,
			"namespace": constants.NamespaceArgoCD,
			"labels": map[string]any{
				"kubeaid.io/version":    config.ParsedGeneralConfig.Forks.KubeaidFork.Version,
				"kubeaid.io/managed-by": "kubeaid",
			},
		},
		"spec": map[string]any{
			"project":     constants.ArgoCDProjectKubeAid,
			"destination": map[string]any{"server": "https://kubernetes.default.svc", "namespace": namespace},
			"sources":     sources,
			"syncPolicy":  map[string]any{"syncOptions": []any{"CreateNamespace=true"}},
		},
	})
}

// drillAppResult is how one app's start went. problem is why it isn't working, or "".
type drillAppResult struct {
	app     drillApp
	problem string
}

// startApps closes the copy off, opens Traefik to the operator, then starts each app whose databases
// came back. An app that doesn't work stops no other one. When the copy can't be closed off or opened,
// it starts none.
func (r *drillRun) startApps(ctx context.Context, databases []drillResult) ([]drillAppResult, error) {
	for _, app := range []string{drillNetworkApp, constants.NamespaceTraefik, namespaceExternalDNS} {
		healthy := func(ctx context.Context) error { return waitForAppHealthyFn(ctx, app) }
		err := startApp(ctx, app, healthy)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			return r.noAppStarted("not started: " + app + " isn't healthy in Argo CD"), nil
		}
	}

	failed := failedDatabases(databases)
	bar := progress.FromCtx(ctx)
	var results []drillAppResult
	for _, app := range r.plan.apps.apps {
		result := drillAppResult{app: app}
		missing := slices.IndexFunc(app.databases, func(database string) bool { return slices.Contains(failed, database) })
		if missing >= 0 {
			result.problem = "its database " + app.databases[missing] + " didn't come back"
			results = append(results, result)
			continue
		}
		healthy := func(ctx context.Context) error { return waitForAppHealthyFn(ctx, app.appName()) }
		if err := startApp(ctx, app.appName(), healthy); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			result.problem = "it isn't healthy in Argo CD"
			bar.Substep("Couldn't start " + app.name + ": " + err.Error())
		}
		results = append(results, result)
	}
	return results, nil
}

func (r *drillRun) noAppStarted(problem string) []drillAppResult {
	results := make([]drillAppResult, 0, len(r.plan.apps.apps))
	for _, app := range r.plan.apps.apps {
		results = append(results, drillAppResult{app: app, problem: problem})
	}
	return results
}
