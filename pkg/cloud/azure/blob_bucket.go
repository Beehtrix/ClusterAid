// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"

	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

type blobBucket struct {
	client    *azblob.Client
	container string
}

// NewBucket reads and writes small blobs in a container.
func NewBucket(client *azblob.Client, container string) objectstore.Bucket {
	return blobBucket{client: client, container: container}
}

func (b blobBucket) Read(ctx context.Context, name string) ([]byte, error) {
	response, err := b.client.DownloadStream(ctx, b.container, name, nil)
	if err != nil {
		return nil, blobError("reading", name, err)
	}
	defer response.Body.Close()
	return objectstore.ReadSmall(response.Body)
}

func (b blobBucket) Create(ctx context.Context, name string, content []byte) error {
	return b.upload(ctx, name, content, &azblob.UploadBufferOptions{AccessConditions: &blob.AccessConditions{
		ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: to.Ptr(azcore.ETagAny)},
	}})
}

func (b blobBucket) Replace(ctx context.Context, name string, content []byte) error {
	return b.upload(ctx, name, content, nil)
}

func (b blobBucket) upload(ctx context.Context, name string, content []byte, options *azblob.UploadBufferOptions) error {
	if _, err := b.client.UploadBuffer(ctx, b.container, name, content, options); err != nil {
		return blobError("writing", name, err)
	}
	return nil
}

func (b blobBucket) Remove(ctx context.Context, name string) error {
	_, err := b.client.DeleteBlob(ctx, b.container, name, nil)
	if err != nil && !bloberror.HasCode(err, bloberror.BlobNotFound) {
		return blobError("removing", name, err)
	}
	return nil
}

func blobError(doing, name string, err error) error {
	if bloberror.HasCode(err, bloberror.BlobNotFound) {
		return objectstore.ErrNotFound
	}
	if bloberror.HasCode(err, bloberror.BlobAlreadyExists, bloberror.ConditionNotMet) {
		return objectstore.ErrExists
	}
	var responseError *azcore.ResponseError
	if errors.As(err, &responseError) && responseError.StatusCode == http.StatusForbidden {
		return objectstore.ErrDenied
	}
	return fmt.Errorf("%s %s: %w", doing, name, err)
}
