// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils/hostkey"
)

func startSSHServer(t *testing.T) (port int, key ssh.PublicKey) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(private)
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	serverConfig := &ssh.ServerConfig{NoClientAuth: true}
	serverConfig.AddHostKey(signer)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { _, _, _, _ = ssh.NewServerConn(conn, serverConfig) }()
		}
	}()
	tcp, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	return tcp.Port, signer.PublicKey()
}

func TestCheckBareMetalHostKeys(t *testing.T) {
	saved := config.ParsedGeneralConfig
	t.Cleanup(func() { config.ParsedGeneralConfig = saved })
	config.ParsedGeneralConfig = &config.GeneralConfig{Cloud: config.CloudConfig{BareMetal: &config.BareMetalConfig{}}}

	address := "127.0.0.1"
	knownPort, knownKey := startSSHServer(t)
	firstPort, firstKey := startSSHServer(t)
	secondPort, secondKey := startSSHServer(t)
	host := func(port int, knownHosts ...string) *config.BareMetalHost {
		return &config.BareMetalHost{
			PublicAddress: &address,
			SSH:           &config.BareMetalSSHConfig{Port: uint(port), KnownHosts: knownHosts},
		}
	}
	known := host(knownPort, hostkey.Line(address, knownPort, knownKey))

	require.NoError(t, checkBareMetalHostKeys(context.Background(), []*config.BareMetalHost{known}))

	err := checkBareMetalHostKeys(context.Background(), []*config.BareMetalHost{host(firstPort), known, host(secondPort)})
	require.ErrorContains(t, err, hostkey.Line(address, firstPort, firstKey))
	assert.ErrorContains(t, err, hostkey.Line(address, secondPort, secondKey), "every unknown server at once")
	assert.NotContains(t, err.Error(), ssh.FingerprintSHA256(knownKey))
}

func TestValidateServerKnownHosts(t *testing.T) {
	broken := &config.BareMetalSSHConfig{KnownHosts: []string{"not a line"}}
	for name, cloud := range map[string]config.CloudConfig{
		"bare metal":        {BareMetal: &config.BareMetalConfig{SSH: *broken}},
		"a bare metal host": {BareMetal: &config.BareMetalConfig{ControlPlane: config.BareMetalControlPlane{Hosts: []*config.BareMetalHost{{SSH: broken}}}}},
		"BYOH":              {BYOH: &config.BYOHConfig{SSH: *broken}},
		"a BYOH worker":     {BYOH: &config.BYOHConfig{NodeGroups: []config.BYOHNodeGroup{{Hosts: []*config.BYOHHost{{}, {SSH: broken}}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.ErrorContains(t, validateServerKnownHosts(context.Background(), cloud), "ssh.knownHosts entry 0")
		})
	}
	assert.NoError(t, validateServerKnownHosts(context.Background(), config.CloudConfig{}))
}
