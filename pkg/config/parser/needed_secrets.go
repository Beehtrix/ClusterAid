// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/randval"
)

// NeededSecret is a value this cluster needs in secrets.yaml.
type NeededSecret struct {
	// Field is where secrets.yaml has it, like netbird.relayPassword.
	Field string

	// Name is what to call it, together with others like it.
	Name string

	// SealedIn is the namespace/name of the SealedSecret in kubeaid-config that holds the same value
	// under Key. Empty when only the operator has it.
	SealedIn, Key string

	// MadeUp is set when bootstrap generated it.
	MadeUp bool

	// OnlyIfSealed is set when a cluster may do without it.
	OnlyIfSealed bool

	// IfNew says what a new value means for the restored cluster.
	IfNew string

	// MakeNew makes a new value. It's nil when only the old one works.
	MakeNew func() (string, error)

	value func(*config.SecretsConfig) *string
}

// In is the value's place in secrets. It adds the section the value is in, if there's none.
func (n NeededSecret) In(secrets *config.SecretsConfig) *string { return n.value(secrets) }

// section is the section of secrets.yaml at in, added if there's none.
func section[Section any](in **Section) *Section {
	if *in == nil {
		*in = new(Section)
	}
	return *in
}

// NeededSecrets are the values that the cluster in the parsed general.yaml needs. AWS's login isn't
// one: without it in secrets.yaml, the AWS SDK's own is used.
func NeededSecrets() []NeededSecret {
	return slices.Concat(cloudSecrets(), bucketSecrets(), sealedSecrets())
}

func cloudSecrets() []NeededSecret {
	if globals.CloudProviderName == constants.CloudProviderAzure {
		return []NeededSecret{
			{Field: "azure.clientID", value: func(s *config.SecretsConfig) *string { return &section(&s.Azure).ClientID }},
			{Field: "azure.clientSecret", value: func(s *config.SecretsConfig) *string { return &section(&s.Azure).ClientSecret }},
		}
	}
	if globals.CloudProviderName != constants.CloudProviderHetzner {
		return nil
	}

	needed := []NeededSecret{
		{Field: "hetzner.apiToken", value: func(s *config.SecretsConfig) *string { return &section(&s.Hetzner).APIToken }},
	}
	if !config.UsingHetznerBareMetal() {
		return needed
	}
	robot := func(s *config.SecretsConfig) *config.HetznerRobotCredentials {
		return section(&section(&s.Hetzner).Robot)
	}
	return append(needed,
		NeededSecret{Field: "hetzner.robot.user", value: func(s *config.SecretsConfig) *string { return &robot(s).User }},
		NeededSecret{Field: "hetzner.robot.password", value: func(s *config.SecretsConfig) *string { return &robot(s).Password }})
}

// SealedSecretsBucketNeedsKeys reports whether the sealed-secrets key backups are read with keys of
// their own. In AWS's and Azure's own stores, the cloud login reads them.
func SealedSecretsBucketNeedsKeys() bool {
	recovery := config.ParsedGeneralConfig.Cloud.DisasterRecovery
	if recovery == nil || recovery.SealedSecretsBackups.BucketName == "" {
		return false
	}
	if globals.CloudProviderName == constants.CloudProviderAWS {
		return recovery.SealedSecretsBackups.Endpoint != ""
	}
	return globals.CloudProviderName != constants.CloudProviderAzure
}

// DatabaseBucketNeedsKeys reports whether the cluster backs its databases up to a bucket.
func DatabaseBucketNeedsKeys() bool {
	recovery := config.ParsedGeneralConfig.Cloud.DisasterRecovery
	return recovery != nil && recovery.DatabaseBackups != nil
}

func bucketSecrets() []NeededSecret {
	keys := func(field string, in func(*config.SecretsConfig) *config.S3Credentials) []NeededSecret {
		return []NeededSecret{
			{Field: field + ".accessKeyID", value: func(s *config.SecretsConfig) *string { return &in(s).AccessKeyID }},
			{Field: field + ".secretAccessKey", value: func(s *config.SecretsConfig) *string { return &in(s).SecretAccessKey }},
		}
	}

	var needed []NeededSecret
	if SealedSecretsBucketNeedsKeys() {
		needed = keys("disasterRecovery.sealedSecretsBackups", func(s *config.SecretsConfig) *config.S3Credentials {
			return section(&section(&s.DisasterRecovery).SealedSecretsBackups)
		})
	}
	if DatabaseBucketNeedsKeys() {
		needed = append(needed, keys("disasterRecovery.databaseBackups", func(s *config.SecretsConfig) *config.S3Credentials {
			return section(&section(&s.DisasterRecovery).DatabaseBackups)
		})...)
	}
	return needed
}

// sealedSecrets are the values ClusterAid also seals into kubeaid-config, each as it is.
func sealedSecrets() []NeededSecret {
	const (
		netBird     = constants.NamespaceNetBird + "/" + constants.SecretNameNetBird
		netBirdKeys = "NetBird's keys"
	)

	var needed []NeededSecret
	if config.ManagedKeycloakEnabled() {
		needed = append(needed, NeededSecret{
			Field: "keycloak.adminPassword", Name: "Keycloak's admin password", MadeUp: true,
			SealedIn: constants.NamespaceKeycloak + "/" + constants.SecretNameKeycloakAdmin, Key: "KEYCLOAK_PASSWORD",
			IfNew: "The restored Keycloak keeps the old one, so ClusterAid couldn't log in with a new one.",
			value: func(s *config.SecretsConfig) *string { return &section(&s.Keycloak).AdminPassword },
		})
	}
	if config.VPNClusterEnabled() {
		needed = append(needed, NeededSecret{
			// Only a managed Keycloak's is made up. Another Keycloak gave its own.
			Field: "keycloak.netBirdBackendClientSecret", Name: netBirdKeys, MadeUp: config.ManagedKeycloakEnabled(),
			SealedIn: netBird, Key: constants.SecretKeyNetBirdIDPMgmtSecret,
			IfNew: "The restored Keycloak keeps the old one, so NetBird couldn't log in to it with a new one.",
			value: func(s *config.SecretsConfig) *string { return &section(&s.Keycloak).NetBirdBackendClientSecret },
		}, NeededSecret{
			Field: "netbird.datastoreEncryptionKey", Name: netBirdKeys, MadeUp: true,
			SealedIn: netBird, Key: constants.SecretKeyNetBirdDatastoreKey,
			IfNew:   "NetBird's restored data is encrypted with it: with a new one, NetBird can't read that data.",
			MakeNew: func() (string, error) { return randval.Base64Key(32) },
			value:   func(s *config.SecretsConfig) *string { return &section(&s.NetBird).DatastoreEncryptionKey },
		}, NeededSecret{
			Field: "netbird.relayPassword", Name: netBirdKeys, MadeUp: true,
			SealedIn: netBird, Key: constants.SecretKeyNetBirdRelayPassword,
			IfNew:   "Only NetBird's own services use it, so a new one is safe.",
			MakeNew: randval.Password,
			value:   func(s *config.SecretsConfig) *string { return &section(&s.NetBird).RelayPassword },
		}, NeededSecret{
			Field: "netbird.turnPassword", Name: netBirdKeys, MadeUp: true,
			SealedIn: netBird, Key: constants.SecretKeyNetBirdTurnPassword,
			IfNew:   "Only NetBird's own services use it, so a new one is safe.",
			MakeNew: randval.Password,
			value:   func(s *config.SecretsConfig) *string { return &section(&s.NetBird).TurnPassword },
		})
	}
	cluster := config.ParsedGeneralConfig.Cluster
	joinsMesh := cluster.NetBird != nil && cluster.NetBird.DNS != ""
	if cluster.Type == constants.ClusterTypeVPN || joinsMesh {
		needed = append(needed, NeededSecret{
			Field: "netbird.apiKey", Name: "NetBird's API token", OnlyIfSealed: true,
			SealedIn: constants.NamespaceNetBird + "/netbird-mgmt-api-key", Key: "NB_API_KEY",
			IfNew: "Only NetBird can make a new one.",
			value: func(s *config.SecretsConfig) *string { return &section(&s.NetBird).APIKey },
		})
	}
	if cluster.ACMEDNS01 != nil {
		needed = append(needed, NeededSecret{
			Field: "acme.cloudflareApiToken", Name: "the Cloudflare token",
			SealedIn: constants.NamespaceCertManager + "/cloudflare-api-token", Key: "api-token",
			value: func(s *config.SecretsConfig) *string { return &section(&s.ACME).CloudflareAPIToken },
		})
	}
	return needed
}

// NeverMakeUpSecrets makes parsing refuse a secrets.yaml that lacks a value bootstrap generated. Only
// `cluster recover` sets it: a new value wouldn't match the restored data.
var NeverMakeUpSecrets bool

func madeUpSecretsRefusal() error {
	// A copy, so looking doesn't add sections.
	secrets := *config.ParsedSecretsConfig
	var missing []string
	for _, secret := range NeededSecrets() {
		if secret.MadeUp && *secret.In(&secrets) == "" {
			missing = append(missing, secret.Field)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%s has no %s. Recover can't make that up: a new one wouldn't match the restored data. "+
		"Add it from your copy, or move the file away and run recover again, to have it read back from kubeaid-config",
		globals.SecretsConfigFilePath(), strings.Join(missing, ", "))
}

var yamlErrorLine = regexp.MustCompile(`line \d+`)

// ReadSecretsFile reads a secrets.yaml that may be another cluster's, or something else. The error
// says what's wrong with it, without the values in it.
func ReadSecretsFile(name string) ([]byte, error) {
	info, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("it isn't a file")
	}
	contents, err := os.ReadFile(name) //nolint:gosec // The operator names the file.
	if err != nil {
		return nil, err
	}

	var sections map[string]any
	if err := yaml.Unmarshal(contents, &sections); err != nil {
		// yaml's own message can quote a value.
		return nil, errors.New(strings.TrimSuffix("it isn't a YAML file with sections: see "+yamlErrorLine.FindString(err.Error()), ": see "))
	}
	known := []string{"aws", "azure", "hetzner", "keycloak", "netbird", "acme", "disasterRecovery"}
	isKnown := func(section string) bool { return slices.Contains(known, section) }
	if len(sections) > 0 && !slices.ContainsFunc(slices.Collect(maps.Keys(sections)), isKnown) {
		return nil, errors.New("it isn't a secrets.yaml: it has none of " + strings.Join(known, ", "))
	}

	var secrets config.SecretsConfig
	if err := yaml.Unmarshal(contents, &secrets); err != nil {
		return nil, fmt.Errorf("it doesn't read as a secrets.yaml: %w", withoutYAMLValues(err))
	}
	var missing []string
	for _, secret := range NeededSecrets() {
		if !secret.OnlyIfSealed && *secret.In(&secrets) == "" {
			missing = append(missing, secret.Field)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("it has no %s, which %s needs. Is it another cluster's?",
			strings.Join(missing, ", "), config.ParsedGeneralConfig.Cluster.Name)
	}
	return contents, nil
}
