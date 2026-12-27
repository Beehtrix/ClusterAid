// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package aws

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	ekstypes "github.com/aws/aws-sdk-go-v2/service/eks/types"
	capaV1Beta2 "sigs.k8s.io/cluster-api-provider-aws/v2/api/v1beta2"
)

// EKSLeft is what's left of an EKS cluster in the AWS account.
type EKSLeft struct {
	// ControlPlane is the EKS cluster's status, such as "ACTIVE", or empty when it's gone.
	ControlPlane string
	// Workers are the IDs of its EC2 servers that run. Their pods go on without a control plane.
	Workers []string
}

type eksClusterAPI interface {
	DescribeCluster(ctx context.Context, input *eks.DescribeClusterInput, optFns ...func(*eks.Options)) (*eks.DescribeClusterOutput, error)
}

// FindEKSCluster looks for what's left of the EKS cluster.
func FindEKSCluster(ctx context.Context, cluster string) (EKSLeft, error) {
	sdkConfig, err := loadAWSConfig(ctx)
	if err != nil {
		return EKSLeft{}, fmt.Errorf("loading the AWS SDK config: %w", err)
	}
	return eksClusterLeft(ctx, eks.NewFromConfig(sdkConfig), ec2.NewFromConfig(sdkConfig), cluster)
}

func eksClusterLeft(ctx context.Context, clusters eksClusterAPI, servers ec2.DescribeInstancesAPIClient, cluster string) (EKSLeft, error) {
	var left EKSLeft
	answer, err := clusters.DescribeCluster(ctx, &eks.DescribeClusterInput{Name: aws.String(cluster)})
	var gone *ekstypes.ResourceNotFoundException
	if err != nil && !errors.As(err, &gone) {
		return EKSLeft{}, fmt.Errorf("looking for the EKS cluster: %w", err)
	}
	if err == nil {
		left.ControlPlane = string(answer.Cluster.Status)
	}

	pages := ec2.NewDescribeInstancesPaginator(servers, &ec2.DescribeInstancesInput{Filters: []ec2types.Filter{
		{Name: aws.String("tag:" + capaV1Beta2.ClusterTagKey(cluster)), Values: []string{string(capaV1Beta2.ResourceLifecycleOwned)}},
		{Name: aws.String("instance-state-name"), Values: []string{
			string(ec2types.InstanceStateNamePending), string(ec2types.InstanceStateNameRunning),
		}},
	}})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return EKSLeft{}, fmt.Errorf("listing the cluster's EC2 servers: %w", err)
		}
		for _, reservation := range page.Reservations {
			for _, instance := range reservation.Instances {
				left.Workers = append(left.Workers, aws.ToString(instance.InstanceId))
			}
		}
	}
	return left, nil
}
