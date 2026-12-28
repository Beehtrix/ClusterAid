// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"context"
	"crypto/ed25519"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils/hostkey"
)

func testHostKey(t *testing.T, seed byte) ssh.PublicKey {
	t.Helper()
	public := make([]byte, ed25519.PublicKeySize)
	public[0] = seed
	key, err := ssh.NewPublicKey(ed25519.PublicKey(public))
	require.NoError(t, err)
	return key
}

func TestAddServerKnownHosts(t *testing.T) {
	saved := scanHostKey
	t.Cleanup(func() { scanHostKey = saved })
	var scanned []string
	scanHostKey = func(_ context.Context, address string, port int) (ssh.PublicKey, error) {
		assert.Equal(t, 2222, port)
		scanned = append(scanned, address)
		if address == "10.0.0.3" {
			return nil, errors.New("no answer")
		}
		return testHostKey(t, 1), nil
	}

	resumed := hostkey.Line("10.0.0.1", 2222, testHostKey(t, 9))
	cfg := &PromptedConfig{
		BareMetalSSHPort:           "2222",
		BareMetalControlPlaneHosts: []string{"10.0.0.1"},
		BareMetalWorkerHosts:       []string{"10.0.0.2", "10.0.0.3"},
		BareMetalKnownHosts:        []string{resumed},
	}
	addServerKnownHosts(cfg)

	assert.Equal(t, []string{"10.0.0.2", "10.0.0.3"}, scanned, "a known key stays: only the operator may replace it")
	assert.Equal(t, []string{resumed, hostkey.Line("10.0.0.2", 2222, testHostKey(t, 1))}, cfg.BareMetalKnownHosts)
}

func TestResumeKeepsServerKnownHosts(t *testing.T) {
	cfg := &PromptedConfig{}
	applyBYOHConfigToPromptedConfig(cfg, &config.BYOHConfig{SSH: config.BareMetalSSHConfig{KnownHosts: []string{"a line"}}})
	assert.Equal(t, []string{"a line"}, cfg.BareMetalKnownHosts)
}
