// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeEKSCluster struct {
	status ekstypes.ClusterStatus
	err    error
}

func (f fakeEKSCluster) DescribeCluster(_ context.Context, input *eks.DescribeClusterInput, _ ...func(*eks.Options)) (*eks.DescribeClusterOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &eks.DescribeClusterOutput{Cluster: &ekstypes.Cluster{Name: input.Name, Status: f.status}}, nil
}

type fakeInstances struct {
	pages []*ec2.DescribeInstancesOutput
	asked *[]*ec2.DescribeInstancesInput
	err   error
}

func (f fakeInstances) DescribeInstances(_ context.Context, input *ec2.DescribeInstancesInput, _ ...func(*ec2.Options)) (*ec2.DescribeInstancesOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	*f.asked = append(*f.asked, input)
	return f.pages[len(*f.asked)-1], nil
}

func instancesPage(next *string, ids ...string) *ec2.DescribeInstancesOutput {
	page := &ec2.DescribeInstancesOutput{NextToken: next}
	for _, id := range ids {
		page.Reservations = append(page.Reservations, ec2types.Reservation{Instances: []ec2types.Instance{{InstanceId: aws.String(id)}}})
	}
	return page
}

func TestEKSClusterLeft(t *testing.T) {
	notFound := &ekstypes.ResourceNotFoundException{}

	t.Run("gone", func(t *testing.T) {
		asked := &[]*ec2.DescribeInstancesInput{}
		left, err := eksClusterLeft(t.Context(), fakeEKSCluster{err: notFound},
			fakeInstances{pages: []*ec2.DescribeInstancesOutput{instancesPage(nil)}, asked: asked}, "acme")
		require.NoError(t, err)
		assert.Empty(t, left.ControlPlane)
		assert.Empty(t, left.Workers)
		require.Len(t, *asked, 1)
		assert.Equal(t, "tag:sigs.k8s.io/cluster-api-provider-aws/cluster/acme", aws.ToString((*asked)[0].Filters[0].Name))
		assert.Equal(t, []string{"pending", "running"}, (*asked)[0].Filters[1].Values)
	})

	t.Run("the control plane and workers on two pages", func(t *testing.T) {
		asked := &[]*ec2.DescribeInstancesInput{}
		left, err := eksClusterLeft(t.Context(), fakeEKSCluster{status: ekstypes.ClusterStatusActive},
			fakeInstances{pages: []*ec2.DescribeInstancesOutput{instancesPage(aws.String("more"), "i-1"), instancesPage(nil, "i-2")}, asked: asked}, "acme")
		require.NoError(t, err)
		assert.Equal(t, "ACTIVE", left.ControlPlane)
		assert.Equal(t, []string{"i-1", "i-2"}, left.Workers)
		assert.Equal(t, "more", aws.ToString((*asked)[1].NextToken))
	})

	t.Run("AWS refuses", func(t *testing.T) {
		_, err := eksClusterLeft(t.Context(), fakeEKSCluster{err: errors.New("access denied")}, fakeInstances{}, "acme")
		require.ErrorContains(t, err, "access denied")
		_, err = eksClusterLeft(t.Context(), fakeEKSCluster{err: notFound}, fakeInstances{err: errors.New("no EC2")}, "acme")
		require.ErrorContains(t, err, "no EC2")
	})
}
