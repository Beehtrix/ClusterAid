// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package services

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/Obmondo/clusteraid/pkg/utils/objectstore"
)

type s3Bucket struct {
	client *s3.Client
	name   string
}

// NewBucket reads and writes small objects in a bucket on any S3 store.
func NewBucket(client *s3.Client, name string) objectstore.Bucket {
	return s3Bucket{client: client, name: name}
}

func (b s3Bucket) Read(ctx context.Context, name string) ([]byte, error) {
	output, err := b.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(b.name), Key: aws.String(name)})
	if err != nil {
		return nil, s3Error("reading", name, err)
	}
	defer output.Body.Close()
	return objectstore.ReadSmall(output.Body)
}

func (b s3Bucket) Create(ctx context.Context, name string, content []byte) error {
	err := b.put(ctx, name, content, aws.String("*"))
	var apiError smithy.APIError
	if errors.As(err, &apiError) && apiError.ErrorCode() == "NotImplemented" {
		return b.Replace(ctx, name, content)
	}
	return err
}

func (b s3Bucket) Replace(ctx context.Context, name string, content []byte) error {
	return b.put(ctx, name, content, nil)
}

func (b s3Bucket) put(ctx context.Context, name string, content []byte, ifNoneMatch *string) error {
	_, err := b.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(b.name), Key: aws.String(name), Body: bytes.NewReader(content), IfNoneMatch: ifNoneMatch,
	}, func(options *s3.Options) {
		// Not every S3 store knows the checksums the SDK adds by default.
		options.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})
	if err != nil {
		return s3Error("writing", name, err)
	}
	return nil
}

func (b s3Bucket) Remove(ctx context.Context, name string) error {
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(b.name), Key: aws.String(name)})
	if err != nil {
		return s3Error("removing", name, err)
	}
	return nil
}

func s3Error(doing, name string, err error) error {
	var apiError smithy.APIError
	if !errors.As(err, &apiError) {
		return fmt.Errorf("%s %s: %w", doing, name, err)
	}
	switch apiError.ErrorCode() {
	case "NoSuchKey":
		return objectstore.ErrNotFound
	case "PreconditionFailed", "ConditionalRequestConflict":
		return objectstore.ErrExists
	case "AccessDenied":
		return objectstore.ErrDenied
	}
	return fmt.Errorf("%s %s: %w", doing, name, err)
}
