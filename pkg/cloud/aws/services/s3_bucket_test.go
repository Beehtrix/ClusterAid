// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package services

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

// s3Store is a tiny S3 store with one object. conditional is what it does with If-None-Match:
// "honoured", "ignored" or "refused".
func s3Store(t *testing.T, conditional string, readOnly bool) objectstore.Bucket {
	t.Helper()
	var stored []byte
	refuse := func(w http.ResponseWriter, status int, code string) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "<Error><Code>%s</Code><Message>no</Message></Error>", code)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/demo-backups/recovery.lock", r.URL.Path)
		if r.Method != http.MethodGet && readOnly {
			refuse(w, http.StatusForbidden, "AccessDenied")
			return
		}
		switch r.Method {
		case http.MethodGet:
			if stored == nil {
				refuse(w, http.StatusNotFound, "NoSuchKey")
				return
			}
			_, _ = w.Write(stored)
		case http.MethodPut:
			if r.Header.Get("If-None-Match") == "*" && conditional == "refused" {
				refuse(w, http.StatusNotImplemented, "NotImplemented")
				return
			}
			if r.Header.Get("If-None-Match") == "*" && conditional == "honoured" && stored != nil {
				refuse(w, http.StatusPreconditionFailed, "PreconditionFailed")
				return
			}
			assert.Empty(t, r.Header.Get("X-Amz-Sdk-Checksum-Algorithm"), "some stores don't know it")
			stored, _ = io.ReadAll(r.Body)
		case http.MethodDelete:
			stored = nil
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(server.Close)
	return NewBucket(NewS3Client(S3Location{Endpoint: server.URL, AccessKeyID: "id", SecretAccessKey: "key"}), "demo-backups")
}

func TestS3Bucket(t *testing.T) {
	for conditional, wantSecond := range map[string]error{
		"honoured": objectstore.ErrExists, "ignored": nil, "refused": nil,
	} {
		t.Run(conditional, func(t *testing.T) {
			bucket := s3Store(t, conditional, false)

			_, err := bucket.Read(t.Context(), "recovery.lock")
			require.ErrorIs(t, err, objectstore.ErrNotFound)
			require.NoError(t, bucket.Create(t.Context(), "recovery.lock", []byte("first")))
			require.ErrorIs(t, bucket.Create(t.Context(), "recovery.lock", []byte("second")), wantSecond)

			require.NoError(t, bucket.Replace(t.Context(), "recovery.lock", []byte("third")))
			content, err := bucket.Read(t.Context(), "recovery.lock")
			require.NoError(t, err)
			assert.Equal(t, "third", string(content))

			require.NoError(t, bucket.Remove(t.Context(), "recovery.lock"))
			_, err = bucket.Read(t.Context(), "recovery.lock")
			require.ErrorIs(t, err, objectstore.ErrNotFound)
		})
	}
}

func TestS3BucketReadOnly(t *testing.T) {
	bucket := s3Store(t, "honoured", true)
	require.ErrorIs(t, bucket.Create(t.Context(), "recovery.lock", nil), objectstore.ErrDenied)
	require.ErrorIs(t, bucket.Remove(t.Context(), "recovery.lock"), objectstore.ErrDenied)
}
