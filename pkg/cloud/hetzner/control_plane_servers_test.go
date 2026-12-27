// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hetznercloud/hcloud-go/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8c.io/kubeone/pkg/executor"
	kubeonessh "k8c.io/kubeone/pkg/ssh"

	"github.com/Obmondo/clusteraid/pkg/config"
)

func TestConnectToControlPlaneServer(t *testing.T) {
	savedConfig, savedOpen := config.ParsedGeneralConfig, openControlPlaneSSH
	t.Cleanup(func() { config.ParsedGeneralConfig, openControlPlaneSSH = savedConfig, savedOpen })
	config.ParsedGeneralConfig = &config.GeneralConfig{Cloud: config.CloudConfig{Hetzner: &config.HetznerConfig{
		SSHKeyPair: config.HetznerSSHKeyPair{SSHKeyPairConfig: config.SSHKeyPairConfig{PrivateKey: "key"}},
	}}}

	var tried []string
	answers := ""
	openControlPlaneSSH = func(_ context.Context, opts kubeonessh.Opts) (executor.Interface, error) {
		route := opts.Hostname
		if opts.Bastion != "" {
			route += " through " + opts.Bastion
		}
		tried = append(tried, route)
		if route == answers {
			return nil, nil
		}
		return nil, errors.New(route + " doesn't answer")
	}
	server := ControlPlaneServer{Name: "cp-1", PublicIP: "203.0.113.4", PrivateIP: "10.0.0.4", Gateway: "203.0.113.9"}

	answers = "10.0.0.4 through 203.0.113.9"
	_, err := (&Hetzner{}).ConnectToControlPlaneServer(context.Background(), server)
	require.NoError(t, err)
	assert.Equal(t, []string{"203.0.113.4", answers}, tried)

	answers = "nothing"
	_, err = (&Hetzner{}).ConnectToControlPlaneServer(context.Background(), server)
	require.ErrorContains(t, err, "203.0.113.4 doesn't answer")
	require.ErrorContains(t, err, "through 203.0.113.9 doesn't answer")

	_, err = (&Hetzner{}).ConnectToControlPlaneServer(context.Background(), ControlPlaneServer{Name: "cp-1"})
	require.ErrorContains(t, err, "no address")
}

func TestControlPlaneServers(t *testing.T) {
	saved := config.ParsedGeneralConfig
	t.Cleanup(func() { config.ParsedGeneralConfig = saved })
	config.ParsedGeneralConfig = &config.GeneralConfig{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("name") == "demo-nat-gateway" {
			_, _ = fmt.Fprint(w, `{"servers":[{"id":9,"name":"demo-nat-gateway","public_net":{"ipv4":{"ip":"203.0.113.9"}}}]}`)
			return
		}
		assert.Equal(t, controlPlaneLBTargetSelector("demo"), r.URL.Query().Get("label_selector"))
		_, _ = fmt.Fprint(w, `{"servers":[
			{"id":1,"name":"cp-1","status":"running","public_net":{"ipv4":{"ip":"203.0.113.4"}},"private_net":[{"ip":"10.0.0.4"}]},
			{"id":2,"name":"cp-2","status":"off"}]}`)
	}))
	t.Cleanup(server.Close)
	provider := &Hetzner{hcloudClient: hcloud.NewClient(hcloud.WithEndpoint(server.URL), hcloud.WithToken("test"))}

	servers, err := provider.ControlPlaneServers(context.Background(), "demo")
	require.NoError(t, err)
	assert.Equal(t, []ControlPlaneServer{
		{Name: "cp-1", PublicIP: "203.0.113.4", PrivateIP: "10.0.0.4", Gateway: "203.0.113.9", PowerKnown: true},
		{Name: "cp-2", Off: true, PowerKnown: true},
	}, servers)
}
