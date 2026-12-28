// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// useCluster parses nothing: it sets the parsed general.yaml. Mutates globals — sequential only.
func useCluster(t *testing.T, provider string, general config.GeneralConfig) {
	t.Helper()
	origGeneral, origSecrets, origProvider := config.ParsedGeneralConfig, config.ParsedSecretsConfig, globals.CloudProviderName
	origDirectory, origNever := globals.ConfigsDirectory, NeverMakeUpSecrets
	t.Cleanup(func() {
		config.ParsedGeneralConfig, config.ParsedSecretsConfig, globals.CloudProviderName = origGeneral, origSecrets, origProvider
		globals.ConfigsDirectory, NeverMakeUpSecrets = origDirectory, origNever
	})
	general.Cluster.Name = "demo"
	config.ParsedGeneralConfig, config.ParsedSecretsConfig = &general, &config.SecretsConfig{}
	globals.CloudProviderName, globals.ConfigsDirectory = provider, t.TempDir()
}

func managedVPN() config.GeneralConfig {
	return config.GeneralConfig{
		Cluster: config.ClusterConfig{Type: constants.ClusterTypeVPN, Keycloak: &config.KeycloakConfig{Mode: constants.KeycloakModeManaged}},
		Cloud:   config.CloudConfig{Hetzner: &config.HetznerConfig{Mode: constants.HetznerModeHCloud}},
	}
}

func TestNeededSecrets(t *testing.T) {
	bothBuckets := &config.DisasterRecoveryConfig{
		SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "keys"}, DatabaseBackups: &config.DatabaseBackupsConfig{},
	}
	external := managedVPN()
	external.Cluster.Keycloak.Mode = constants.KeycloakModeExternal

	for name, test := range map[string]struct {
		provider string
		general  config.GeneralConfig
		want     []string
		madeUp   []string
	}{
		"local": {provider: constants.CloudProviderLocal},
		"aws": {
			provider: constants.CloudProviderAWS,
			general:  config.GeneralConfig{Cloud: config.CloudConfig{DisasterRecovery: &config.DisasterRecoveryConfig{SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "keys"}}}},
		},
		"azure with a Cloudflare token": {
			provider: constants.CloudProviderAzure,
			general:  config.GeneralConfig{Cluster: config.ClusterConfig{ACMEDNS01: &config.ACMEDNS01Config{}}},
			want:     []string{"azure.clientID", "azure.clientSecret", "acme.cloudflareApiToken"},
		},
		"bare metal with both buckets": {
			provider: constants.CloudProviderHetzner,
			general: config.GeneralConfig{Cloud: config.CloudConfig{
				Hetzner: &config.HetznerConfig{Mode: constants.HetznerModeBareMetal}, DisasterRecovery: bothBuckets,
			}},
			want: []string{
				"hetzner.apiToken", "hetzner.robot.user", "hetzner.robot.password",
				"disasterRecovery.sealedSecretsBackups.accessKeyID", "disasterRecovery.sealedSecretsBackups.secretAccessKey",
				"disasterRecovery.databaseBackups.accessKeyID", "disasterRecovery.databaseBackups.secretAccessKey",
			},
		},
		"managed Keycloak": {
			provider: constants.CloudProviderHetzner,
			general:  managedVPN(),
			want: []string{
				"hetzner.apiToken", "keycloak.adminPassword", "keycloak.netBirdBackendClientSecret",
				"netbird.datastoreEncryptionKey", "netbird.relayPassword", "netbird.turnPassword", "netbird.apiKey",
			},
			madeUp: []string{
				"keycloak.adminPassword", "keycloak.netBirdBackendClientSecret",
				"netbird.datastoreEncryptionKey", "netbird.relayPassword", "netbird.turnPassword",
			},
		},
		"another Keycloak": {
			provider: constants.CloudProviderHetzner,
			general:  external,
			want: []string{
				"hetzner.apiToken", "keycloak.netBirdBackendClientSecret",
				"netbird.datastoreEncryptionKey", "netbird.relayPassword", "netbird.turnPassword", "netbird.apiKey",
			},
			madeUp: []string{"netbird.datastoreEncryptionKey", "netbird.relayPassword", "netbird.turnPassword"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			useCluster(t, test.provider, test.general)

			var fields, madeUp []string
			var secrets config.SecretsConfig
			for _, secret := range NeededSecrets() {
				fields = append(fields, secret.Field)
				if secret.MadeUp {
					madeUp = append(madeUp, secret.Field)
				}
				*secret.In(&secrets) = secret.Field
			}
			assert.Equal(t, test.want, fields)
			assert.Equal(t, test.madeUp, madeUp)
			for _, secret := range NeededSecrets() {
				assert.Equal(t, secret.Field, *secret.In(&secrets), "each has its own place")
			}
		})
	}
}

func TestReadSecretsFile(t *testing.T) {
	useCluster(t, constants.CloudProviderHetzner, managedVPN())
	const complete = `# mine
hetzner: {apiToken: made-up-token}
keycloak: {adminPassword: made-up-a, netBirdBackendClientSecret: made-up-b}
netbird: {datastoreEncryptionKey: made-up-c, relayPassword: made-up-d, turnPassword: made-up-e}
`
	read := func(contents string) ([]byte, error) {
		file := filepath.Join(t.TempDir(), "copy.yaml")
		require.NoError(t, os.WriteFile(file, []byte(contents), 0o600))
		return ReadSecretsFile(file)
	}

	contents, err := read(complete)
	require.NoError(t, err)
	assert.Equal(t, complete, string(contents), "as it was, comments too")

	for name, test := range map[string]struct{ contents, want string }{
		"not YAML":               {"hetzner: {apiToken: made-up-token", "it isn't a YAML file"},
		"a private key":          {"-----BEGIN made-up-token-----\nmade-up-token", "it isn't a YAML file"},
		"another kind of file":   {"cluster: {name: made-up-token}", "it isn't a secrets.yaml"},
		"a section that's wrong": {"hetzner: made-up-token", "it doesn't read as a secrets.yaml"},
		"another cluster's":      {"hetzner: {apiToken: made-up-token}\nnetbird: {relayPassword: x}", "it has no keycloak.adminPassword, keycloak.netBirdBackendClientSecret, netbird.datastoreEncryptionKey, netbird.turnPassword, which demo needs"},
		"empty":                  {"", "it has no hetzner.apiToken"},
	} {
		_, err := read(test.contents)
		require.ErrorContains(t, err, test.want, name)
		assert.NotContains(t, err.Error(), "made-up", name)
	}

	_, err = ReadSecretsFile(t.TempDir())
	require.ErrorContains(t, err, "it isn't a file")
}

const madeUp = "a value"

func TestNeverMakeUpSecrets(t *testing.T) {
	useCluster(t, constants.CloudProviderHetzner, managedVPN())
	config.ParsedSecretsConfig.NetBird = &config.NetBirdCredentials{DatastoreEncryptionKey: madeUp, TurnPassword: madeUp}
	config.ParsedSecretsConfig.Hetzner = &config.HetznerCredentials{APIToken: "made-up"}
	const contents = "netbird: {datastoreEncryptionKey: made-up, turnPassword: made-up}\n"
	require.NoError(t, os.WriteFile(globals.SecretsConfigFilePath(), []byte(contents), 0o600))
	NeverMakeUpSecrets = true

	err := FillMissingSecrets(context.Background())
	require.ErrorContains(t, err, "has no keycloak.adminPassword, keycloak.netBirdBackendClientSecret, netbird.relayPassword.")
	assert.Nil(t, config.ParsedSecretsConfig.Keycloak)
	after, err := os.ReadFile(globals.SecretsConfigFilePath())
	require.NoError(t, err)
	assert.Equal(t, contents, string(after))

	config.ParsedSecretsConfig.Keycloak = &config.KeycloakCredentials{AdminPassword: madeUp, NetBirdBackendClientSecret: madeUp}
	config.ParsedSecretsConfig.NetBird.RelayPassword = madeUp
	require.NoError(t, FillMissingSecrets(context.Background()))
}
