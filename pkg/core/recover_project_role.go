// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"slices"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
)

const (
	valuesArgoCDFile = "argocd-apps/values-argocd.yaml"
	argoCDAppFile    = "argocd-apps/templates/argocd.yaml"

	kindAppProject           = "AppProject"
	projectRoleJWTTokensPath = ".spec.roles[]?.jwtTokens"
)

// argoCDValues is the part of values-argocd.yaml that holds the kubeaid-agent role.
type argoCDValues struct {
	KubeaidAppProject struct {
		Roles []projectRoleName `json:"roles"`
	} `json:"kubeaidAppProject"`
}

type projectRoleName struct {
	Name string `json:"name"`
}

// addProjectRole adds the kubeaid-agent role to a kubeaid-config that an older clusteraid
// rendered. A recovery keeps the committed config, so this edits the two files in place and
// leaves everything else in them, such as SSO or ingress settings, as it is.
func addProjectRole(ctx context.Context, clusterDir string) error {
	if err := addRoleToArgoCDValues(ctx, path.Join(clusterDir, valuesArgoCDFile)); err != nil {
		return err
	}
	return ignoreProjectRoleTokens(ctx, path.Join(clusterDir, argoCDAppFile))
}

func addRoleToArgoCDValues(ctx context.Context, file string) error {
	content, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("reading the ArgoCD values: %w", err)
	}
	current := argoCDValues{}
	if err := yaml.Unmarshal(content, &current); err != nil {
		return fmt.Errorf("parsing %s: %w", path.Base(file), err)
	}
	if slices.Contains(current.KubeaidAppProject.Roles, projectRoleName{Name: constants.ArgoCDRoleKubeAidAgent}) {
		return nil
	}

	role, err := json.Marshal(kubernetes.KubeAidAgentProjectRole())
	if err != nil {
		return fmt.Errorf("encoding the kubeaid-agent role: %w", err)
	}
	return yqEdit(ctx, file, fmt.Sprintf(`.kubeaidAppProject.roles += [%s]`, role))
}

type ignoreDifference struct {
	Group             string   `json:"group"`
	Kind              string   `json:"kind"`
	Name              string   `json:"name"`
	JQPathExpressions []string `json:"jqPathExpressions"`
}

// ignoreProjectRoleTokens makes the argocd App ignore the tokens ArgoCD lists under the role,
// which git doesn't have.
func ignoreProjectRoleTokens(ctx context.Context, file string) error {
	content, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("reading the argocd App: %w", err)
	}
	app := struct {
		Spec struct {
			IgnoreDifferences []ignoreDifference `json:"ignoreDifferences"`
		} `json:"spec"`
	}{}
	if err := yaml.Unmarshal(content, &app); err != nil {
		return fmt.Errorf("parsing %s: %w", path.Base(file), err)
	}
	if slices.ContainsFunc(app.Spec.IgnoreDifferences, func(ignored ignoreDifference) bool {
		return ignored.Kind == kindAppProject && slices.Contains(ignored.JQPathExpressions, projectRoleJWTTokensPath)
	}) {
		return nil
	}

	ignored, err := json.Marshal(ignoreDifference{
		Group:             argoCDV1Alpha1.SchemeGroupVersion.Group,
		Kind:              kindAppProject,
		Name:              constants.ArgoCDProjectKubeAid,
		JQPathExpressions: []string{projectRoleJWTTokensPath},
	})
	if err != nil {
		return fmt.Errorf("encoding the ignored token field: %w", err)
	}
	return yqEdit(ctx, file, fmt.Sprintf(`.spec.ignoreDifferences += [%s]`, ignored))
}
