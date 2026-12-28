// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"context"

	"github.com/charmbracelet/huh"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

func hcloudTokenInput(cfg *PromptedConfig) huh.Field {
	return huh.NewInput().
		Title("Cloud API token:").
		Description(hcloudAPITokenHelp).
		EchoMode(huh.EchoModePassword).
		Value(&cfg.HetznerAPIToken).
		Validate(nonEmpty)
}

func robotInputs(cfg *PromptedConfig) []huh.Field {
	return []huh.Field{
		huh.NewInput().
			Title("Robot username:").
			Description(robotCredentialsHelp).
			EchoMode(huh.EchoModePassword).
			Value(&cfg.HetznerRobotUser).
			Validate(nonEmpty),
		huh.NewInput().
			Title("Robot password:").
			EchoMode(huh.EchoModePassword).
			Value(&cfg.HetznerRobotPassword).
			Validate(validateRobotCredentials(cfg)),
	}
}

func azureClientIDInput(cfg *PromptedConfig) huh.Field {
	return huh.NewInput().
		Title("Client ID:").
		Description("appId from : az ad sp create-for-rbac --role Contributor \\\n  --scopes /subscriptions/<subscription-id>").
		Value(&cfg.AzureClientID).
		Validate(nonEmpty)
}

func azureClientSecretInput(cfg *PromptedConfig) huh.Field {
	return huh.NewInput().
		Title("Client Secret:").
		Description("password from the same az ad sp create-for-rbac output").
		EchoMode(huh.EchoModePassword).
		Value(&cfg.AzureClientSecret).
		Validate(nonEmpty)
}

func awsKeyInputs(cfg *PromptedConfig) []huh.Field {
	return []huh.Field{
		huh.NewInput().
			Title("Access Key ID:").
			Value(&cfg.AWSAccessKeyID).
			Validate(nonEmpty),
		huh.NewInput().
			Title("Secret Access Key:").
			EchoMode(huh.EchoModePassword).
			Value(&cfg.AWSSecretAccessKey).
			Validate(nonEmpty),
		huh.NewInput().
			Title("Session Token (leave empty if not needed):").
			Value(&cfg.AWSSessionToken),
	}
}

// AskLoginAndBucketKeys asks for the cloud login and the buckets' keys that the cluster in the
// parsed general.yaml needs, filled in with what secrets has, and puts them there. problem, when
// set, says why it asks again.
func AskLoginAndBucketKeys(ctx context.Context, secrets *config.SecretsConfig, problem string) error {
	cfg := loginFrom(secrets)
	askAWSKeys := false
	if globals.CloudProviderName == constants.CloudProviderAWS {
		var err error
		if askAWSKeys, err = chooseAWSProfile(cfg); err != nil {
			return err
		}
	}

	sealedSecrets, databases := s3KeysFrom(secrets)
	groups := loginAndBucketGroups(cfg, askAWSKeys, sealedSecrets, databases)
	if len(groups) > 0 {
		if problem != "" {
			groups[0].Description(problem)
		}
		if err := ui.NewForm(groups...).RunWithContext(ctx); err != nil {
			return err
		}
	}
	putLogin(cfg, secrets)
	putS3Keys(secrets, sealedSecrets, databases)
	return nil
}

func loginAndBucketGroups(cfg *PromptedConfig, askAWSKeys bool, sealedSecrets, databases *config.S3Credentials) []*huh.Group {
	var groups []*huh.Group
	switch globals.CloudProviderName {
	case constants.CloudProviderHetzner:
		groups = append(groups, huh.NewGroup(hcloudTokenInput(cfg)).Title("Hetzner"))
		if config.UsingHetznerBareMetal() {
			groups = append(groups, huh.NewGroup(robotInputs(cfg)...).Title("Hetzner Robot"))
		}
	case constants.CloudProviderAzure:
		groups = append(groups, huh.NewGroup(azureClientIDInput(cfg), azureClientSecretInput(cfg)).Title("Azure"))
	case constants.CloudProviderAWS:
		if askAWSKeys {
			groups = append(groups, huh.NewGroup(awsKeyInputs(cfg)...).Title("AWS"))
		}
	}

	recovery := config.ParsedGeneralConfig.Cloud.DisasterRecovery
	if parser.SealedSecretsBucketNeedsKeys() {
		groups = append(groups, s3KeysGroup("Key of the sealed-secrets bucket, "+recovery.SealedSecretsBackups.BucketName, sealedSecrets))
	}
	if parser.DatabaseBucketNeedsKeys() {
		groups = append(groups, s3KeysGroup("Key of the database backups bucket, "+recovery.DatabaseBackups.BucketName, databases))
	}
	return groups
}

func s3KeysGroup(title string, keys *config.S3Credentials) *huh.Group {
	return huh.NewGroup(s3KeyInputs(&keys.AccessKeyID, &keys.SecretAccessKey)...).Title(title)
}

func s3KeyInputs(accessKeyID, secretAccessKey *string) []huh.Field {
	return []huh.Field{
		huh.NewInput().Title("Access key ID").Value(accessKeyID).Validate(NonEmpty),
		huh.NewInput().
			Title("Secret access key").
			EchoMode(huh.EchoModePassword).
			Value(secretAccessKey).
			Validate(NonEmpty),
	}
}

// AskSecret asks for one value, hidden while typing.
func AskSecret(ctx context.Context, title string) (string, error) {
	var value string
	err := ui.NewForm(huh.NewGroup(
		huh.NewInput().Title(title).EchoMode(huh.EchoModePassword).Value(&value).Validate(NonEmpty),
	)).RunWithContext(ctx)
	return value, err
}

func loginFrom(secrets *config.SecretsConfig) *PromptedConfig {
	cfg := &PromptedConfig{}
	if hetzner := secrets.Hetzner; hetzner != nil {
		cfg.HetznerAPIToken = hetzner.APIToken
		if hetzner.Robot != nil {
			cfg.HetznerRobotUser, cfg.HetznerRobotPassword = hetzner.Robot.User, hetzner.Robot.Password
		}
	}
	if azure := secrets.Azure; azure != nil {
		cfg.AzureClientID, cfg.AzureClientSecret = azure.ClientID, azure.ClientSecret
	}
	if aws := secrets.AWS; aws != nil {
		cfg.AWSProfile, cfg.AWSAccessKeyID = aws.Profile, aws.AWSAccessKeyID
		cfg.AWSSecretAccessKey, cfg.AWSSessionToken = aws.AWSSecretAccessKey, aws.AWSSessionToken
	}
	return cfg
}

func putLogin(cfg *PromptedConfig, secrets *config.SecretsConfig) {
	switch globals.CloudProviderName {
	case constants.CloudProviderHetzner:
		secrets.Hetzner = &config.HetznerCredentials{APIToken: cfg.HetznerAPIToken}
		if config.UsingHetznerBareMetal() {
			secrets.Hetzner.Robot = &config.HetznerRobotCredentials{User: cfg.HetznerRobotUser, Password: cfg.HetznerRobotPassword}
		}
	case constants.CloudProviderAzure:
		secrets.Azure = &config.AzureCredentials{ClientID: cfg.AzureClientID, ClientSecret: cfg.AzureClientSecret}
	case constants.CloudProviderAWS:
		secrets.AWS = &config.AWSCredentials{
			Profile:            cfg.AWSProfile,
			AWSAccessKeyID:     cfg.AWSAccessKeyID,
			AWSSecretAccessKey: cfg.AWSSecretAccessKey,
			AWSSessionToken:    cfg.AWSSessionToken,
		}
	}
}

func s3KeysFrom(secrets *config.SecretsConfig) (sealedSecrets, databases *config.S3Credentials) {
	sealedSecrets, databases = &config.S3Credentials{}, &config.S3Credentials{}
	if keys := secrets.DisasterRecovery; keys != nil {
		if keys.SealedSecretsBackups != nil {
			*sealedSecrets = *keys.SealedSecretsBackups
		}
		if keys.DatabaseBackups != nil {
			*databases = *keys.DatabaseBackups
		}
	}
	return sealedSecrets, databases
}

func putS3Keys(secrets *config.SecretsConfig, sealedSecrets, databases *config.S3Credentials) {
	keys := &config.DisasterRecoveryCredentials{}
	if parser.SealedSecretsBucketNeedsKeys() {
		keys.SealedSecretsBackups = sealedSecrets
	}
	if parser.DatabaseBucketNeedsKeys() {
		keys.DatabaseBackups = databases
	}
	if *keys != (config.DisasterRecoveryCredentials{}) {
		secrets.DisasterRecovery = keys
	}
}
