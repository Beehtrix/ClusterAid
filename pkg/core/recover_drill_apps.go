// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	coreV1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

const (
	kindIngress      = "Ingress"
	kindIngressRoute = "IngressRoute"
	kindCertificate  = "Certificate"
	kindSecret       = "Secret"
	kindSealedSecret = "SealedSecret"
	kindCronJob      = "CronJob"
)

var (
	// startedKinds are what an app in the copy may create. An app that needs anything else, such as an
	// operator or cluster-wide rights, isn't started.
	startedKinds = []string{
		"Deployment", "StatefulSet", "DaemonSet", "Job", kindCronJob, "Service", "ConfigMap", kindSecret, "ServiceAccount", "Role",
		"RoleBinding", "PersistentVolumeClaim", "PodDisruptionBudget", "HorizontalPodAutoscaler",
		kindIngress, kindIngressRoute, "Middleware", kindCertificate,
	}

	// droppedKinds are left out of an app that is started: monitoring, whose kinds the copy doesn't
	// have, backups, and network rules, which the copy has its own of.
	droppedKinds = []string{
		"ServiceMonitor", "PodMonitor", "Probe", "PrometheusRule", "VerticalPodAutoscaler", "NetworkPolicy",
		"CiliumNetworkPolicy", kindSealedSecret, "Namespace",
	}

	// neverStartedCharts act on the cloud account, DNS or the backups, or are the copy's own.
	neverStartedCharts = []string{
		"argo-cd", "cert-manager", "sealed-secrets", "cluster-api-operator", "capi-cluster", "hcloud-csi-driver", "cloudnative-pg",
		"traefik", "external-dns", "velero", "cilium",
	}

	// dnsCharts are the charts that hold a token to change DNS.
	dnsCharts = []string{"cert-manager", "external-dns"}
)

const (
	namespaceExternalDNS = "external-dns"
	namespaceKubeSystem  = "kube-system"
)

// copyNamespaces hold what the copy itself runs. Their traffic isn't blocked, so no app goes there.
func copyNamespaces() []string {
	return []string{
		constants.NamespaceArgoCD, constants.NamespaceCertManager, constants.NamespaceCloudNativePG,
		constants.NamespaceSealedSecrets, constants.NamespaceTraefik, namespaceExternalDNS, namespaceKubeSystem,
	}
}

// drillSecret is a Secret of the live cluster, decrypted in memory only.
type drillSecret struct {
	namespace, name string
	kind            coreV1.SecretType
	data            map[string]string
}

func (s drillSecret) String() string { return "the Secret " + s.namespace + "/" + s.name }

// drillApp is one app the copy starts, with exactly the objects it creates there.
type drillApp struct {
	name, namespace string
	objects         []unstructured.Unstructured
	secrets         []drillSecret
	hostnames       []string
	// databases are the ones it can't run without.
	databases []string
}

func (a drillApp) appName() string { return "drill-app-" + a.name }

type leftOutApp struct{ name, why string }

// drillApps is everything the copy runs besides its databases, already moved to the copy's zone.
type drillApps struct {
	zone, token string
	// operatorIP is the only address that can open the apps.
	operatorIP string

	apps    []drillApp
	leftOut []leftOutApp
	// databaseLogins are the Secrets the databases take their password from, by database.
	databaseLogins map[string]drillSecret
	marks          liveMarks
}

func (a *drillApps) hostnames() []string {
	var names []string
	for _, app := range a.apps {
		names = append(names, app.hostnames...)
	}
	return names
}

// liveApp is an app as the live cluster runs it. err is why its chart couldn't be read.
type liveApp struct {
	app     argoCDV1Alpha1.Application
	objects []unstructured.Unstructured
	err     error
}

func (a liveApp) uses(charts []string) bool {
	return slices.ContainsFunc(a.app.Spec.GetSources(), func(source argoCDV1Alpha1.ApplicationSource) bool {
		return slices.Contains(charts, path.Base(source.Path))
	})
}

func (a liveApp) namespaceOf(object *unstructured.Unstructured) string {
	if namespace := object.GetNamespace(); namespace != "" {
		return namespace
	}
	return a.app.Spec.Destination.Namespace
}

func renderLiveApps(ctx context.Context, repos appRepos) ([]liveApp, error) {
	apps, err := clusterApps(ctx, repos)
	if err != nil {
		return nil, err
	}
	var rendered []liveApp
	for i := range apps {
		if apps[i].Name == constants.ArgoCDAppRoot || apps[i].Name == "secrets" {
			continue
		}
		objects, err := appObjects(ctx, &apps[i], repos, "")
		rendered = append(rendered, liveApp{apps[i], objects, err})
	}
	return rendered, nil
}

// zonesOf are the live zones the apps answer in.
func zonesOf(live *config.GeneralConfig, apps []liveApp) []string {
	var hostnames, filters []string
	for _, app := range apps {
		for i := range app.objects {
			hostnames = append(hostnames, objectHostnames(&app.objects[i])...)
			filters = append(filters, domainFilters(&app.objects[i])...)
		}
	}
	return liveZones(live, hostnames, filters)
}

// drillAppReader turns the live cluster's apps into the copy's.
type drillAppReader struct {
	live     *config.GeneralConfig
	restores []databaseRestore
	zones    []string
	// secrets are the live Secrets by namespace/name, and closed the ones no key opens.
	secrets map[string]drillSecret
	closed  []string
	found   *drillApps
}

// liveSecrets opens the live cluster's SealedSecrets in memory.
func (r *drillAppReader) liveSecrets(clusterDir string, backups []kubernetes.SealedSecretsKeyBackup) error {
	sealed, err := kubernetes.ReadSealedSecrets(clusterDir)
	if err != nil {
		return fmt.Errorf("reading the SealedSecrets: %w", err)
	}
	opened, closed, err := kubernetes.OpenSealedSecrets(sealed, backups)
	if err != nil {
		return err
	}
	r.closed, r.secrets = closed, map[string]drillSecret{}
	for i := range opened {
		secret := newDrillSecret(&opened[i])
		r.secrets[secret.namespace+"/"+secret.name] = secret
	}
	return nil
}

func newDrillSecret(secret *coreV1.Secret) drillSecret {
	data := map[string]string{}
	for key, value := range secret.Data {
		data[key] = string(value)
	}
	maps.Copy(data, secret.StringData)
	return drillSecret{namespace: secret.Namespace, name: secret.Name, kind: secret.Type, data: data}
}

// read fills in the apps the copy starts, and refuses when anything of the live cluster is left in
// them. tokens are the live ones ClusterAid itself knows.
func (r *drillAppReader) read(apps []liveApp, tokens []liveToken) error {
	r.found.databaseLogins = map[string]drillSecret{}
	if err := r.readMarks(apps, tokens); err != nil {
		return err
	}
	for _, app := range apps {
		if err := r.add(app); err != nil {
			return err
		}
	}
	if len(r.found.apps) == 0 {
		return errors.New("a drill can start none of the live cluster's apps" + leftOutText(r.found.leftOut) + "." + databasesOnlyAdvice)
	}
	return r.found.check()
}

const databasesOnlyAdvice = " Run the drill again and pick Databases only"

// readMarks notes the live zones and buckets, and the live tokens: the ones DNS is changed with, and
// the keys backups are written with.
func (r *drillAppReader) readMarks(apps []liveApp, tokens []liveToken) error {
	marks := &r.found.marks
	marks.zones, marks.buckets, marks.tokens = r.zones, liveBuckets(r.live), slices.Clone(tokens)
	for _, restore := range r.restores {
		if bucket := drillBucketIn(r.live, restore.database).name; !slices.Contains(marks.buckets, bucket) {
			marks.buckets = append(marks.buckets, bucket)
		}
	}

	namespaces := []string{constants.NamespaceCertManager, namespaceExternalDNS}
	for _, app := range apps {
		if app.uses(dnsCharts) {
			namespaces = append(namespaces, app.app.Spec.Destination.Namespace)
		}
		for i := range app.objects {
			if !isBackup(&app.objects[i]) {
				continue
			}
			for _, secret := range r.namedIn(&app.objects[i], app.namespaceOf(&app.objects[i])) {
				marks.addSecret(secret, "backup key")
			}
		}
	}
	for _, secret := range r.secrets {
		if slices.Contains(namespaces, secret.namespace) {
			marks.addSecret(secret, "DNS token")
		}
	}
	for _, name := range r.closed {
		if namespace, _, _ := strings.Cut(name, "/"); slices.Contains(namespaces, namespace) && len(r.secrets) > 0 {
			return fmt.Errorf("no backed-up key opens the SealedSecret %s, so clusteraid can't tell whether another app has its token.%s",
				name, databasesOnlyAdvice)
		}
	}
	return nil
}

// isBackup reports whether the object writes backups.
func isBackup(object *unstructured.Unstructured) bool {
	return slices.Contains([]string{"ScheduledBackup", "Backup", kindObjectStore}, object.GetKind()) ||
		(object.GetKind() == kindCronJob && strings.Contains(object.GetName(), "backup"))
}

// namedIn are the live Secrets of the namespace that the object names anywhere.
func (r *drillAppReader) namedIn(object *unstructured.Unstructured, namespace string) []drillSecret {
	var named []drillSecret
	walkStrings(object.Object, func(text string) {
		if secret, found := r.secrets[namespace+"/"+text]; found {
			named = append(named, secret)
		}
	})
	return named
}

func (r *drillAppReader) closedIn(object *unstructured.Unstructured, namespace string) string {
	closed := ""
	walkStrings(object.Object, func(text string) {
		if slices.Contains(r.closed, namespace+"/"+text) {
			closed = text
		}
	})
	return closed
}

func (r *drillAppReader) add(live liveApp) error {
	if live.uses(neverStartedCharts) || slices.Contains(copyNamespaces(), live.app.Spec.Destination.Namespace) {
		return nil
	}
	app, why := r.convert(live)
	if why != "" {
		r.found.leftOut = append(r.found.leftOut, leftOutApp{live.app.Name, why})
		return nil
	}
	for _, other := range r.found.apps {
		for _, name := range app.hostnames {
			if slices.Contains(other.hostnames, name) {
				return fmt.Errorf("%s and %s would both answer on %s in the copy.%s", other.name, app.name, name, databasesOnlyAdvice)
			}
		}
	}
	r.found.apps = append(r.found.apps, app)
	return nil
}

// convert makes the copy's version of an app, or says why it isn't started.
func (r *drillAppReader) convert(live liveApp) (drillApp, string) {
	app := drillApp{name: live.app.Name, namespace: live.app.Spec.Destination.Namespace}
	if live.err != nil {
		return app, "couldn't read its chart"
	}
	logins := map[string]drillSecret{}
	for i := range live.objects {
		object := live.objects[i].DeepCopy()
		if slices.Contains(droppedKinds, object.GetKind()) || isBackup(object) {
			continue
		}
		if namespace := live.namespaceOf(object); namespace != app.namespace {
			return app, "it uses the namespace " + namespace + " too"
		}
		if name := r.closedIn(object, app.namespace); name != "" {
			return app, "no key opens its secret " + name
		}
		if object.GroupVersionKind() == cnpgClusterGVK {
			database, why := r.database(object, app.namespace, logins)
			if why != "" {
				return app, why
			}
			app.databases = append(app.databases, database)
			continue
		}
		if !slices.Contains(startedKinds, object.GetKind()) {
			return app, "it needs a " + object.GetKind()
		}
		if why := reachesTheNode(object); why != "" {
			return app, why
		}
		r.addObject(&app, object)
	}
	if len(app.objects) == 0 {
		return app, "it has nothing to start"
	}
	maps.Copy(r.found.databaseLogins, logins)
	return app, ""
}

// database notes the login a restored Postgres of the app is created with. why says what stops the
// app from having it in the copy.
func (r *drillAppReader) database(cluster *unstructured.Unstructured, namespace string, logins map[string]drillSecret) (name, why string) {
	name = strings.TrimSuffix(cluster.GetName(), "-pgsql")
	if !slices.ContainsFunc(r.restores, func(restore databaseRestore) bool {
		return restore.Instance == name && restore.database.namespace == namespace
	}) {
		return name, "its database " + name + " isn't restored"
	}
	for _, method := range []string{"initdb", "recovery"} {
		login, _ := table(cluster.Object, "spec", "bootstrap", method, "secret")["name"].(string)
		if login == "" {
			continue
		}
		secret, found := r.secrets[namespace+"/"+login]
		if !found {
			return name, "its database's secret " + login + " isn't in git"
		}
		logins[name] = secret.moved(r.found.marks.zones, r.found.zone)
	}
	return name, ""
}

func (r *drillAppReader) addObject(app *drillApp, object *unstructured.Unstructured) {
	zones, zone := r.found.marks.zones, r.found.zone
	for _, secret := range r.namedIn(object, app.namespace) {
		app.addSecret(secret.moved(zones, zone))
	}
	if object.GetKind() == kindSecret {
		app.addSecret(secretOf(object, app.namespace).moved(zones, zone))
		return
	}
	moveObject(object, zones, zone)
	openOnlyThroughTraefik(object)
	app.objects = append(app.objects, *object)
	if object.GetKind() == kindCertificate {
		return
	}
	for _, name := range objectHostnames(object) {
		if !slices.Contains(app.hostnames, name) {
			app.hostnames = append(app.hostnames, name)
		}
	}
}

func (a *drillApp) addSecret(secret drillSecret) {
	if !slices.ContainsFunc(a.secrets, func(each drillSecret) bool { return each.name == secret.name }) {
		a.secrets = append(a.secrets, secret)
	}
}

// moved is the Secret with the live names in it moved to the copy's zone. A registry's login stays,
// because the images do.
func (s drillSecret) moved(live []string, zone string) drillSecret {
	if s.isRegistryLogin() {
		return s
	}
	data := map[string]string{}
	for key, value := range s.data {
		if utf8.ValidString(value) {
			value = toCopyZone(value, live, zone)
		}
		data[key] = value
	}
	s.data = data
	return s
}

func (s drillSecret) isRegistryLogin() bool {
	return s.kind == coreV1.SecretTypeDockerConfigJson || s.kind == coreV1.SecretTypeDockercfg
}

// secretOf reads a Secret a chart makes itself. It's sealed like the others, never pushed as it is.
func secretOf(object *unstructured.Unstructured, namespace string) drillSecret {
	secret := drillSecret{namespace: namespace, name: object.GetName(), data: map[string]string{}}
	kind, _ := object.Object["type"].(string)
	secret.kind = coreV1.SecretType(kind)
	for key, value := range table(object.Object, "data") {
		text, _ := value.(string)
		if decoded, err := decodeBase64(text); err == nil {
			secret.data[key] = decoded
		}
	}
	for key, value := range table(object.Object, "stringData") {
		secret.data[key], _ = value.(string)
	}
	return secret
}

// podSpec is a workload's pod, or an empty table.
func podSpec(object *unstructured.Unstructured) map[string]any {
	if object.GetKind() == kindCronJob {
		return table(object.Object, "spec", "jobTemplate", "spec", "template", "spec")
	}
	return table(object.Object, "spec", "template", "spec")
}

// reachesTheNode says how a workload gets around the copy's network rules, or "".
func reachesTheNode(object *unstructured.Unstructured) string {
	spec := podSpec(object)
	if spec["hostNetwork"] == true {
		return "it uses the node's network"
	}
	for _, volume := range tables(spec["volumes"]) {
		if volume["hostPath"] != nil {
			return "it uses the node's files"
		}
	}
	for _, container := range containersOf(object) {
		if table(container, "securityContext")["privileged"] == true {
			return "it runs privileged"
		}
		for _, port := range tables(container["ports"]) {
			if port["hostPort"] != nil {
				return "it uses the node's ports"
			}
		}
	}
	return ""
}

// openOnlyThroughTraefik keeps an object from opening a way in of its own, and has the copy's issuer
// sign its certificates.
func openOnlyThroughTraefik(object *unstructured.Unstructured) {
	spec := table(object.Object, "spec")
	switch object.GetKind() {
	case "Service":
		closeService(object, spec)
	case kindIngress:
		spec["ingressClassName"] = "traefik"
		annotations := object.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		for _, key := range []string{"kubernetes.io/ingress.class", "cert-manager.io/issuer"} {
			delete(annotations, key)
		}
		annotations["cert-manager.io/cluster-issuer"] = drillIssuer
		object.SetAnnotations(annotations)
	case kindCertificate:
		spec["issuerRef"] = map[string]any{"name": drillIssuer, "kind": "ClusterIssuer", "group": "cert-manager.io"}
	}
}

// closeService leaves a Service reachable from inside the copy only, and out of external-dns' sight.
func closeService(object *unstructured.Unstructured, spec map[string]any) {
	annotations := object.GetAnnotations()
	maps.DeleteFunc(annotations, func(key, _ string) bool { return strings.HasPrefix(key, "external-dns.alpha.kubernetes.io/") })
	object.SetAnnotations(annotations)
	if spec["type"] == "ExternalName" {
		return
	}
	for _, key := range []string{
		"type", "externalIPs", "externalTrafficPolicy", "loadBalancerIP", "loadBalancerClass", "loadBalancerSourceRanges",
		"healthCheckNodePort", "allocateLoadBalancerNodePorts",
	} {
		delete(spec, key)
	}
	for _, port := range tables(spec["ports"]) {
		delete(port, "nodePort")
	}
}

// check names everything of the live cluster that's still in what the copy would run.
func (a *drillApps) check() error {
	var problems []error
	lookAtSecret := func(secret drillSecret) {
		marks := a.marks
		if secret.isRegistryLogin() {
			marks.zones = nil
		}
		for _, key := range slices.Sorted(maps.Keys(secret.data)) {
			for _, left := range marks.leftIn(secret.data[key]) {
				problems = append(problems, fmt.Errorf("%s has %s in %s", secret, left, key))
			}
		}
	}
	for _, app := range a.apps {
		for i := range app.objects {
			text, err := textWithoutImages(&app.objects[i])
			if err != nil {
				return err
			}
			for _, left := range a.marks.leftIn(text) {
				problems = append(problems, fmt.Errorf("%s's %s %s has %s", app.name, app.objects[i].GetKind(), app.objects[i].GetName(), left))
			}
		}
		for _, secret := range app.secrets {
			lookAtSecret(secret)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(a.databaseLogins)) {
		lookAtSecret(a.databaseLogins[name])
	}
	if len(problems) == 0 {
		return nil
	}
	return fmt.Errorf("something of the live cluster is still in the apps the copy would run:\n%w\n%s",
		errors.Join(problems...), strings.TrimSpace(databasesOnlyAdvice))
}

func leftOutText(apps []leftOutApp) string {
	if len(apps) == 0 {
		return ""
	}
	return ": " + strings.Join(leftOutNames(apps), ", ")
}

func leftOutNames(apps []leftOutApp) []string {
	var names []string
	for _, app := range apps {
		names = append(names, app.name+" ("+app.why+")")
	}
	return names
}
