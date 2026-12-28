// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// Where a copy would share something with the live cluster, the drill says what, before it asks anything.
func TestDrillProviderRefusal(t *testing.T) {
	testCases := []struct {
		name, provider string
		cloud          config.CloudConfig
		want           []string
	}{
		{"AWS", constants.CloudProviderAWS, config.CloudConfig{AWS: &config.AWSConfig{}}, []string{"same IAM role", "write to"}},
		{"EKS", constants.CloudProviderAWS, config.CloudConfig{AWS: &config.AWSConfig{EKS: true}}, []string{"same IAM role", "write to"}},
		{"Azure", constants.CloudProviderAzure, config.CloudConfig{Azure: &config.AzureConfig{}}, []string{"role assignment", "take it away"}},
		{"AKS", constants.CloudProviderAzure, config.CloudConfig{Azure: &config.AzureConfig{AKS: true}}, []string{"no backups"}},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
			globals.CloudProviderName = testCase.provider
			testCase.cloud.DisasterRecovery = config.ParsedGeneralConfig.Cloud.DisasterRecovery
			config.ParsedGeneralConfig.Cloud = testCase.cloud

			refusal := drillRefusal()
			for _, want := range append(testCase.want, config.ParsedGeneralConfig.Cluster.Name, "Nothing was created.") {
				assert.Contains(t, refusal, want)
			}
		})
	}

	setUpDatabaseRecoverTest(t, constants.OldestDatabaseRecoveryKubeAidVersion)
	assert.Empty(t, drillProviderRefusal(), "Hetzner cloud")
}
