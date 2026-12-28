// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const (
	flatDisasterRecovery = `
veleroBackupsBucketName: demo-velero
sealedSecretsBackupsBucketName: demo-sealed-secrets
sealedSecretsBackupsEndpoint: http://127.0.0.1:19000
sealedSecretsBackupsRegion: eu-1
databaseBackups:
  bucketName: demo-backups
`
	blockDisasterRecovery = `
veleroBackups:
  bucketName: demo-velero
sealedSecretsBackups:
  bucketName: demo-sealed-secrets
  endpoint: http://127.0.0.1:19000
  region: eu-1
databaseBackups:
  bucketName: demo-backups
`
)

func TestDisasterRecoveryReadsBothLayouts(t *testing.T) {
	want := DisasterRecoveryConfig{
		VeleroBackups: VeleroBackupsConfig{BucketName: "demo-velero"},
		SealedSecretsBackups: SealedSecretsBackupsConfig{
			BucketName: "demo-sealed-secrets", Endpoint: "http://127.0.0.1:19000", Region: "eu-1",
		},
		DatabaseBackups: &DatabaseBackupsConfig{BucketName: "demo-backups"},
	}
	for name, text := range map[string]string{"flat": flatDisasterRecovery, "blocks": blockDisasterRecovery} {
		t.Run(name, func(t *testing.T) {
			var got DisasterRecoveryConfig
			require.NoError(t, yaml.Unmarshal([]byte(text), &got))
			assert.Equal(t, want, got)

			require.NoError(t, yaml.Unmarshal([]byte(text), &got), "the config can be read again into the same struct")
			assert.Equal(t, want, got)
		})
	}
}

func TestDisasterRecoveryRefusesASettingInBothLayouts(t *testing.T) {
	for flat, block := range map[string][2]string{
		"veleroBackupsBucketName":        {"veleroBackups", "bucketName"},
		"sealedSecretsBackupsBucketName": {"sealedSecretsBackups", "bucketName"},
		"sealedSecretsBackupsEndpoint":   {"sealedSecretsBackups", "endpoint"},
		"sealedSecretsBackupsRegion":     {"sealedSecretsBackups", "region"},
	} {
		t.Run(flat, func(t *testing.T) {
			text := flat + ": demo\n" + block[0] + ":\n  " + block[1] + ": demo\n"

			err := yaml.Unmarshal([]byte(text), &DisasterRecoveryConfig{})
			require.ErrorContains(t, err, flat+" and "+block[0]+"."+block[1])
		})
	}
}

func TestDisasterRecoveryWithoutBuckets(t *testing.T) {
	for _, text := range []string{
		"{}",
		"veleroBackups:\nsealedSecretsBackups:\n",
		"veleroBackups: {}\nsealedSecretsBackups: {}\n",
		"veleroBackupsBucketName:\nsealedSecretsBackupsBucketName: \"\"\n",
	} {
		var got DisasterRecoveryConfig
		require.NoError(t, yaml.Unmarshal([]byte(text), &got), text)
		assert.Equal(t, DisasterRecoveryConfig{}, got, text)
	}
}
