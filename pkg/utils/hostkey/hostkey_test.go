// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package hostkey

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

func ecdsaSigner(t *testing.T) ssh.Signer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	return signer
}

func ed25519Signer(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	return signer
}

// startServer runs an SSH server with these host keys. A client that gets as far as logging in fails
// the test: reading a host key must not log in.
func startServer(t *testing.T, signers ...ssh.Signer) (address string, port int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	serverConfig := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			t.Error("the client tried to log in")
			return nil, assert.AnError
		},
	}
	for _, signer := range signers {
		serverConfig.AddHostKey(signer)
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() { _, _, _, _ = ssh.NewServerConn(conn, serverConfig) }()
		}
	}()
	tcp, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	return "127.0.0.1", tcp.Port
}

func TestVerify(t *testing.T) {
	server, other := ecdsaSigner(t), ecdsaSigner(t)
	address, port := startServer(t, server, ed25519Signer(t))
	hashed := knownhosts.HashHostname(knownhosts.Normalize(joinPort(address, port))) + " " +
		string(ssh.MarshalAuthorizedKey(server.PublicKey()))

	for name, known := range map[string][]string{
		"its line":         {Line(address, port, server.PublicKey())},
		"a hashed line":    {hashed},
		"among other ones": {Line("192.0.2.1", 22, other.PublicKey()), Line(address, port, server.PublicKey())},
	} {
		t.Run("accepts "+name, func(t *testing.T) {
			key, err := Verify(context.Background(), known, address, port)
			require.NoError(t, err)
			assert.Equal(t, server.PublicKey().Marshal(), key)
		})
	}

	t.Run("refuses a changed key", func(t *testing.T) {
		_, err := Verify(context.Background(), []string{Line(address, port, other.PublicKey())}, address, port)
		var changed *ChangedError
		require.ErrorAs(t, err, &changed)
		assert.ErrorContains(t, err, "has changed")
		assert.ErrorContains(t, err, ssh.FingerprintSHA256(server.PublicKey()))
	})

	t.Run("refuses a revoked key", func(t *testing.T) {
		_, err := Verify(context.Background(), []string{"@revoked " + Line(address, port, server.PublicKey())}, address, port)
		assert.ErrorContains(t, err, "revoked")
	})

	for name, known := range map[string][]string{
		"an unknown server":                       nil,
		"a server known on another port":          {Line(address, port+1, server.PublicKey())},
		"a server known with another type of key": {Line(address, port, ed25519Signer(t).PublicKey())},
	} {
		t.Run("refuses "+name+", with the line to add", func(t *testing.T) {
			_, err := Verify(context.Background(), known, address, port)
			var unknown *UnknownError
			require.ErrorAs(t, err, &unknown)
			assert.ErrorContains(t, err, Line(address, port, server.PublicKey()))
			assert.ErrorContains(t, err, ssh.FingerprintSHA256(server.PublicKey()))

			_, err = Verify(context.Background(), append(known, unknown.Line), address, port)
			assert.NoError(t, err, "the line it says to add must work")
		})
	}
}

func TestVerifyServerWithoutAnswer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	tcp, ok := listener.Addr().(*net.TCPAddr)
	require.True(t, ok)
	require.NoError(t, listener.Close())

	_, err = Verify(context.Background(), nil, "127.0.0.1", tcp.Port)
	require.Error(t, err)
	assert.False(t, IsRefusal(err))
}

func TestIsRefusal(t *testing.T) {
	assert.True(t, IsRefusal(&UnknownError{}))
	assert.True(t, IsRefusal(&ChangedError{}))
	assert.False(t, IsRefusal(assert.AnError))
}

func TestKnownKey(t *testing.T) {
	ecdsaKey, edKey := ecdsaSigner(t).PublicKey(), ed25519Signer(t).PublicKey()

	// The type Go's SSH client asks a server for first, as that's the one the server will show.
	key, err := KnownKey([]string{Line("10.0.0.1", 22, edKey), Line("10.0.0.1", 22, ecdsaKey)}, "10.0.0.1", 22)
	require.NoError(t, err)
	assert.Equal(t, ecdsaKey.Marshal(), key)

	key, err = KnownKey([]string{Line("10.0.0.1", 22, ecdsaKey)}, "10.0.0.2", 22)
	require.NoError(t, err)
	assert.Nil(t, key)
}

func TestLine(t *testing.T) {
	key := ecdsaSigner(t).PublicKey()
	assert.Regexp(t, `^10\.0\.0\.1 ecdsa-sha2-nistp256 \S+$`, Line("10.0.0.1", 22, key))
	assert.Regexp(t, `^\[10\.0\.0\.1\]:2222 ecdsa-sha2-nistp256 \S+$`, Line("10.0.0.1", 2222, key))
}
