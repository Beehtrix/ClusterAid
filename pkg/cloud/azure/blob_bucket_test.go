// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package azure

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

func TestBlobBucket(t *testing.T) {
	var stored []byte
	readOnly := false
	refuse := func(w http.ResponseWriter, status int, code string) {
		w.Header().Set("X-Ms-Error-Code", code)
		w.WriteHeader(status)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/demo-backups/recovery.lock", r.URL.Path)
		if readOnly && r.Method != http.MethodGet {
			refuse(w, http.StatusForbidden, "AuthorizationPermissionMismatch")
			return
		}
		if r.Method != http.MethodPut && stored == nil {
			refuse(w, http.StatusNotFound, "BlobNotFound")
			return
		}
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write(stored)
		case http.MethodPut:
			if r.Header.Get("If-None-Match") == "*" && stored != nil {
				refuse(w, http.StatusConflict, "BlobAlreadyExists")
				return
			}
			stored, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusCreated)
		case http.MethodDelete:
			stored = nil
			w.WriteHeader(http.StatusAccepted)
		}
	}))
	t.Cleanup(server.Close)
	client, err := azblob.NewClientWithNoCredential(server.URL, nil)
	require.NoError(t, err)
	bucket := NewBucket(client, "demo-backups")

	_, err = bucket.Read(t.Context(), "recovery.lock")
	require.ErrorIs(t, err, objectstore.ErrNotFound)
	require.NoError(t, bucket.Create(t.Context(), "recovery.lock", []byte("first")))
	require.ErrorIs(t, bucket.Create(t.Context(), "recovery.lock", []byte("second")), objectstore.ErrExists)
	require.NoError(t, bucket.Replace(t.Context(), "recovery.lock", []byte("third")))
	content, err := bucket.Read(t.Context(), "recovery.lock")
	require.NoError(t, err)
	assert.Equal(t, "third", string(content))
	require.NoError(t, bucket.Remove(t.Context(), "recovery.lock"))
	require.NoError(t, bucket.Remove(t.Context(), "recovery.lock"), "it's gone already")

	readOnly = true
	require.ErrorIs(t, bucket.Create(t.Context(), "recovery.lock", nil), objectstore.ErrDenied)
}
