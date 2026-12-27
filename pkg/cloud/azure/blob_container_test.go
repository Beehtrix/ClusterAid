// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlobContainer(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch {
		case query.Get("comp") == "list":
			assert.Equal(t, "backups/", query.Get("prefix"))
			w.Header().Set("Content-Type", "application/xml")
			name, next := "backups/a", "more"
			if query.Get("marker") == "more" {
				name, next = "backups/b", ""
			}
			_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><EnumerationResults><Blobs><Blob><Name>%s</Name></Blob></Blobs>`+
				`<NextMarker>%s</NextMarker></EnumerationResults>`, name, next)
		case r.URL.Path == "/demo/backups/a":
			_, _ = fmt.Fprint(w, "content")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	blobClient, err := azblob.NewClientWithNoCredential(server.URL, nil)
	require.NoError(t, err)
	container := BlobContainer{Client: blobClient, Name: "demo"}

	names, err := container.List(context.Background(), "backups/")
	require.NoError(t, err)
	assert.Equal(t, []string{"backups/a", "backups/b"}, names)
	content, err := container.Read(context.Background(), "backups/a")
	require.NoError(t, err)
	assert.Equal(t, "content", string(content))
	_, err = container.Read(context.Background(), "backups/b")
	require.ErrorContains(t, err, "demo/backups/b")
}
