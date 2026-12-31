// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeProcFile puts content in a file, and points path at it.
func fakeProcFile(t *testing.T, path *string, content string) {
	t.Helper()
	original := *path
	t.Cleanup(func() { *path = original })
	*path = filepath.Join(t.TempDir(), "proc")
	require.NoError(t, os.WriteFile(*path, []byte(content), 0o600))
}

func TestCheckCilium(t *testing.T) {
	for release, runs := range map[string]bool{
		"7.0.0-56-generic\n":            true,
		"6.12.34+rpt-rpi-2712\n":        true,
		"5.10.0-21-arm64\n":             true,
		"5.4.0-216-generic\n":           false,
		"4.18.0-553.el8_10.x86_64\n":    true,
		"4.18.0-513.5.1.el8_9.x86_64\n": false,
	} {
		fakeProcFile(t, &osRelease, release)
		err := CheckCilium()
		if runs {
			require.NoError(t, err, release)
			continue
		}
		require.ErrorContains(t, err, "needs 5.10 or later", release)
	}
}

func TestRunsEnvoy(t *testing.T) {
	for name, test := range map[string]struct {
		stack string
		runs  bool
	}{
		"amd64":                         {"7ffc1c5e2000-7ffc1c603000", true},
		"arm64, 48-bit addresses":       {"ffffc8a5e000-ffffc8a7f000", true},
		"arm64, 47-bit, 16K pages":      {"7fffd1a38000-7fffd1a5c000", true},
		"arm64, 39-bit, Raspberry Pi 4": {"7fe2b3c000-7fe2b5d000", false},
	} {
		fakeProcFile(t, &selfMaps, "00010000-00cd0000 r-xp 00000000 08:01 42 /usr/bin/clusteraid\n"+
			"4000000000-4000400000 rw-p 00000000 00:00 0\n"+test.stack+" rw-p 00000000 00:00 0 [stack]\n")
		assert.Equal(t, test.runs, RunsEnvoy(), name)
	}
}
