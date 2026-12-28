// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"context"
	"encoding/base64"
	"os"
	"slices"
	"testing"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// demoSecrets has NetBird's passwords, but not its encryption key or managed Keycloak's values.
const demoSecrets = "# From the password store.\n" +
	"netbird:\n" +
	"  relayPassword: demo-relay-password # kept as it is\n" +
	"  turnPassword: demo-turn-password\n"

// useGeneratedSecrets sets up a VPN cluster with managed Keycloak and this secrets.yaml, on a
// terminal where nothing is asked. It returns secrets.yaml's path.
func useGeneratedSecrets(t *testing.T, secrets string) string {
	t.Helper()
	savedGeneral, savedSecrets, savedDir := config.ParsedGeneralConfig, config.ParsedSecretsConfig, globals.ConfigsDirectory
	savedAsk, savedTerminal, savedAskFor := AskForGeneratedSecrets, stdinIsTerminal, askForSecret
	t.Cleanup(func() {
		config.ParsedGeneralConfig, config.ParsedSecretsConfig, globals.ConfigsDirectory = savedGeneral, savedSecrets, savedDir
		AskForGeneratedSecrets, stdinIsTerminal, askForSecret = savedAsk, savedTerminal, savedAskFor
	})

	config.ParsedGeneralConfig = &config.GeneralConfig{Cluster: config.ClusterConfig{
		Type: constants.ClusterTypeVPN, Keycloak: &config.KeycloakConfig{Mode: constants.KeycloakModeManaged},
	}}
	config.ParsedSecretsConfig = &config.SecretsConfig{}
	globals.ConfigsDirectory = t.TempDir()
	stdinIsTerminal = func() bool { return true }
	askForSecret = func(secret generatedSecret) (string, error) {
		t.Fatalf("asked for %s", secret.field())
		return "", nil
	}

	path := globals.SecretsConfigFilePath()
	require.NoError(t, os.WriteFile(path, []byte(secrets), 0o600))
	return path
}

// Recover asks for each value bootstrap generated that secrets.yaml lacks, and makes one up only
// when the operator has no copy.
func TestRecoverAsksForGeneratedSecrets(t *testing.T) {
	missing := []string{"netbird.datastoreEncryptionKey", "keycloak.adminPassword", "keycloak.netBirdBackendClientSecret"}
	tests := []struct {
		name      string
		terminal  bool
		answer    func(generatedSecret) (string, error)
		wantAsked []string
		wantErr   []string
		// check gets what secrets.yaml holds after the run; nil means it's unchanged.
		check func(t *testing.T, saved *config.SecretsConfig)
	}{
		{
			name: "pasted", terminal: true, wantAsked: missing,
			answer: func(secret generatedSecret) (string, error) { return "demo-" + secret.key, nil },
			check: func(t *testing.T, saved *config.SecretsConfig) {
				assert.Equal(t, "demo-datastoreEncryptionKey", saved.NetBird.DatastoreEncryptionKey)
				assert.Equal(t, "demo-adminPassword", saved.Keycloak.AdminPassword)
				assert.Equal(t, "demo-netBirdBackendClientSecret", saved.Keycloak.NetBirdBackendClientSecret)
			},
		},
		{
			name: "no copy, so a new one", terminal: true, wantAsked: missing,
			answer: func(generatedSecret) (string, error) { return "", nil },
			check: func(t *testing.T, saved *config.SecretsConfig) {
				key, err := base64.StdEncoding.DecodeString(saved.NetBird.DatastoreEncryptionKey)
				require.NoError(t, err)
				assert.Len(t, key, 32)
				assert.NotEmpty(t, saved.Keycloak.AdminPassword)
				assert.NotEmpty(t, saved.Keycloak.NetBirdBackendClientSecret)
			},
		},
		{
			name: "cancelled", terminal: true, wantAsked: missing[:1],
			answer:  func(generatedSecret) (string, error) { return "", huh.ErrUserAborted },
			wantErr: []string{huh.ErrUserAborted.Error()},
		},
		{
			name: "no terminal",
			wantErr: []string{
				"secrets.yaml has no netbird.datastoreEncryptionKey, keycloak.adminPassword, keycloak.netBirdBackendClientSecret.",
				"Nothing was changed",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := useGeneratedSecrets(t, demoSecrets)
			AskForGeneratedSecrets = true
			stdinIsTerminal = func() bool { return tc.terminal }
			var asked []string
			askForSecret = func(secret generatedSecret) (string, error) {
				asked = append(asked, secret.field())
				return tc.answer(secret)
			}

			err := FillMissingSecrets(context.Background())

			for _, want := range tc.wantErr {
				require.ErrorContains(t, err, want)
			}
			assert.Equal(t, tc.wantAsked, asked)
			saved, readErr := os.ReadFile(path)
			require.NoError(t, readErr)
			if tc.check == nil {
				assert.Equal(t, demoSecrets, string(saved), "secrets.yaml is unchanged")
				return
			}
			require.NoError(t, err)
			assert.Contains(t, string(saved), "# From the password store.")
			assert.Contains(t, string(saved), "relayPassword: demo-relay-password # kept as it is")
			assert.Equal(t, "demo-turn-password", config.ParsedSecretsConfig.NetBird.TurnPassword)
			tc.check(t, config.ParsedSecretsConfig)
		})
	}
}

// Bootstrap and the other commands make up what's missing, and ask nothing. Each value they make up
// has a question in recover.
func TestBootstrapStillMakesUpGeneratedSecrets(t *testing.T) {
	path := useGeneratedSecrets(t, "")
	AskForGeneratedSecrets = false

	require.NoError(t, FillMissingSecrets(context.Background()))

	key, err := base64.StdEncoding.DecodeString(config.ParsedSecretsConfig.NetBird.DatastoreEncryptionKey)
	require.NoError(t, err)
	assert.Len(t, key, 32)

	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	saved := map[string]map[string]string{}
	require.NoError(t, yaml.Unmarshal(raw, &saved))
	var made, asked []string
	for section, values := range saved {
		for key, value := range values {
			assert.NotEmpty(t, value, section+"."+key)
			made = append(made, section+"."+key)
		}
	}
	for _, secret := range slices.Concat(netBirdGeneratedSecrets, managedKeycloakGeneratedSecrets) {
		asked = append(asked, secret.field())
	}
	assert.ElementsMatch(t, made, asked)
}

func TestMissingSecretQuestion(t *testing.T) {
	makeNew := false
	question := missingSecretQuestion(netBirdGeneratedSecrets[0], &makeNew)
	question.Focus()
	view := question.View()
	t.Log("\n" + view)

	for _, want := range []string{
		"secrets.yaml has no netbird.datastoreEncryptionKey", "Bootstrap generated it.", "a new one can't decrypt it",
		"> Paste it from your copy", "I don't have it: make a new one",
	} {
		assert.Contains(t, view, want)
	}
}
