// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hetzner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8c.io/kubeone/pkg/executor"

	"github.com/Obmondo/clusteraid/pkg/config"
)

// scriptedExecutor answers each command with what run returns, and records it.
type scriptedExecutor struct {
	run func(command string) (string, int, error)
}

func (e *scriptedExecutor) Exec(command string) (string, string, int, error) {
	stdout, code, err := e.run(command)
	return stdout, "", code, err
}
func (*scriptedExecutor) POpen(string, io.Reader, io.Writer, io.Writer) (int, error) { return 0, nil }
func (*scriptedExecutor) Close() error                                               { return nil }

// rebuildHetzner is a Robot account with the servers 1 (10.0.0.1) and 2 (10.0.0.2), whose SSH answers
// come from run. It records each server put into rescue.
func rebuildHetzner(t *testing.T, run func(address, command string) (string, int, error)) (*Hetzner, *[]string) {
	t.Helper()
	origReboot, origConfig := rebootIntoRescueFn, config.ParsedGeneralConfig
	t.Cleanup(func() { rebootIntoRescueFn, config.ParsedGeneralConfig = origReboot, origConfig })
	config.ParsedGeneralConfig = &config.GeneralConfig{}
	config.ParsedGeneralConfig.Cloud.Hetzner = &config.HetznerConfig{}
	config.ParsedGeneralConfig.Cloud.Hetzner.SSHKeyPair.Fingerprint = "ab:cd"

	h, server := newTestHetznerWithRobotServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/key":
			_, _ = fmt.Fprint(w, `[{"key":{"name":"","fingerprint":"ab:cd"}}]`)
		case "/server/1":
			_, _ = fmt.Fprint(w, `{"server":{"server_ip":"10.0.0.1","server_name":"node-1"}}`)
		case "/server/2":
			_, _ = fmt.Fprint(w, `{"server":{"server_ip":"10.0.0.2","server_name":"node-2"}}`)
		case "/server/500":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	h.sshPool = &sshConnPool{
		connections: map[string]executor.Interface{},
		opener: func(_ context.Context, address, _ string) (executor.Interface, error) {
			return &scriptedExecutor{func(command string) (string, int, error) { return run(address, command) }}, nil
		},
	}

	var mu sync.Mutex
	rebooted := &[]string{}
	rebootIntoRescueFn = func(_ *Hetzner, _ context.Context, serverID, _, _, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		*rebooted = append(*rebooted, serverID)
		return nil
	}
	return h, rebooted
}

func TestFindRobotServers(t *testing.T) {
	h, _ := rebuildHetzner(t, nil)

	found, missing, err := h.FindRobotServers([]string{"1", "3", "2"})
	require.NoError(t, err)
	assert.Equal(t, []RobotServer{{ID: "1", Name: "node-1", IP: "10.0.0.1"}, {ID: "2", Name: "node-2", IP: "10.0.0.2"}}, found)
	assert.Equal(t, []string{"3"}, missing)

	_, _, err = h.FindRobotServers([]string{"500"})
	assert.ErrorContains(t, err, "status 401", "a refused login isn't a missing server")
}

func TestStopInRescue(t *testing.T) {
	servers := []RobotServer{{ID: "1", IP: "10.0.0.1"}, {ID: "2", IP: "10.0.0.2"}}

	t.Run("each server is restarted and checked", func(t *testing.T) {
		h, rebooted := rebuildHetzner(t, func(string, string) (string, int, error) { return "rescue\n", 0, nil })
		require.NoError(t, h.StopInRescue(t.Context(), servers))
		assert.ElementsMatch(t, []string{"1", "2"}, *rebooted)
	})

	t.Run("one still runs its old system", func(t *testing.T) {
		h, _ := rebuildHetzner(t, func(address, _ string) (string, int, error) {
			if address == "10.0.0.2" {
				return "acme-control-plane\n", 0, nil
			}
			return "rescue\n", 0, nil
		})
		err := h.StopInRescue(t.Context(), servers)
		require.ErrorContains(t, err, "server 2 isn't in the rescue system")
		assert.NotContains(t, err.Error(), "server 1")
	})
}

func TestWipeDisks(t *testing.T) {
	servers := []RobotServer{{ID: "1", IP: "10.0.0.1"}}
	h, _ := rebuildHetzner(t, func(string, string) (string, int, error) { return "", 0, nil })
	require.NoError(t, h.WipeDisks(t.Context(), servers))

	h, _ = rebuildHetzner(t, func(string, string) (string, int, error) { return "sda still has signatures", 1, nil })
	require.ErrorContains(t, h.WipeDisks(t.Context(), servers), "server 1: sda still has signatures")

	h, _ = rebuildHetzner(t, func(string, string) (string, int, error) { return "", -1, errors.New("connection lost") })
	require.ErrorContains(t, h.WipeDisks(t.Context(), servers), "connection lost")
}

// wipeOn runs the wipe script on a machine with this hostname, with every tool that touches a disk
// replaced by one that only writes down its arguments.
func wipeOn(t *testing.T, hostname, leftSignature string) (calls string, err error) {
	t.Helper()
	bin, log := t.TempDir(), filepath.Join(t.TempDir(), "calls")
	tool := func(name, body string) {
		script := "#!/bin/sh\n" + body + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700)) //nolint:gosec // It must run.
	}
	recorded := `echo "$(basename "$0") $*" >> ` + log
	for _, name := range []string{"vgchange", "mdadm", "dd", "blkdiscard", "blockdev", "udevadm"} {
		tool(name, recorded)
	}
	tool("hostname", "echo "+hostname)
	tool("wipefs", `if [ "$1" = -n ]; then printf '%s' "`+leftSignature+`"; exit 0; fi
`+recorded)
	tool("lsblk", `case "$*" in
*/dev/sda*) printf 'sda disk\nsda1 part\nmd0 raid1\n' ;;
*/dev/nvme0n1*) printf 'nvme0n1 disk\n' ;;
*) printf 'sda disk\nnvme0n1 disk\nsr0 rom\nloop0 loop\nzram0 disk\n' ;;
esac`)

	command := exec.CommandContext(t.Context(), "sh", "-c", wipeDisksScript) //nolint:gosec // The script under test.
	command.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
	_, err = command.CombinedOutput()
	contents, readErr := os.ReadFile(log)
	if readErr != nil {
		return "", err
	}
	return string(contents), err
}

func TestWipeDisksScript(t *testing.T) {
	t.Run("every disk and partition, after the arrays are stopped", func(t *testing.T) {
		calls, err := wipeOn(t, "rescue", "")
		require.NoError(t, err)
		assert.Less(t, strings.Index(calls, "mdadm --stop --scan"), strings.Index(calls, "wipefs"))
		assert.Less(t, strings.Index(calls, "wipefs -af /dev/sda1"), strings.Index(calls, "wipefs -af /dev/sda\n"))
		assert.Contains(t, calls, "wipefs -af /dev/nvme0n1")
		assert.NotContains(t, calls, "zram0")
		assert.NotContains(t, calls, "loop0")
		assert.NotContains(t, calls, "sr0")
	})

	t.Run("outside the rescue system it touches nothing", func(t *testing.T) {
		calls, err := wipeOn(t, "acme-control-plane", "")
		require.Error(t, err)
		assert.Empty(t, calls)
	})

	t.Run("a signature that stays is a failure", func(t *testing.T) {
		_, err := wipeOn(t, "rescue", "zfs_member")
		require.Error(t, err)
	})
}
