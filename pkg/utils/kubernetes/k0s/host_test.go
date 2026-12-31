// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package k0s

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/k0sproject/k0sctl/pkg/apis/k0sctl.k0sproject.io/v1beta1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
)

// ufw and firewalld drop what pods send to this machine, where the API is, until the pod network is
// let in.
func TestCheckFirewall(t *testing.T) {
	// Mutates a package seam and the config — sequential only.
	useTestCluster(t, "v1.36.8", "")
	clusterWith := func(network string) *v1beta1.Cluster {
		config.ParsedGeneralConfig.Cloud.Local.Network = network
		cluster, err := WriteConfig(context.Background(), "v1.36.8+k0s.0", false)
		require.NoError(t, err)
		return cluster
	}
	cilium, kubeRouter := clusterWith(""), clusterWith(constants.LocalNetworkKubeRouter)
	orig := rootOutputFn
	t.Cleanup(func() { rootOutputFn = orig })

	const (
		ufwOff = "Status: inactive\n"
		ufwOn  = "Status: active\n\nTo                         Action      From\nOpenSSH                    ALLOW       Anywhere\n"
	)
	for _, tc := range []struct {
		name, ufw, firewalld string
		noUFW, noFirewalld   bool
		kubeRouter           bool
		want                 string
	}{
		{name: "neither is there", noUFW: true, noFirewalld: true},
		{name: "ufw is off", ufw: ufwOff, noFirewalld: true},
		{name: "ufw is on", ufw: ufwOn, noFirewalld: true, want: "ufw allow from 10.244.0.0/16"},
		{name: "ufw lets the pods in", ufw: ufwOn + "Anywhere                   ALLOW       10.244.0.0/16\n", noFirewalld: true},
		{name: "ufw is on, and kube-router lets the pods in", ufw: ufwOn, noFirewalld: true, kubeRouter: true},
		{name: "firewalld is on, with kube-router", noUFW: true, firewalld: "\n", kubeRouter: true, want: "--add-source=10.244.0.0/16"},
		{name: "firewalld is on", noUFW: true, firewalld: "\n", want: "firewall-cmd --permanent --zone=trusted --add-source=10.244.0.0/16"},
		{name: "firewalld lets the pods in", noUFW: true, firewalld: "10.244.0.0/16\n"},
	} {
		rootOutputFn = func(_ context.Context, args ...string) (string, error) {
			if slices.Contains(args, "ufw") {
				return tc.ufw, failIf(tc.noUFW)
			}
			return tc.firewalld, failIf(tc.noFirewalld)
		}
		cluster := cilium
		if tc.kubeRouter {
			cluster = kubeRouter
		}
		err := CheckFirewall(context.Background(), cluster)
		if tc.want == "" {
			assert.NoError(t, err, tc.name)
			continue
		}
		assert.ErrorContains(t, err, tc.want, tc.name)
	}
}

func failIf(fail bool) error {
	if fail {
		return errors.New("exit status 1")
	}
	return nil
}
