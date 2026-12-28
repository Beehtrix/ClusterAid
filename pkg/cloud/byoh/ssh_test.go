// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package byoh

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/Obmondo/clusteraid/pkg/utils/hostkey"
)

func TestReachable(t *testing.T) {
	for name, test := range map[string]struct {
		dialError error
		reachable bool
	}{
		"no answer": {errors.New("no route to host"), false},
		// Its line in knownHosts can be gone along with the host, which still has to be reset.
		"not in knownHosts": {&hostkey.UnknownError{}, true},
		// Another machine has the address now.
		"another key": {&hostkey.ChangedError{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			provider := &BYOH{dial: func(context.Context, host) (session, error) { return nil, test.dialError }}
			assert.Equal(t, test.reachable, provider.reachable(context.Background(), host{}))
		})
	}
}
