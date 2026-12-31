// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

//go:build e2e_local

package local

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes/k0s"
)

// TestLocalK0s installs k0s on this machine, reinstalls it after a reset, upgrades it one minor
// version, deletes it, and bootstraps the same config again with kube-router. It also checks a kernel
// whose modules are gone, and a network link k3s left, stop an install.
func TestLocalK0s(t *testing.T) {
	older, newer := k8sVersions(t, true)
	c := newCluster(t, "e2e-k0s", "k0s", older)
	var podCIDR string
	t.Cleanup(func() {
		// Leave the machine without k0s, whatever happened.
		_, _ = c.run(10*time.Minute, "cluster", "delete", "main", "--yes")
	})

	step(t, "kernel modules gone stops the install", func(t *testing.T) {
		running := strings.TrimSpace(sudo(t, "uname", "-r"))
		modules := "/lib/modules/" + running
		// The check needs another kernel's modules, as after a kernel update.
		sudo(t, "mkdir", "-p", "/lib/modules/0.0.0-e2e")
		sudo(t, "touch", "/lib/modules/0.0.0-e2e/modules.dep")
		sudo(t, "mv", modules, modules+".e2e")
		defer func() {
			sudo(t, "mv", modules+".e2e", modules)
			sudo(t, "rm", "-rf", "/lib/modules/0.0.0-e2e")
		}()

		t.Logf("expected failure: %s is hidden on purpose, so the bootstrap below must stop with \"its modules are gone\"", modules)
		output, err := c.run(5*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		require.Error(t, err)
		assert.Contains(t, output, "its modules are gone")
		_, statErr := os.Stat("/etc/systemd/system/k0scontroller.service")
		assert.True(t, os.IsNotExist(statErr), "k0s wasn't installed")
	})

	step(t, "network link k3s left stops the install", func(t *testing.T) {
		sudo(t, "ip", "link", "add", "flannel.1", "type", "vxlan", "id", "1", "dstport", "8472")
		defer sudo(t, "ip", "link", "delete", "flannel.1")
		sudo(t, "ip", "link", "set", "flannel.1", "up")

		t.Log("expected failure: flannel.1 is there on purpose, so the bootstrap below must stop with \"UDP port 8472 is taken\"")
		output, err := c.run(5*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		require.Error(t, err)
		assert.Contains(t, output, "UDP port 8472 is taken")
	})

	step(t, "bootstrap", func(t *testing.T) {
		c.mustRun(45*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		c.requireHealthy()
		requireK0sOutputs(t, c)
		requireCilium(t, c)
		podCIDR = podCIDROf(t, c)
	})

	step(t, "bootstrap again converges", func(t *testing.T) {
		output := c.mustRun(30*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		assert.NotContains(t, output, "ERROR")
		c.requireHealthy()
	})

	step(t, "bootstrap after k0s reset installs again", func(t *testing.T) {
		caBefore, err := os.ReadFile(filepath.Join(c.dir, "k0s-ca.crt"))
		require.NoError(t, err)
		// What an operator runs by hand: it leaves the binary and this config's files. k0s refuses
		// to reset while it runs.
		sudo(t, "k0s", "stop")
		sudo(t, "k0s", "reset")

		c.mustRun(45*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		c.requireHealthy()
		caAfter, err := os.ReadFile(filepath.Join(c.dir, "k0s-ca.crt"))
		require.NoError(t, err)
		assert.NotEqual(t, string(caBefore), string(caAfter), "the new cluster's CA is kept")
		assert.Equal(t, podCIDR, podCIDROf(t, c), "the first cluster's Cilium is gone, so its pod network is free again")
	})

	step(t, "upgrade one minor version", func(t *testing.T) {
		c.setK8sVersion(newer)
		c.mustRun(45*time.Minute, "cluster", "upgrade", "--skip-pr-workflow")
		c.requireHealthy()
		versions := c.kubectl("get", "nodes", "-o", "jsonpath={.items[*].status.nodeInfo.kubeletVersion}")
		assert.True(t, strings.HasPrefix(versions, newer+"+k0s"), "kubelet %s runs %s", versions, newer)
		requireCilium(t, c)
	})

	step(t, "delete", func(t *testing.T) {
		c.mustRun(15*time.Minute, "cluster", "delete", "main", "--yes")
		for _, path := range []string{"/etc/systemd/system/k0scontroller.service", "/var/lib/k0s"} {
			_, err := os.Stat(path)
			assert.True(t, os.IsNotExist(err), "%s is gone", path)
		}
		for _, link := range []string{"cilium_host", "cilium_net", "cilium_vxlan"} {
			assert.NoDirExists(t, "/sys/class/net/"+link)
		}
		assert.NotContains(t, sudo(t, "find", "/etc/cni", "/opt/cni", "/etc/sysctl.d", "/sys/fs/bpf"), "cilium")
		assert.NotContains(t, sudo(t, "iptables-save"), "CILIUM_")
	})

	step(t, "bootstrap with kube-router after Cilium", func(t *testing.T) {
		path := filepath.Join(c.dir, "general.yaml")
		general, err := os.ReadFile(path)
		require.NoError(t, err)
		general = []byte(strings.Replace(string(general), "distribution: k0s", "distribution: k0s\n    network: kube-router", 1))
		require.NoError(t, os.WriteFile(path, general, 0o600))

		c.mustRun(45*time.Minute, "cluster", "bootstrap", "--skip-monitoring-setup", "--skip-pr-workflow")
		c.requireHealthy()
		requireKubeRouter(t, c)
	})
}

// podCIDROf is the pod network of c's k0sctl config, or "" for k0s's default.
func podCIDROf(t *testing.T, c *cluster) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(c.dir, "k0sctl.yaml"))
	require.NoError(t, err)
	for line := range strings.Lines(string(content)) {
		if cidr, found := strings.CutPrefix(strings.TrimSpace(line), "podCIDR: "); found {
			return cidr
		}
	}
	return ""
}

// networkCheck is a web server on a LoadBalancer Service, and a client. They have their own service
// account : Kubernetes takes a while to add the default one, longer right after an upgrade.
const networkCheck = `apiVersion: v1
kind: Namespace
metadata: {name: e2e-network}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: e2e, namespace: e2e-network}
automountServiceAccountToken: false
---
apiVersion: v1
kind: Pod
metadata: {name: web, namespace: e2e-network, labels: {app: web}}
spec: {serviceAccountName: e2e, terminationGracePeriodSeconds: 0, containers: [{name: web, image: "docker.io/library/busybox:1.37", command: [sh, -c, "echo e2e > /tmp/index.html; httpd -f -p 8080 -h /tmp"]}]}
---
apiVersion: v1
kind: Pod
metadata: {name: client, namespace: e2e-network}
spec: {serviceAccountName: e2e, terminationGracePeriodSeconds: 0, containers: [{name: client, image: "docker.io/library/busybox:1.37", command: [sleep, "3600"]}]}
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: e2e-network}
spec: {type: LoadBalancer, selector: {app: web}, ports: [{port: 18080, targetPort: 8080}]}
`

// ciliumPolicy and kubernetesPolicy keep the client out of the web server.
const (
	ciliumPolicy = `apiVersion: cilium.io/v2
kind: CiliumNetworkPolicy
metadata: {name: web, namespace: e2e-network}
spec:
  endpointSelector: {matchLabels: {app: web}}
  ingress: [{fromEntities: [host]}]
`
	kubernetesPolicy = `apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: web, namespace: e2e-network}
spec: {podSelector: {matchLabels: {app: web}}, policyTypes: [Ingress]}
`
)

// requireCilium checks Cilium is the cluster's network, without kube-router and kube-proxy: its own
// network policies work, and a LoadBalancer Service answers on this machine's address.
func requireCilium(t *testing.T, c *cluster) {
	t.Helper()
	c.kubectl("-n", "cilium", "rollout", "status", "daemonset/cilium", "--timeout=5m")
	systemPods := c.kubectl("-n", "kube-system", "get", "pods", "-o", "name")
	assert.NotContains(t, systemPods, "kube-router")
	assert.NotContains(t, systemPods, "kube-proxy")
	for _, status := range []string{"{.status.sync.status}=Synced", "{.status.health.status}=Healthy"} {
		c.kubectl("-n", "argocd", "wait", "applications.argoproj.io/cilium", "--for=jsonpath="+status, "--timeout=5m")
	}

	node := c.kubectl("get", "nodes", "-o", `jsonpath={.items[0].status.addresses[?(@.type=="InternalIP")].address}`)
	fromHost := func() bool {
		return exec.Command("curl", "-sf", "-m", "5", "http://"+node+":18080").Run() == nil
	}
	requirePolicy(t, c, ciliumPolicy, func() {
		address := func() string {
			return c.kubectl("-n", "e2e-network", "get", "service", "web", "-o", "jsonpath={.status.loadBalancer.ingress[0].ip}")
		}
		require.Eventually(t, func() bool { return address() == node }, time.Minute, 2*time.Second,
			"the LoadBalancer Service gets this machine's address, %s", node)
		require.Eventually(t, fromHost, time.Minute, 2*time.Second, "this machine reaches the Service on its address")
	})
}

// requireKubeRouter checks k0s's kube-router is the cluster's network, though an earlier cluster of
// the same config ran Cilium.
func requireKubeRouter(t *testing.T, c *cluster) {
	t.Helper()
	assert.Contains(t, c.kubectl("-n", "kube-system", "get", "pods", "-o", "name"), "kube-router")
	assert.NotContains(t, c.kubectl("-n", "argocd", "get", "applications.argoproj.io", "-o", "name"), "cilium")
	assert.NotContains(t, c.kubectl("get", "namespaces", "-o", "name"), "cilium")
	requirePolicy(t, c, kubernetesPolicy, func() {})
}

// requirePolicy starts networkCheck, runs before, and checks policy keeps the client out.
func requirePolicy(t *testing.T, c *cluster, policy string, before func()) {
	t.Helper()
	apply := func(manifest string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "manifest.yaml")
		require.NoError(t, os.WriteFile(path, []byte(manifest), 0o600))
		c.kubectl("apply", "-f", path)
	}
	apply(networkCheck)
	// Waits until it's gone, so the next check doesn't start in it.
	defer c.kubectl("delete", "namespace", "e2e-network", "--timeout=2m")
	c.kubectl("-n", "e2e-network", "wait", "--for=condition=Ready", "pod", "--all", "--timeout=5m")

	fromClient := func() bool {
		return exec.Command("kubectl", "--kubeconfig", c.kubeconfig(), "-n", "e2e-network", "exec", "client", "--",
			"wget", "-qO-", "-T", "3", "http://web:18080").Run() == nil
	}
	require.Eventually(t, fromClient, 5*time.Minute, 2*time.Second, "pods reach the Service")
	before()
	apply(policy)
	require.Eventually(t, func() bool { return !fromClient() }, time.Minute, 2*time.Second, "the policy keeps the client out")
}

// requireK0sOutputs checks the files a k0s install leaves: the k0sctl config, the CA it keeps, and
// a kubeconfig for k0s on this machine.
func requireK0sOutputs(t *testing.T, c *cluster) {
	t.Helper()
	for _, name := range []string{"k0sctl.yaml", "k0s-ca.crt"} {
		assert.FileExists(t, filepath.Join(c.dir, name))
	}
	server, err := exec.Command("kubectl", "--kubeconfig", c.kubeconfig(),
		"config", "view", "-o", "jsonpath={.clusters[0].cluster.server}").Output()
	require.NoError(t, err)
	assert.Equal(t, k0s.APIAddress, string(server))
}
