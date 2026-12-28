// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package parser

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/charmbracelet/huh"
	"gopkg.in/yaml.v3"

	"github.com/Obmondo/clusteraid/pkg/utils/failure"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// AskForGeneratedSecrets makes FillMissingSecrets ask for each value it would make up, and make one
// up only when the operator has no copy. Only recover sets it: new values wouldn't match the
// restored data.
var AskForGeneratedSecrets bool

// generatedSecret is a secrets.yaml value FillMissingSecrets makes up when it's missing.
type generatedSecret struct {
	section, key string

	// withNewOne says what a new value breaks once recover brings the data back.
	withNewOne string
}

func (s generatedSecret) field() string { return s.section + "." + s.key }

// What fillNetBirdSecrets and fillManagedKeycloakSecrets make up.
var (
	netBirdGeneratedSecrets = []generatedSecret{
		{section: "netbird", key: "datastoreEncryptionKey", withNewOne: "NetBird's restored data is encrypted with it: a new one can't decrypt it."},
		{section: "netbird", key: "relayPassword", withNewOne: "Only NetBird's own services use it, so a new one breaks nothing restored."},
		{section: "netbird", key: "turnPassword", withNewOne: "Only NetBird's own services use it, so a new one breaks nothing restored."},
	}
	managedKeycloakGeneratedSecrets = []generatedSecret{
		{section: "keycloak", key: "adminPassword", withNewOne: "A restored Keycloak keeps the old one: ClusterAid can't log in as admin."},
		{section: "keycloak", key: "netBirdBackendClientSecret", withNewOne: "A restored Keycloak keeps the old one: NetBird can't log in to Keycloak."},
	}
)

// askForSecret returns what the operator pasted for a missing value, or "" to make a new one. Tests
// replace it.
var askForSecret = runSecretForm

// askForMissingSecrets puts what the operator pastes into docMap, for each generated value secrets.yaml
// lacks, and leaves the ones to make anew to FillMissingSecrets. Without a terminal, it changes nothing
// and names what's missing. It returns whether it put anything in.
func askForMissingSecrets(ctx context.Context, docMap *yaml.Node, wantNetBird, wantManagedKeycloak bool) (bool, error) {
	var wanted, missing []generatedSecret
	if wantNetBird {
		wanted = append(wanted, netBirdGeneratedSecrets...)
	}
	if wantManagedKeycloak {
		wanted = append(wanted, managedKeycloakGeneratedSecrets...)
	}
	var names []string
	for _, secret := range wanted {
		if !hasValue(docMap, secret) {
			missing = append(missing, secret)
			names = append(names, secret.field())
		}
	}
	if len(missing) == 0 {
		return false, nil
	}
	if !stdinIsTerminal() {
		failure.MarkNotAFailure()
		return false, fmt.Errorf("secrets.yaml has no %s. Recover can't make up the secrets bootstrap generated: new ones "+
			"wouldn't match the restored data. Nothing was changed. Add them from your copy of secrets.yaml or your "+
			"password store, or run recover in a terminal", strings.Join(names, ", "))
	}

	pasted := false
	for _, secret := range missing {
		value, err := askForSecret(secret)
		if err != nil {
			return false, err
		}
		if value == "" {
			continue
		}
		failure.AddSecret(value)
		section, err := ensureMappingChild(docMap, secret.section)
		if err != nil {
			return false, err
		}
		if _, err := setScalarIfEmpty(section, secret.key, func() (string, error) { return value, nil }); err != nil {
			return false, err
		}
		slog.InfoContext(ctx, "Persisted the pasted value to secrets.yaml", slog.String("field", secret.field()))
		pasted = true
	}
	return pasted, nil
}

// hasValue says whether docMap holds the secret, as setScalarIfEmpty sees it.
func hasValue(docMap *yaml.Node, secret generatedSecret) bool {
	section := mappingValue(docMap, secret.section)
	if section == nil || section.Kind != yaml.MappingNode {
		return false
	}
	value := mappingValue(section, secret.key)
	return value != nil && value.Kind == yaml.ScalarNode && value.Value != "" && value.Tag != "!!null"
}

// mappingValue is key's value in mapping, or nil.
func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if k := mapping.Content[i]; k.Kind == yaml.ScalarNode && k.Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func runSecretForm(secret generatedSecret) (string, error) {
	makeNew, value := false, ""
	err := ui.NewForm(
		huh.NewGroup(missingSecretQuestion(secret, &makeNew)),
		huh.NewGroup(
			huh.NewInput().
				Title("Paste "+secret.field()).
				EchoMode(huh.EchoModePassword).
				Value(&value).
				Validate(func(typed string) error {
					if strings.TrimSpace(typed) == "" {
						return errors.New("paste the value, or go back to make a new one")
					}
					return nil
				}),
		).WithHideFunc(func() bool { return makeNew }),
	).Run()
	if err != nil || makeNew {
		return "", err
	}
	return strings.TrimSpace(value), nil
}

// missingSecretQuestion says what a new value breaks before the operator picks to make one.
func missingSecretQuestion(secret generatedSecret, makeNew *bool) *huh.Select[bool] {
	return huh.NewSelect[bool]().
		Title("secrets.yaml has no "+secret.field()).
		Description("Bootstrap generated it.\n"+secret.withNewOne).
		Options(
			huh.NewOption("Paste it from your copy of secrets.yaml or your password store", false),
			huh.NewOption("I don't have it: make a new one", true),
		).
		Value(makeNew)
}
