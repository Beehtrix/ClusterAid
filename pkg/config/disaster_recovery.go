// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// UnmarshalYAML also accepts the flat names an existing cluster's general.yaml may have for the
// bucket settings. Only the blocks are documented and written.
func (c *DisasterRecoveryConfig) UnmarshalYAML(node *yaml.Node) error {
	// Without this method, so decoding doesn't call it again.
	type blocks DisasterRecoveryConfig
	var parsed blocks
	if err := node.Decode(&parsed); err != nil {
		return err
	}

	var flat struct {
		VeleroBucketName        string `yaml:"veleroBackupsBucketName"`
		SealedSecretsBucketName string `yaml:"sealedSecretsBackupsBucketName"`
		SealedSecretsEndpoint   string `yaml:"sealedSecretsBackupsEndpoint"`
		SealedSecretsRegion     string `yaml:"sealedSecretsBackupsRegion"`
	}
	if err := node.Decode(&flat); err != nil {
		return err
	}

	for _, setting := range []struct {
		flatName, value, name string
		field                 *string
	}{
		{"veleroBackupsBucketName", flat.VeleroBucketName, "veleroBackups.bucketName", &parsed.VeleroBackups.BucketName},
		{"sealedSecretsBackupsBucketName", flat.SealedSecretsBucketName, "sealedSecretsBackups.bucketName", &parsed.SealedSecretsBackups.BucketName},
		{"sealedSecretsBackupsEndpoint", flat.SealedSecretsEndpoint, "sealedSecretsBackups.endpoint", &parsed.SealedSecretsBackups.Endpoint},
		{"sealedSecretsBackupsRegion", flat.SealedSecretsRegion, "sealedSecretsBackups.region", &parsed.SealedSecretsBackups.Region},
	} {
		if setting.value == "" {
			continue
		}
		if *setting.field != "" {
			return fmt.Errorf("cloud.disasterRecovery has both %s and %s, which are the same setting: keep only %s",
				setting.flatName, setting.name, setting.name)
		}
		*setting.field = setting.value
	}

	*c = DisasterRecoveryConfig(parsed)
	return nil
}
