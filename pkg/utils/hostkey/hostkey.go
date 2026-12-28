// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

// Package hostkey checks that an SSH server is the one we know, by its host key.
package hostkey

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const scanTimeout = 10 * time.Second

// errKeyRead ends the handshake once the key is read, before logging in: that would fail, or ask for
// a YubiKey touch.
var errKeyRead = errors.New("host key read")

// UnknownError is a server that isn't in the known hosts, or only with another type of key.
type UnknownError struct {
	// Address is the server's, and Line the known hosts line that would accept it.
	Address, Line, Fingerprint string
}

func (e *UnknownError) Error() string {
	return fmt.Sprintf("the SSH host key of %s isn't in knownHosts. If this is your server, add this line there, "+
		"under the provider's ssh in general.yaml: %q (fingerprint %s)", e.Address, e.Line, e.Fingerprint)
}

// ChangedError is a server that shows another key than the known one.
type ChangedError struct {
	Address, Fingerprint string
}

func (e *ChangedError) Error() string {
	return fmt.Sprintf("the SSH host key of %s has changed: it's now %s. Either the server was reinstalled, or another "+
		"machine answers on its address. If you reinstalled it, replace its line in knownHosts in general.yaml",
		e.Address, e.Fingerprint)
}

// IsRefusal tells a server that answered, but isn't the one we know, from one that didn't answer.
func IsRefusal(err error) bool {
	var unknown *UnknownError
	var changed *ChangedError
	var revoked *knownhosts.RevokedError
	return errors.As(err, &unknown) || errors.As(err, &changed) || errors.As(err, &revoked)
}

// Verify reads the server's host key and looks it up in the known hosts lines. It returns the key, for
// the connection that follows to accept nothing else.
func Verify(ctx context.Context, knownHosts []string, address string, port int) ([]byte, error) {
	key, err := Scan(ctx, address, port)
	if err != nil {
		return nil, err
	}

	err = lookUp(knownHosts, address, port, key)
	var mismatch *knownhosts.KeyError
	if !errors.As(err, &mismatch) {
		if err != nil {
			return nil, fmt.Errorf("checking the SSH host key of %s: %w", address, err)
		}
		return key.Marshal(), nil
	}

	fingerprint := ssh.FingerprintSHA256(key)
	sameType := func(known knownhosts.KnownKey) bool { return known.Key.Type() == key.Type() }
	if slices.ContainsFunc(mismatch.Want, sameType) {
		return nil, &ChangedError{Address: address, Fingerprint: fingerprint}
	}
	return nil, &UnknownError{Address: address, Line: Line(address, port, key), Fingerprint: fingerprint}
}

// keyTypes is the order Go's SSH client asks a server for its host key in.
var keyTypes = []string{
	ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSA, ssh.KeyAlgoED25519,
}

// KnownKey returns the known key a server will show to Go's SSH client, or nil when it isn't known.
func KnownKey(knownHosts []string, address string, port int) ([]byte, error) {
	// No server has this key, so the answer lists the ones it should have.
	nobody, err := ssh.NewPublicKey(ed25519.PublicKey(make([]byte, ed25519.PublicKeySize)))
	if err != nil {
		return nil, err
	}
	err = lookUp(knownHosts, address, port, nobody)
	var mismatch *knownhosts.KeyError
	if !errors.As(err, &mismatch) {
		return nil, err
	}
	for _, keyType := range keyTypes {
		for _, known := range mismatch.Want {
			if known.Key.Type() == keyType {
				return known.Key.Marshal(), nil
			}
		}
	}
	return nil, nil
}

// lookUp returns nil for the server's known key, and else a *knownhosts.KeyError with the known ones.
func lookUp(knownHosts []string, address string, port int, key ssh.PublicKey) error {
	// The knownhosts package only reads files.
	file, err := os.CreateTemp("", "known_hosts")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(file.Name()) }()
	_, writeErr := file.WriteString(strings.Join(knownHosts, "\n") + "\n")
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}

	check, err := knownhosts.New(file.Name())
	if err != nil {
		return err
	}
	return check(joinPort(address, port), &net.TCPAddr{}, key)
}

// Scan reads a server's host key, without logging in.
func Scan(ctx context.Context, address string, port int) (ssh.PublicKey, error) {
	dialer := net.Dialer{Timeout: scanTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", joinPort(address, port))
	if err != nil {
		return nil, fmt.Errorf("reading the SSH host key of %s: %w", address, err)
	}
	return ScanConn(conn, address, port)
}

// ScanConn is Scan over a connection that's already open, such as one through another server. It
// closes the connection.
func ScanConn(conn net.Conn, address string, port int) (ssh.PublicKey, error) {
	// Closing is what ends a handshake that hangs: a tunnelled connection has no deadlines.
	timer := time.AfterFunc(scanTimeout, func() { _ = conn.Close() })
	defer timer.Stop()
	defer func() { _ = conn.Close() }()

	var key ssh.PublicKey
	_, _, _, err := ssh.NewClientConn(conn, joinPort(address, port), &ssh.ClientConfig{
		User: "root",
		HostKeyCallback: func(_ string, _ net.Addr, offered ssh.PublicKey) error {
			key = offered
			return errKeyRead
		},
	})
	if key == nil {
		return nil, fmt.Errorf("reading the SSH host key of %s: %w", address, err)
	}
	return key, nil
}

// Line is a server's known hosts line.
func Line(address string, port int, key ssh.PublicKey) string {
	return knownhosts.Line([]string{joinPort(address, port)}, key)
}

func joinPort(address string, port int) string {
	return net.JoinHostPort(address, strconv.Itoa(port))
}
