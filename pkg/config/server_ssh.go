// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"encoding/base64"
	"slices"

	"github.com/Obmondo/clusteraid/pkg/utils/hostkey"
)

// PortFor is the SSH port of a server with these settings of its own, which can be nil.
func (c BareMetalSSHConfig) PortFor(own *BareMetalSSHConfig) int {
	if own != nil && own.Port != 0 {
		return int(own.Port)
	}
	return int(c.Port)
}

// KnownHostsFor lists the known hosts for a server with these settings of its own, which can be nil.
func (c BareMetalSSHConfig) KnownHostsFor(own *BareMetalSSHConfig) []string {
	if own == nil {
		return c.KnownHosts
	}
	return slices.Concat(own.KnownHosts, c.KnownHosts)
}

// SSHHostPublicKey is the host's known SSH host key, as KubeOne's config wants it. It's empty when the
// key isn't known.
func (c *BareMetalConfig) SSHHostPublicKey(host *BareMetalHost) (string, error) {
	// KubeOne connects to the public address when there is one.
	address := host.PublicAddress
	if address == nil {
		address = host.PrivateAddress
	}
	if address == nil {
		return "", nil
	}
	key, err := hostkey.KnownKey(c.SSH.KnownHostsFor(host.SSH), *address, c.SSH.PortFor(host.SSH))
	return base64.StdEncoding.EncodeToString(key), err
}
