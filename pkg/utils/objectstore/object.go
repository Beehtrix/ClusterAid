// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// What a Bucket's errors wrap, whatever the store.
var (
	ErrNotFound = errors.New("the object doesn't exist")
	ErrExists   = errors.New("the object exists already")
	ErrDenied   = errors.New("access denied")
)

// Bucket reads and writes small objects in one bucket.
type Bucket interface {
	Read(ctx context.Context, name string) ([]byte, error)

	// Create writes the object only if it's absent. An S3 store that doesn't know conditional writes
	// may write it anyway, so read it back to be sure.
	Create(ctx context.Context, name string, content []byte) error

	Replace(ctx context.Context, name string, content []byte) error
	Remove(ctx context.Context, name string) error
}

// MaxSmallObjectSize caps what Bucket.Read reads into memory.
const MaxSmallObjectSize = 64 << 10

// ReadSmall reads body into memory. It refuses content larger than MaxSmallObjectSize.
func ReadSmall(body io.Reader) ([]byte, error) {
	content, err := io.ReadAll(io.LimitReader(body, MaxSmallObjectSize+1))
	if err != nil {
		return nil, fmt.Errorf("reading the object: %w", err)
	}
	if len(content) > MaxSmallObjectSize {
		return nil, fmt.Errorf("the object is larger than %d bytes", MaxSmallObjectSize)
	}
	return content, nil
}
