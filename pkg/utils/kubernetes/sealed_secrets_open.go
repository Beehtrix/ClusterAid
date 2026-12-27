// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"crypto/rsa"
	"fmt"

	sealedSecretsV1Aplha1 "github.com/bitnami-labs/sealed-secrets/pkg/apis/sealedsecrets/v1alpha1"
	coreV1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/scheme"
)

// OpenSealedSecrets decrypts SealedSecrets in memory with the backed-up keys. closed names the ones
// no key opens, as namespace/name.
func OpenSealedSecrets(
	sealed []sealedSecretsV1Aplha1.SealedSecret, backups []SealedSecretsKeyBackup,
) (opened []coreV1.Secret, closed []string, err error) {
	keys := map[string]*rsa.PrivateKey{}
	for _, backup := range backups {
		if err := addPrivateKeys(keys, backup.Content); err != nil {
			return nil, nil, fmt.Errorf("reading the keys in %s: %w", backup.Name, err)
		}
	}
	for i := range sealed {
		secret, err := sealed[i].DeepCopy().Unseal(scheme.Codecs, keys)
		if err != nil {
			closed = append(closed, sealed[i].Namespace+"/"+sealed[i].Name)
			continue
		}
		opened = append(opened, *secret)
	}
	return opened, closed, nil
}
