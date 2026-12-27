// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

//go:build e2e_local

package local

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

// testS3StoreLock checks that a real store lets only one run create the recovery lock.
func testS3StoreLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	bucket := awsServices.NewBucket(awsServices.NewS3Client(awsServices.S3Location{
		Endpoint: s3Endpoint(), AccessKeyID: s3AccessKey, SecretAccessKey: s3SecretKey,
	}), s3BackupsBucket)
	name := "s3-lock-test-" + time.Now().UTC().Format("20060102T150405.000000000")
	t.Cleanup(func() { _ = bucket.Remove(context.Background(), name) })

	_, err := bucket.Read(ctx, name)
	require.ErrorIs(t, err, objectstore.ErrNotFound)
	require.NoError(t, bucket.Create(ctx, name, []byte("first")))
	require.ErrorIs(t, bucket.Create(ctx, name, []byte("second")), objectstore.ErrExists)
	content, err := bucket.Read(ctx, name)
	require.NoError(t, err)
	require.Equal(t, "first", string(content))
	require.NoError(t, bucket.Remove(ctx, name))
	_, err = bucket.Read(ctx, name)
	require.ErrorIs(t, err, objectstore.ErrNotFound)
}
