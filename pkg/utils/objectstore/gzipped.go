// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

// Package objectstore holds what reading gzipped objects from a bucket needs on every store: the
// S3 and Azure readers only list and download.
package objectstore

import (
	"compress/gzip"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/Obmondo/clusteraid/pkg/constants"
)

// GzippedObject is an object's content, gunzipped and held in memory.
type GzippedObject struct {
	Name    string
	Content []byte

	// Modified is when the object was written, or zero when the store doesn't say.
	Modified time.Time
}

// MaxGunzippedSize caps how much of one object, once gunzipped, is read into memory. A key backup
// is a few kilobytes per key; anything near this size isn't one.
const MaxGunzippedSize = 16 << 20

// TopLevelGzipped keeps the *.gz names at the bucket's top level, sorted. Objects inside folders
// are left out.
func TopLevelGzipped(names []string) []string {
	kept := []string{}
	for _, name := range names {
		if strings.Contains(name, "/") || !strings.HasSuffix(name, constants.GzippedFilenameSuffix) {
			continue
		}
		kept = append(kept, name)
	}
	sort.Strings(kept)
	return kept
}

// OpenBackup returns a backup's content as it was before the upload. Every sealed-secrets key backup
// and etcd snapshot goes through here, so this is the one place that knows how they're packed: a
// name ending in .gz is gunzipped, and anything else is returned as it is.
func OpenBackup(name string, body io.Reader) (io.ReadCloser, error) {
	if !strings.HasSuffix(name, constants.GzippedFilenameSuffix) {
		return io.NopCloser(body), nil
	}
	gzipReader, err := gzip.NewReader(body)
	if err != nil {
		return nil, fmt.Errorf("creating gzip reader: %w", err)
	}
	return gzipReader, nil
}

// ReadBackup reads a small backup into memory. It refuses content larger than MaxGunzippedSize.
func ReadBackup(name string, body io.Reader) ([]byte, error) {
	backup, err := OpenBackup(name, body)
	if err != nil {
		return nil, err
	}
	defer backup.Close()

	content, err := io.ReadAll(io.LimitReader(backup, MaxGunzippedSize+1))
	if err != nil {
		return nil, fmt.Errorf("gunzipping: %w", err)
	}
	if len(content) > MaxGunzippedSize {
		return nil, fmt.Errorf("larger than %d bytes once gunzipped", MaxGunzippedSize)
	}
	return content, nil
}
