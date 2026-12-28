// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils/templates"
)

// TestKubeOneTemplateRendersKubeletConfig proves cloud.bare-metal.kubelet from general.yaml
// lands on every host entry (control-plane and workers) of the rendered KubeOne manifest,
// and stays absent when unset.
func TestKubeOneTemplateRendersKubeletConfig(t *testing.T) {
	controlPlaneAddress := "192.0.2.10"
	workerAddress := "192.0.2.20"
	maxPods := int32(300)

	values := &TemplateValues{
		ClusterConfig: config.ClusterConfig{Name: "demo", K8sVersion: "v1.35.6"},
		BareMetalConfig: &config.BareMetalConfig{
			SSH: config.BareMetalSSHConfig{Port: 22},
			Kubelet: &config.BareMetalKubeletConfig{
				MaxPods:        &maxPods,
				SystemReserved: map[string]string{"memory": "256Mi"},
			},
			ControlPlane: config.BareMetalControlPlane{
				Endpoint: config.BareMetalControlPlaneEndpoint{Host: controlPlaneAddress, Port: 6443},
				Hosts:    []*config.BareMetalHost{{PublicAddress: &controlPlaneAddress}},
			},
			NodeGroups: []config.BareMetalNodeGroup{{
				NodeGroup: config.NodeGroup{Name: "workers"},
				Hosts:     []*config.BareMetalHost{{PublicAddress: &workerAddress}},
			}},
		},
	}

	rendered := string(templates.ParseAndExecuteTemplate(
		t.Context(), &KubeaidConfigFileTemplates,
		"templates/kubeone/kubeone-cluster.yaml.tmpl", values,
	))
	t.Logf("--- rendered kubeone-cluster.yaml ---\n%s", rendered)

	// One kubelet block per host : 1 control-plane + 1 worker.
	assert.Equal(t, 2, strings.Count(rendered, "kubelet:"))
	assert.Equal(t, 2, strings.Count(rendered, "maxPods: 300"))
	assert.Equal(t, 2, strings.Count(rendered, "memory: 256Mi"))

	values.BareMetalConfig.Kubelet = nil
	rendered = string(templates.ParseAndExecuteTemplate(
		t.Context(), &KubeaidConfigFileTemplates,
		"templates/kubeone/kubeone-cluster.yaml.tmpl", values,
	))
	assert.NotContains(t, rendered, "kubelet:")
}

// KubeOne must refuse another server too, and it reads the key as base64.
func TestKubeOneConfigHasTheHostKeys(t *testing.T) {
	const line = "192.0.2.10 ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGZvb2Jhcnh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4eHh4"
	controlPlaneAddress, workerAddress := "192.0.2.10", "192.0.2.20"
	values := &TemplateValues{
		ClusterConfig: config.ClusterConfig{Name: "demo", K8sVersion: "v1.35.6"},
		BareMetalConfig: &config.BareMetalConfig{
			SSH: config.BareMetalSSHConfig{Port: 22, KnownHosts: []string{line}},
			ControlPlane: config.BareMetalControlPlane{
				Endpoint: config.BareMetalControlPlaneEndpoint{Host: controlPlaneAddress, Port: 6443},
				Hosts:    []*config.BareMetalHost{{PublicAddress: &controlPlaneAddress}},
			},
			NodeGroups: []config.BareMetalNodeGroup{{Hosts: []*config.BareMetalHost{{PublicAddress: &workerAddress}}}},
		},
	}

	rendered := templates.ParseAndExecuteTemplate(
		t.Context(), &KubeaidConfigFileTemplates, "templates/kubeone/kubeone-cluster.yaml.tmpl", values,
	)
	var cluster struct {
		ControlPlane, StaticWorkers struct {
			Hosts []struct {
				PublicAddress    string
				SSHHostPublicKey []byte
			}
		}
	}
	require.NoError(t, yaml.Unmarshal(rendered, &cluster))

	_, _, key, _, _, err := ssh.ParseKnownHosts([]byte(line))
	require.NoError(t, err)
	assert.Equal(t, key.Marshal(), cluster.ControlPlane.Hosts[0].SSHHostPublicKey)
	assert.Equal(t, workerAddress, cluster.StaticWorkers.Hosts[0].PublicAddress)
	assert.Empty(t, cluster.StaticWorkers.Hosts[0].SSHHostPublicKey)
}
