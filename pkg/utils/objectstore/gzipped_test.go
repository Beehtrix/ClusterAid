// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package objectstore

import (
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func gzipped(t *testing.T, content []byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	_, err := writer.Write(content)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return buf.Bytes()
}

func TestTopLevelGzipped(t *testing.T) {
	names := []string{"b.gz", "folder/c.gz", "notes.txt", "a.gz"}

	assert.Equal(t, []string{"a.gz", "b.gz"}, TopLevelGzipped(names))
	assert.Empty(t, TopLevelGzipped(nil))
}

func TestReadBackup(t *testing.T) {
	t.Run("reads the content", func(t *testing.T) {
		content, err := ReadBackup("key.gz", bytes.NewReader(gzipped(t, []byte("key backup"))))
		require.NoError(t, err)
		assert.Equal(t, []byte("key backup"), content)
	})

	t.Run("refuses what isn't gzip", func(t *testing.T) {
		_, err := ReadBackup("key.gz", strings.NewReader("plain text"))
		require.ErrorContains(t, err, "creating gzip reader")
	})

	t.Run("refuses content over the cap", func(t *testing.T) {
		_, err := ReadBackup("key.gz", bytes.NewReader(gzipped(t, make([]byte, MaxGunzippedSize+1))))
		require.ErrorContains(t, err, "once gunzipped")
	})

	t.Run("takes content at the cap", func(t *testing.T) {
		content, err := ReadBackup("key.gz", bytes.NewReader(gzipped(t, make([]byte, MaxGunzippedSize))))
		require.NoError(t, err)
		assert.Len(t, content, MaxGunzippedSize)
	})
}

func TestOpenBackup(t *testing.T) {
	for name, body := range map[string][]byte{
		"Full-00000000-00000009-1.gz": gzipped(t, []byte("snapshot")),
		"Full-00000000-00000009-1":    []byte("snapshot"),
	} {
		backup, err := OpenBackup(name, bytes.NewReader(body))
		require.NoError(t, err)
		content, err := io.ReadAll(backup)
		require.NoError(t, err)
		assert.Equal(t, "snapshot", string(content), name)
	}
}
