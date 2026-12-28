// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
)

// Whatever the operator has to type is asked for, and lands in secrets. Mutates globals — sequential only.
func TestLoginAndBucketGroups(t *testing.T) {
	origGeneral, origProvider := config.ParsedGeneralConfig, globals.CloudProviderName
	t.Cleanup(func() { config.ParsedGeneralConfig, globals.CloudProviderName = origGeneral, origProvider })
	buckets := &config.DisasterRecoveryConfig{
		SealedSecretsBackups: config.SealedSecretsBackupsConfig{BucketName: "demo-keys"}, DatabaseBackups: &config.DatabaseBackupsConfig{},
	}
	databases := &config.DisasterRecoveryConfig{DatabaseBackups: &config.DatabaseBackupsConfig{}}

	for name, test := range map[string]struct {
		provider string
		cloud    config.CloudConfig
		groups   int
	}{
		"local":      {provider: constants.CloudProviderLocal},
		"hcloud":     {constants.CloudProviderHetzner, config.CloudConfig{Hetzner: &config.HetznerConfig{Mode: constants.HetznerModeHCloud}}, 1},
		"bare metal": {constants.CloudProviderHetzner, config.CloudConfig{Hetzner: &config.HetznerConfig{Mode: constants.HetznerModeBareMetal}, DisasterRecovery: buckets}, 4},
		"azure":      {constants.CloudProviderAzure, config.CloudConfig{DisasterRecovery: databases}, 2},
		"aws":        {constants.CloudProviderAWS, config.CloudConfig{DisasterRecovery: buckets}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			config.ParsedGeneralConfig, globals.CloudProviderName = &config.GeneralConfig{Cloud: test.cloud}, test.provider

			typed := &config.SecretsConfig{AWS: &config.AWSCredentials{Profile: "demo", AWSAccessKeyID: "made-up"}}
			for _, secret := range parser.NeededSecrets() {
				*secret.In(typed) = "typed " + secret.Field
			}
			cfg := loginFrom(typed)
			sealedSecrets, databases := s3KeysFrom(typed)
			assert.Len(t, loginAndBucketGroups(cfg, true, sealedSecrets, databases), test.groups)

			var secrets config.SecretsConfig
			putLogin(cfg, &secrets)
			putS3Keys(&secrets, sealedSecrets, databases)
			for _, secret := range parser.NeededSecrets() {
				assert.Equal(t, "typed "+secret.Field, *secret.In(&secrets))
			}
			if test.provider == constants.CloudProviderAWS {
				assert.Equal(t, typed.AWS, secrets.AWS)
			}
		})
	}
}
