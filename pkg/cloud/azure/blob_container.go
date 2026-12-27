// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"fmt"
	"io"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
)

// BlobContainer reads the blobs of one container.
type BlobContainer struct {
	Client *azblob.Client
	Name   string
}

// List returns the names of the blobs that start with prefix.
func (c BlobContainer) List(ctx context.Context, prefix string) ([]string, error) {
	names, err := listBlobNames(ctx, c.Client, c.Name, prefix)
	if err != nil {
		return nil, fmt.Errorf("listing the blobs in %s/%s: %w", c.Name, prefix, err)
	}
	return names, nil
}

// Read returns a blob's content.
func (c BlobContainer) Read(ctx context.Context, name string) ([]byte, error) {
	response, err := c.Client.DownloadStream(ctx, c.Name, name, nil)
	if err != nil {
		return nil, fmt.Errorf("downloading %s/%s: %w", c.Name, name, err)
	}
	defer response.Body.Close()
	return io.ReadAll(response.Body)
}
