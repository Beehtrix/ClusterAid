// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"fmt"
	"slices"

	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// Tests replace these.
var (
	waitForNetworkFn        = kubernetes.WaitForNetwork
	storageAppsFn           = kubernetes.StorageApps
	waitForCephFn           = kubernetes.WaitForCeph
	waitForStorageClassesFn = kubernetes.WaitForStorageClasses
)

// startNetworkAndStorage makes a new cluster ready for anything with a volume: it waits for the
// network, then starts each app that sets up storage and waits until it works.
func startNetworkAndStorage(ctx context.Context, clusterClient client.Client) error {
	bar := progress.FromCtx(ctx)

	release := bar.InProgress("Checking the nodes and their network")
	err := waitForNetworkFn(ctx, clusterClient)
	release()
	if err != nil {
		return err
	}
	bar.Substep("The nodes and their network are ready")

	release = bar.InProgress("Looking for the apps that set up storage")
	apps, err := storageAppsFn(ctx)
	release()
	if err != nil {
		return err
	}
	for _, app := range apps {
		healthy := func(ctx context.Context) error { return waitForAppHealthyFn(ctx, app.Name) }
		if app.Ceph {
			healthy = func(ctx context.Context) error { return waitForCephFn(ctx, clusterClient) }
		}
		if err := startApp(ctx, app.Name, healthy); err != nil {
			return err
		}
	}
	return nil
}

// startApp syncs an Argo CD app and waits until it works.
func startApp(ctx context.Context, app string, waitUntilItWorks func(context.Context) error) error {
	bar := progress.FromCtx(ctx)
	release := bar.InProgress("Starting " + app)
	err := syncArgoCDAppFn(ctx, app, nil)
	if err == nil {
		err = waitUntilItWorks(ctx)
	}
	release()
	if err != nil {
		return fmt.Errorf("starting %s: %w", app, err)
	}
	bar.Substep("Started " + app)
	return nil
}

// waitForDatabaseStorage waits until each storage class the databases' values files ask for is there.
func waitForDatabaseStorage(ctx context.Context, clusterClient client.Client, valuesFiles []string) error {
	if len(valuesFiles) == 0 {
		return nil
	}
	classes, err := databaseStorageClasses(valuesFiles)
	if err != nil {
		return err
	}

	bar := progress.FromCtx(ctx)
	release := bar.InProgress("Checking the databases' storage class")
	err = waitForStorageClassesFn(ctx, clusterClient, classes)
	release()
	if err != nil {
		return err
	}
	bar.Substep("The databases' storage class is there")
	return nil
}

// databaseStorageClasses lists the storage classes the databases' values files name. One that names
// none gets the cluster's default, listed as "".
func databaseStorageClasses(valuesFiles []string) ([]string, error) {
	var classes []string
	for _, file := range valuesFiles {
		postgres, err := readPostgresValues(file)
		if err != nil {
			return nil, err
		}
		class, _ := postgres["storageClass"].(string)
		if !slices.Contains(classes, class) {
			classes = append(classes, class)
		}
	}
	return classes, nil
}
