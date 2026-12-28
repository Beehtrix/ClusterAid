// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

// Package sshagenttest gives tests an SSH agent of their own.
package sshagenttest

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh/agent"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

// YubiKeyComment is how gpg-agent names an OpenPGP card's key.
const YubiKeyComment = "cardno:000612345678"

// Start points SSH_AUTH_SOCK at an agent that holds one new key with the comment.
func Start(t *testing.T, comment string) {
	t.Helper()

	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keyring := agent.NewKeyring()
	require.NoError(t, keyring.Add(agent.AddedKey{PrivateKey: privateKey, Comment: comment}))

	// Short: t.TempDir() on macOS can pass the 104-byte limit on unix socket paths.
	directory, err := os.MkdirTemp("", "a")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	socket := filepath.Join(directory, "agent.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_ = agent.ServeAgent(keyring, conn)
				_ = conn.Close()
			}()
		}
	}()
	t.Setenv(constants.EnvNameSSHAuthSock, socket)
}

// CaptureStderr returns what run writes to os.Stderr.
func CaptureStderr(t *testing.T, run func()) string {
	t.Helper()

	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)
	defer func() { _ = file.Close() }()

	original := os.Stderr
	os.Stderr = file
	defer func() { os.Stderr = original }()
	run()

	written, err := os.ReadFile(file.Name())
	require.NoError(t, err)
	return string(written)
}
