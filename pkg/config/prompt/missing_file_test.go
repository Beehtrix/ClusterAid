// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/charmbracelet/huh"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/internal/sshagenttest"
)

func TestMissingFileQuestion(t *testing.T) {
	const agent, file, newKey = "Use my YubiKey or SSH agent", "Read it from another file", "Make a new one"
	for name, test := range map[string]struct {
		file      MissingFile
		agentKeys bool
		has, not  []string
	}{
		"a login key, with keys in the agent": {
			file: MissingFile{CanAgent: true}, agentKeys: true, has: []string{agent, file}, not: []string{newKey},
		},
		"a login key, without": {file: MissingFile{CanAgent: true}, has: []string{file}, not: []string{agent, newKey}},
		"Argo CD's key":        {file: MissingFile{CanNew: true}, agentKeys: true, has: []string{file, newKey}, not: []string{agent}},
	} {
		t.Run(name, func(t *testing.T) {
			var picked missingFileChoice
			test.file.What, test.file.Path = "The key for git", "/elsewhere/key"
			view := missingFileQuestion(test.file, test.agentKeys, &picked).View()
			for _, want := range append(test.has, "The key for git isn't on this machine", "/elsewhere/key", "Stop") {
				assert.Contains(t, view, want)
			}
			for _, not := range test.not {
				assert.NotContains(t, view, not)
			}
		})
	}
}

func TestNewArgoCDKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	orig := confirmKeyAddedFn
	t.Cleanup(func() { confirmKeyAddedFn = orig })
	confirmKeyAddedFn = func(context.Context) error { return nil }

	var first string
	shown := sshagenttest.CaptureStderr(t, func() {
		var err error
		first, err = NewArgoCDKey(context.Background(), "demo", "git@github.com:org/kubeaid-config.git")
		require.NoError(t, err)
	})
	assert.Equal(t, filepath.Join(home, ".ssh", "kubeaid-demo-argocd"), first)
	require.NoError(t, validateSSHKeyPath(first))
	public, err := os.ReadFile(first + ".pub")
	require.NoError(t, err)
	assert.Contains(t, shown, string(public))
	assert.Contains(t, shown, "https://github.com/org/kubeaid-config/settings/keys/new")

	sshagenttest.CaptureStderr(t, func() {
		second, err := NewArgoCDKey(context.Background(), "demo", "git@github.com:org/kubeaid-config.git")
		require.NoError(t, err)
		assert.Equal(t, first+"-2", second, "an older key is never replaced")
	})

	confirmKeyAddedFn = func(context.Context) error { return huh.ErrUserAborted }
	sshagenttest.CaptureStderr(t, func() {
		_, err := NewArgoCDKey(context.Background(), "demo", "git@github.com:org/kubeaid-config.git")
		require.ErrorIs(t, err, huh.ErrUserAborted)
	})
}
