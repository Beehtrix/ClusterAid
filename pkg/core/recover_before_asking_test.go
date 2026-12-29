// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

// A cluster without backup settings stops before recover asks for keys and secrets, unless something
// else can still be recovered.
func TestCheckBeforeAsking(t *testing.T) {
	const noSettings = "has no backup settings in general.yaml (cloud.disasterRecovery)"
	for name, test := range map[string]struct {
		provider, kind string
		yes, backups   bool
		noTerminal     bool
		refuses, warns bool
	}{
		"the whole cluster":               {provider: constants.CloudProviderHetzner, kind: "disaster-recovery", refuses: true},
		"--yes":                           {provider: constants.CloudProviderHetzner, yes: true, refuses: true},
		"no terminal":                     {provider: constants.CloudProviderHetzner, noTerminal: true, refuses: true},
		"not said yet":                    {provider: constants.CloudProviderHetzner, warns: true},
		"databases only":                  {provider: constants.CloudProviderHetzner, kind: "restore-in-place"},
		"the control plane":               {provider: constants.CloudProviderHetzner, kind: "control-plane"},
		"with backups":                    {provider: constants.CloudProviderHetzner, backups: true},
		"the whole cluster, with backups": {provider: constants.CloudProviderHetzner, kind: "disaster-recovery", backups: true},
	} {
		t.Run(name, func(t *testing.T) {
			setUpRecoverTest(t, test.provider)
			config.ParsedGeneralConfig.Cluster.Name = "demo"
			config.ParsedGeneralConfig.Cloud.DisasterRecovery = nil
			if test.backups {
				config.ParsedGeneralConfig.Cloud.DisasterRecovery = &config.DisasterRecoveryConfig{}
			}
			stdinIsTerminal = func() bool { return !test.noTerminal }

			refusal, warning := CheckBeforeAsking(test.kind, test.yes)
			assert.Equal(t, test.refuses, refusal != "", refusal)
			assert.Equal(t, test.warns, warning != "", warning)
			if test.refuses {
				assert.Contains(t, refusal, "demo "+noSettings)
				assert.Contains(t, refusal, "Nothing was changed")
			}
			if test.warns {
				assert.Contains(t, warning, "demo "+noSettings)
				assert.Contains(t, warning, "control plane")
			}
		})
	}
}
