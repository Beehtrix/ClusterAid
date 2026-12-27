// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func etcdTestBucket(names ...string) *fakeBucket {
	bucket := &fakeBucket{objects: map[string]fakeObject{}}
	for _, name := range names {
		bucket.objects["etcd/v2/"+name] = fakeObject{body: "content of " + name}
	}
	return bucket
}

func TestParseEtcdSnapshot(t *testing.T) {
	snapshot, ok := parseEtcdSnapshot("etcd/v2/Incr-00000124-00000180-1796467280.gz")
	require.True(t, ok)
	assert.Equal(t, etcdSnapshot{
		key: "etcd/v2/Incr-00000124-00000180-1796467280.gz", name: "Incr-00000124-00000180-1796467280.gz",
		first: 124, last: 180, taken: time.Unix(1796467280, 0).UTC(),
	}, snapshot)

	full, ok := parseEtcdSnapshot("etcd/v2/Full-00000000-1000000123-1796467280.gz.final")
	require.True(t, ok)
	assert.True(t, full.full)
	assert.Equal(t, int64(1000000123), full.last)

	for _, key := range []string{"etcd/v2/", "etcd/v2/notes.txt", "etcd/v2/Chunk-1-2-3", "etcd/v2/Full-0-9-x.gz"} {
		_, ok := parseEtcdSnapshot(key)
		assert.False(t, ok, key)
	}
}

func TestReadEtcdRestorePoints(t *testing.T) {
	read := func(names ...string) []etcdRestorePoint {
		points, err := readEtcdRestorePoints(context.Background(), etcdTestBucket(names...), etcdBackups{Bucket: "b", Prefix: "/etcd/"})
		require.NoError(t, err)
		return points
	}

	t.Run("newest first, each full snapshot with the deltas after it", func(t *testing.T) {
		points := read(
			"Full-00000000-00000100-1000.gz", "Incr-00000101-00000120-1060.gz",
			"Full-00000000-00000121-2000.gz", "Incr-00000122-00000130-2060.gz", "Incr-00000131-00000140-2120.gz")
		require.Len(t, points, 2)
		assert.Equal(t, int64(2120), points[0].at().Unix())
		assert.Len(t, points[0].deltas, 2)
		assert.Equal(t, int64(1060), points[1].at().Unix())
	})

	t.Run("a missing delta ends the point before it", func(t *testing.T) {
		points := read("Full-00000000-00000100-1000.gz", "Incr-00000101-00000120-1060.gz", "Incr-00000131-00000140-1180.gz")
		require.Len(t, points, 1)
		assert.Equal(t, int64(1060), points[0].at().Unix())
		assert.True(t, points[0].gap)
	})

	t.Run("deltas alone restore nothing", func(t *testing.T) {
		assert.Empty(t, read("Incr-00000101-00000120-1060.gz"))
	})

	t.Run("another cluster's folder with a longer name is left out", func(t *testing.T) {
		bucket := etcdTestBucket("Full-00000000-00000100-1000.gz")
		bucket.objects["etcd-staging/v2/Full-00000000-00000900-9000.gz"] = fakeObject{}
		points, err := readEtcdRestorePoints(context.Background(), bucket, etcdBackups{Bucket: "b", Prefix: "etcd"})
		require.NoError(t, err)
		assert.Len(t, points, 1)
	})
}

func TestEtcdRestorePointQuestion(t *testing.T) {
	points, err := readEtcdRestorePoints(context.Background(), etcdTestBucket(
		"Full-00000000-00000100-1796466000.gz", "Incr-00000101-00000120-1796466060.gz",
		"Full-00000000-00000121-1796469600.gz", "Incr-00000122-00000130-1796472080.gz"), etcdBackups{Prefix: "etcd"})
	require.NoError(t, err)

	picked := 0
	view := focusedView(etcdRestorePointQuestion(points, time.Unix(1796472200, 0), &picked))
	t.Log("\n" + view)
	assert.Contains(t, view, "> "+exactTime(points[0].at()))
	assert.Contains(t, view, "2 minutes ago")
	assert.Contains(t, view, "+ 1 delta")
	assert.Contains(t, view, "is lost")
	assertFitsScreen(t, view)
}

func TestReadEtcdBackupsValues(t *testing.T) {
	backups, err := parseEtcdBackups([]byte("s3:\n  bucket: demo-etcd\n  prefix: revision-2\n  endpoint: https://s3.example.com\nimage:\n  tag: v0.46.0\n"))
	require.NoError(t, err)
	assert.Equal(t, etcdBackups{
		Bucket: "demo-etcd", Prefix: "revision-2", Endpoint: "https://s3.example.com",
		Image: "europe-docker.pkg.dev/gardener-project/releases/gardener/etcdbrctl:v0.46.0",
	}, backups)

	backups, err = parseEtcdBackups(nil)
	require.NoError(t, err)
	assert.Equal(t, "etcd", backups.Prefix)
	assert.Contains(t, backups.Image, "etcdbrctl:v0.45.3")
}
