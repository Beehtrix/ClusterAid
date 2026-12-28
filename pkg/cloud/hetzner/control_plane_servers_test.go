// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hetznercloud/hcloud-go/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"k8c.io/kubeone/pkg/executor"
	kubeonessh "k8c.io/kubeone/pkg/ssh"

	"github.com/Obmondo/clusteraid/pkg/config"
)

// fakeConnection is an open connection, also to a NAT gateway.
type fakeConnection struct {
	executor.Interface
	tunnels []string
}

func (*fakeConnection) Close() error { return nil }

func (c *fakeConnection) TunnelTo(_ context.Context, _, address string) (net.Conn, error) {
	c.tunnels = append(c.tunnels, address)
	return nil, nil
}

func fakeHostKey(t *testing.T, address string) ssh.PublicKey {
	t.Helper()
	public := make([]byte, ed25519.PublicKeySize)
	copy(public, address)
	key, err := ssh.NewPublicKey(ed25519.PublicKey(public))
	require.NoError(t, err)
	return key
}

func TestConnectToControlPlaneServer(t *testing.T) {
	savedConfig, savedOpen, savedScan, savedScanConn := config.ParsedGeneralConfig, openControlPlaneSSH, scanHostKey, scanHostKeyConn
	t.Cleanup(func() {
		config.ParsedGeneralConfig, openControlPlaneSSH, scanHostKey, scanHostKeyConn = savedConfig, savedOpen, savedScan, savedScanConn
	})
	config.ParsedGeneralConfig = &config.GeneralConfig{Cloud: config.CloudConfig{Hetzner: &config.HetznerConfig{
		SSHKeyPair: config.HetznerSSHKeyPair{SSHKeyPairConfig: config.SSHKeyPairConfig{PrivateKey: "key"}},
	}}}

	const public, private, gateway = "203.0.113.4", "10.0.0.4", "203.0.113.9"
	scanHostKey = func(_ context.Context, address string, _ int) (ssh.PublicKey, error) {
		return fakeHostKey(t, address), nil
	}
	scanHostKeyConn = func(_ net.Conn, address string, _ int) (ssh.PublicKey, error) {
		return fakeHostKey(t, address), nil
	}

	var tried []string
	answers := map[string]bool{}
	gatewayConnection := &fakeConnection{}
	openControlPlaneSSH = func(_ context.Context, opts kubeonessh.Opts) (executor.Interface, error) {
		assert.Equal(t, fakeHostKey(t, opts.Hostname).Marshal(), opts.HostPublicKey, "logs in to no other server")
		route := opts.Hostname
		if opts.Bastion != "" {
			assert.Equal(t, fakeHostKey(t, opts.Bastion).Marshal(), opts.BastionHostPublicKey)
			route += " through " + opts.Bastion
		}
		tried = append(tried, route)
		if !answers[route] {
			return nil, errors.New(route + " doesn't answer")
		}
		return gatewayConnection, nil
	}
	server := ControlPlaneServer{Name: "cp-1", PublicIP: public, PrivateIP: private, Gateway: gateway}

	answers = map[string]bool{public: true}
	connection, err := (&Hetzner{}).ConnectToControlPlaneServer(context.Background(), server)
	require.NoError(t, err)
	assert.Equal(t, ssh.FingerprintSHA256(fakeHostKey(t, public)), connection.Fingerprint)

	tried = nil
	throughGateway := private + " through " + gateway
	answers = map[string]bool{gateway: true, throughGateway: true}
	connection, err = (&Hetzner{}).ConnectToControlPlaneServer(context.Background(), server)
	require.NoError(t, err)
	assert.Equal(t, []string{public, gateway, throughGateway}, tried)
	assert.Equal(t, []string{private + ":22"}, gatewayConnection.tunnels)
	assert.Equal(t, ssh.FingerprintSHA256(fakeHostKey(t, private)), connection.Fingerprint)

	answers = nil
	_, err = (&Hetzner{}).ConnectToControlPlaneServer(context.Background(), server)
	require.ErrorContains(t, err, public+" doesn't answer")
	require.ErrorContains(t, err, "the NAT gateway: "+gateway+" doesn't answer")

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
