// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"path"
	"path/filepath"
	"testing"

	sealedSecretsV1Aplha1 "github.com/bitnami-labs/sealed-secrets/pkg/apis/sealedsecrets/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coreV1 "k8s.io/api/core/v1"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/util/keyutil"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/templates"
)

// TestSealedSecretsHoldWhatRecoverReadsBack seals the real templates, and finds in them every value
// that recover reads back, as it was. Mutates globals — sequential only.
func TestSealedSecretsHoldWhatRecoverReadsBack(t *testing.T) {
	origGeneral, origSecrets := config.ParsedGeneralConfig, config.ParsedSecretsConfig
	origProvider, origKubeconfig := globals.CloudProviderName, constants.OutputPathMainClusterKubeconfig
	t.Cleanup(func() {
		config.ParsedGeneralConfig, config.ParsedSecretsConfig = origGeneral, origSecrets
		globals.CloudProviderName, constants.OutputPathMainClusterKubeconfig = origProvider, origKubeconfig
	})
	constants.OutputPathMainClusterKubeconfig = filepath.Join(t.TempDir(), "none")
	globals.CloudProviderName = constants.CloudProviderHetzner

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	pem, err := keyutil.MarshalPrivateKeyToPEM(key)
	require.NoError(t, err)
	backup, err := json.Marshal(coreV1.Secret{
		TypeMeta: metaV1.TypeMeta{APIVersion: "v1", Kind: "Secret"},
		Data:     map[string][]byte{coreV1.TLSPrivateKeyKey: pem},
	})
	require.NoError(t, err)

	for _, mode := range []string{constants.KeycloakModeManaged, constants.KeycloakModeExternal} {
		t.Run(mode, func(t *testing.T) {
			config.ParsedGeneralConfig = &config.GeneralConfig{
				Cluster: config.ClusterConfig{
					Name: "demo", Type: constants.ClusterTypeVPN,
					Keycloak:  &config.KeycloakConfig{Mode: mode, DNS: "keycloak.example.com", Realm: "demo"},
					NetBird:   &config.NetBirdConfig{DNS: "netbird.example.com", StunDNS: "stun.example.com", TurnDNS: "turn.example.com", TurnUser: "demo"},
					ACMEDNS01: &config.ACMEDNS01Config{},
				},
				Cloud: config.CloudConfig{Hetzner: &config.HetznerConfig{Mode: constants.HetznerModeHCloud}},
			}
			secrets := &config.SecretsConfig{Hetzner: &config.HetznerCredentials{APIToken: "made-up-token"}}
			config.ParsedSecretsConfig = secrets

			var sealed []parser.NeededSecret
			for _, secret := range parser.NeededSecrets() {
				if secret.SealedIn == "" {
					continue
				}
				sealed = append(sealed, secret)
				// The shape of a generated key: base64, with its padding.
				*secret.In(secrets) = "made+up/" + secret.Field + "=="
			}
			wanted := 6
			if mode == constants.KeycloakModeManaged {
				wanted = 7
			}
			require.Len(t, sealed, wanted)

			values := getTemplateValues(context.Background())
			names := getEmbeddedSecretTemplateNames()
			for _, secret := range sealed {
				template := path.Join("sealed-secrets", secret.SealedIn+".yaml.tmpl")
				require.Contains(t, names, template, secret.Field)
				rendered := templates.ParseAndExecuteTemplate(context.Background(), &KubeaidConfigFileTemplates, path.Join("templates", template), values)
				var plain coreV1.Secret
				require.NoError(t, yaml.Unmarshal(rendered, &plain))
				manifest, err := sealedSecretsV1Aplha1.NewSealedSecret(scheme.Codecs, &key.PublicKey, &plain)
				require.NoError(t, err)

				opened, closed, err := kubernetes.OpenSealedSecrets(
					[]sealedSecretsV1Aplha1.SealedSecret{*manifest}, []kubernetes.SealedSecretsKeyBackup{{Content: backup}})
				require.NoError(t, err)
				require.Empty(t, closed)
				require.Equal(t, secret.SealedIn, opened[0].Namespace+"/"+opened[0].Name)
				assert.Equal(t, *secret.In(secrets), string(opened[0].Data[secret.Key]), secret.Field)
			}
		})
	}
}
