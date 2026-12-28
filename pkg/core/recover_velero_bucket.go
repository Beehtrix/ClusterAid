// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	awsCloudProvider "github.com/Obmondo/clusteraid/pkg/cloud/aws"
	awsServices "github.com/Obmondo/clusteraid/pkg/cloud/aws/services"
	"github.com/Obmondo/clusteraid/pkg/cloud/azure"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

// readVeleroBackupsFn lists the finished backups in the bucket, and readVeleroBackupDisksFn what's in
// one. Tests replace them.
var (
	readVeleroBackupsFn = func(ctx context.Context, settings veleroSettings) ([]kubernetes.VeleroBackup, error) {
		bucket, err := veleroBucket(ctx, settings)
		if err != nil {
			return nil, err
		}
		return kubernetes.ReadVeleroBackups(ctx, bucket)
	}
	readVeleroBackupDisksFn = func(ctx context.Context, settings veleroSettings, backup string) (kubernetes.VeleroBackupDisks, error) {
		bucket, err := veleroBucket(ctx, settings)
		if err != nil {
			return kubernetes.VeleroBackupDisks{}, err
		}
		return kubernetes.ReadVeleroBackupDisks(ctx, bucket, backup)
	}
)

// veleroBucket reaches the bucket the rebuilt cluster's Velero reads, with the cloud's own credentials.
func veleroBucket(ctx context.Context, settings veleroSettings) (kubernetes.VeleroBucket, error) {
	name := cmp.Or(settings.bucket, config.ParsedGeneralConfig.Cloud.DisasterRecovery.VeleroBackups.BucketName)
	prefix := strings.Trim(settings.prefix, "/")
	if prefix != "" {
		prefix += "/"
	}

	if globals.CloudProviderName == constants.CloudProviderAzure {
		credentials, err := azure.GetClientSecretCredentials()
		if err != nil {
			return nil, fmt.Errorf("getting Azure client secret credentials: %w", err)
		}
		blobClient, err := azblob.NewClient(azure.GetStorageAccountURL(), credentials, nil)
		if err != nil {
			return nil, fmt.Errorf("creating Azure Blob client: %w", err)
		}
		return prefixedBucket{prefix, azure.BlobContainer{Client: blobClient, Name: name}}, nil
	}

	awsSDKConfig, err := awsCloudProvider.LoadSDKConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("loading the AWS SDK config: %w", err)
	}
	return prefixedBucket{prefix, s3VeleroBucket{name: name, client: s3.NewFromConfig(awsSDKConfig)}}, nil
}

// prefixedBucket is a folder of a bucket, as if it were the whole one.
type prefixedBucket struct {
	prefix string
	bucket kubernetes.VeleroBucket
}

func (b prefixedBucket) List(ctx context.Context, prefix string) ([]string, error) {
	keys, err := b.bucket.List(ctx, b.prefix+prefix)
	for i := range keys {
		keys[i] = strings.TrimPrefix(keys[i], b.prefix)
	}
	return keys, err
}

func (b prefixedBucket) Read(ctx context.Context, key string) ([]byte, error) {
	return b.bucket.Read(ctx, b.prefix+key)
}

type s3VeleroBucket struct {
	name   string
	client awsServices.S3API
}

func (b s3VeleroBucket) List(ctx context.Context, prefix string) ([]string, error) {
	var keys []string
	err := listObjects(ctx, b.client, b.name, prefix, func(key string, _ time.Time) { keys = append(keys, key) })
	return keys, err
}

func (b s3VeleroBucket) Read(ctx context.Context, key string) ([]byte, error) {
	output, err := b.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(b.name), Key: aws.String(key)})
	if err != nil {
		return nil, fmt.Errorf("downloading %s/%s: %w", b.name, key, err)
	}
	defer output.Body.Close()
	return io.ReadAll(output.Body)
}
