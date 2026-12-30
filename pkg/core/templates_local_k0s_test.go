// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// K3s brings a StorageClass, k0s doesn't : a Local k0s cluster gets the LocalPV provisioner's, as
// the default one.
func TestLocalK0sTemplates(t *testing.T) {
	// Mutates globals — sequential only.
	origConfig, origProvider := config.ParsedGeneralConfig, globals.CloudProviderName
	t.Cleanup(func() { config.ParsedGeneralConfig, globals.CloudProviderName = origConfig, origProvider })
	globals.CloudProviderName = constants.CloudProviderLocal

	config.ParsedGeneralConfig = &config.GeneralConfig{}
	config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{Distribution: constants.LocalDistributionK3d}
	assert.NotContains(t, appendCloudProviderNonSecretTemplateNames(nil), constants.LocalPVProvisionerTemplateNames[0])

	config.ParsedGeneralConfig.Cloud.Local.Distribution = constants.LocalDistributionK0s
	assert.Subset(t, appendCloudProviderNonSecretTemplateNames(nil), constants.LocalPVProvisionerTemplateNames)

	const values = "templates/argocd-apps/values-localpv-provisioner.yaml.tmpl"
	assert.Contains(t, renderEmbeddedTemplate(t, values, TemplateValues{LocalK0s: true}), "isDefaultClass: true")
	assert.Equal(t, "---\n", renderEmbeddedTemplate(t, values, TemplateValues{}), "BYOH and bare metal keep the chart's default")
}

// k0s gets Cilium, on this machine's own address, unless an earlier clusteraid installed it with
// kube-router.
func TestLocalK0sCiliumTemplates(t *testing.T) {
	// Mutates globals — sequential only.
	origConfig, origProvider, origK0sctl := config.ParsedGeneralConfig, globals.CloudProviderName, constants.OutputPathLocalK0sctlConfig
	t.Cleanup(func() {
		config.ParsedGeneralConfig, globals.CloudProviderName, constants.OutputPathLocalK0sctlConfig = origConfig, origProvider, origK0sctl
	})
	globals.CloudProviderName = constants.CloudProviderLocal
	constants.OutputPathLocalK0sctlConfig = filepath.Join(t.TempDir(), "k0sctl.yaml")
	config.ParsedGeneralConfig = &config.GeneralConfig{}
	config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{Distribution: constants.LocalDistributionK0s}

	assert.Subset(t, appendCloudProviderNonSecretTemplateNames(nil), constants.CiliumTemplateNames)

	kubeRouter := `apiVersion: k0sctl.k0sproject.io/v1beta1
kind: Cluster
spec:
  hosts: [{localhost: true, role: controller+worker}]
  k0s: {version: v1.36.8+k0s.0}
`
	require.NoError(t, os.WriteFile(constants.OutputPathLocalK0sctlConfig, []byte(kubeRouter), 0o600))
	assert.NotContains(t, appendCloudProviderNonSecretTemplateNames(nil), constants.CiliumTemplateNames[0])

	// kube-router from general.yaml, before the install. What an earlier cluster with Cilium left in
	// kubeaid-config goes, and it's fine when there's nothing.
	require.NoError(t, os.Remove(constants.OutputPathLocalK0sctlConfig))
	config.ParsedGeneralConfig.Cloud.Local.Network = constants.LocalNetworkKubeRouter
	assert.NotContains(t, appendCloudProviderNonSecretTemplateNames(nil), constants.CiliumTemplateNames[0])
	clusterDir := t.TempDir()
	app := filepath.Join(clusterDir, "argocd-apps", "templates", "cilium.yaml")
	require.NoError(t, os.MkdirAll(filepath.Dir(app), 0o750))
	require.NoError(t, os.WriteFile(app, nil, 0o600))
	require.NoError(t, removeCiliumApp(clusterDir))
	assert.NoFileExists(t, app)
	require.NoError(t, removeCiliumApp(clusterDir))

	origRunsEnvoy := runsEnvoyFn
	t.Cleanup(func() { runsEnvoyFn = origRunsEnvoy })
	runsEnvoyFn = func() bool { return true }
	const template = "templates/argocd-apps/values-cilium.yaml.tmpl"
	values := TemplateValues{}
	setLocalK0sCiliumValues(&values)
	assert.YAMLEq(t, `cilium:
  kubeProxyReplacement: "true"
  k8sServiceHost: 127.0.0.1
  k8sServicePort: 6443
  nodeIPAM: {enabled: true}
  defaultLBServiceIPAM: nodeipam
  bpf: {lbSourceRangeAllTypes: true}
`, renderEmbeddedTemplate(t, template, values))

	runsEnvoyFn = func() bool { return false }
	setLocalK0sCiliumValues(&values)
	assert.Contains(t, renderEmbeddedTemplate(t, template, values), "envoy:\n    enabled: false")

	others := renderEmbeddedTemplate(t, template, TemplateValues{ControlPlaneEndpoint: "10.0.0.2", ControlPlaneEndpointPort: "6443"})
	assert.NotContains(t, others, "nodeIPAM")
	assert.NotContains(t, others, "envoy")
}

// Local has no Cluster API, and K3s no Cilium, but both keep the security Apps general.yaml turns on.
func TestLocalTemplatesKeepTheSecurityApps(t *testing.T) {
	// Mutates globals — sequential only.
	origConfig, origProvider := config.ParsedGeneralConfig, globals.CloudProviderName
	t.Cleanup(func() { config.ParsedGeneralConfig, globals.CloudProviderName = origConfig, origProvider })
	globals.CloudProviderName = constants.CloudProviderLocal
	config.ParsedGeneralConfig = &config.GeneralConfig{}
	config.ParsedGeneralConfig.Cluster.Security = config.SecurityConfig{VulnerabilityScanning: true, RuntimeDetection: true}

	for _, distribution := range []string{constants.LocalDistributionK3d, constants.LocalDistributionK0s} {
		config.ParsedGeneralConfig.Cloud.Local = &config.LocalConfig{Distribution: distribution}
		names := getEmbeddedNonSecretTemplateNames()
		assert.Subset(t, names, constants.VulnerabilityScanningTemplateNames, distribution)
		assert.Subset(t, names, constants.RuntimeDetectionTemplateNames, distribution)
		for _, name := range constants.CommonCloudSpecificNonSecretTemplateNames {
			if distribution == constants.LocalDistributionK0s && slices.Contains(constants.CiliumTemplateNames, name) {
				continue
			}
			assert.NotContains(t, names, name, distribution)
		}
	}
}
