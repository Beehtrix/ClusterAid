// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/templates"
)

const (
	valuesArgoCDFile = "argocd-apps/values-argocd.yaml"
	argoCDAppFile    = "argocd-apps/templates/argocd.yaml"

	kindAppProject           = "AppProject"
	projectRoleJWTTokensPath = ".spec.roles[]?.jwtTokens"
)

// argoCDValues are the parts of values-argocd.yaml that can hold the kubeaid-agent role.
type argoCDValues struct {
	KubeaidAppProject struct {
		Roles []projectRoleName `json:"roles"`
	} `json:"kubeaidAppProject"`
	ArgoCD struct {
		// The chart takes strings here too, so only the objects are looked into.
		ExtraObjects []any `json:"extraObjects"`
	} `json:"argo-cd"`
}

type projectRoleName struct {
	Name string `json:"name"`
}

// addProjectRole adds the kubeaid-agent role to a kubeaid-config that an older clusteraid
// rendered. A recovery keeps the committed config, so this edits the two files in place and
// leaves everything else in them, such as SSO or ingress settings, as it is.
func addProjectRole(ctx context.Context, clusterDir string, templateValues *TemplateValues) error {
	if err := addRoleToArgoCDValues(ctx, path.Join(clusterDir, valuesArgoCDFile), templateValues); err != nil {
		return err
	}
	return ignoreProjectRoleTokens(ctx, path.Join(clusterDir, argoCDAppFile))
}

func addRoleToArgoCDValues(ctx context.Context, file string, templateValues *TemplateValues) error {
	content, err := os.ReadFile(file)
	if err != nil {
		return fmt.Errorf("reading the ArgoCD values: %w", err)
	}
	current := argoCDValues{}
	if err := yaml.Unmarshal(content, &current); err != nil {
		return fmt.Errorf("parsing %s: %w", path.Base(file), err)
	}

	role, err := json.Marshal(kubernetes.KubeAidAgentProjectRole())
	if err != nil {
		return fmt.Errorf("encoding the kubeaid-agent role: %w", err)
	}

	// The file ships its own copy of the AppProject : the role belongs in there.
	if index := slices.IndexFunc(current.ArgoCD.ExtraObjects, isKubeAidAppProject); index >= 0 {
		project, _ := current.ArgoCD.ExtraObjects[index].(map[string]any)
		if appProjectHasAgentRole(project) {
			return nil
		}
		return yqEdit(ctx, file, fmt.Sprintf(`."argo-cd".extraObjects[%d].spec.roles += [%s]`, index, role))
	}

	if templateValues.KubeAidAppProjectTakesRoles {
		if slices.Contains(current.KubeaidAppProject.Roles, projectRoleName{Name: constants.ArgoCDRoleKubeAidAgent}) {
			return nil
		}
		return yqEdit(ctx, file, fmt.Sprintf(`.kubeaidAppProject.roles += [%s]`, role))
	}

	appProject, err := renderedAppProjectCopy(ctx, templateValues)
	if err != nil {
		return err
	}
	return yqEdit(ctx, file, fmt.Sprintf(
		`.kubeaidAppProject.enabled = false | ."argo-cd".extraObjects += [%s]`, appProject,
	))
}

// renderedAppProjectCopy is the AppProject that values-argocd.yaml ships for a KubeAid whose
// argo-cd chart doesn't take roles, as JSON.
func renderedAppProjectCopy(ctx context.Context, templateValues *TemplateValues) ([]byte, error) {
	rendered := argoCDValues{}
	if err := yaml.Unmarshal(templates.ParseAndExecuteTemplate(ctx, &KubeaidConfigFileTemplates,
		path.Join("templates/", valuesArgoCDFile+".tmpl"), templateValues), &rendered); err != nil {
		return nil, fmt.Errorf("parsing the rendered ArgoCD values: %w", err)
	}
	index := slices.IndexFunc(rendered.ArgoCD.ExtraObjects, isKubeAidAppProject)
	if index < 0 {
		return nil, errors.New("the rendered ArgoCD values hold no kubeaid AppProject")
	}
	return json.Marshal(rendered.ArgoCD.ExtraObjects[index])
}

func isKubeAidAppProject(object any) bool {
	fields, _ := object.(map[string]any)
	metadata, _ := fields["metadata"].(map[string]any)
	return fields["kind"] == kindAppProject && metadata["name"] == constants.ArgoCDProjectKubeAid
}

func appProjectHasAgentRole(project map[string]any) bool {
	spec, _ := project["spec"].(map[string]any)
	roles, _ := spec["roles"].([]any)
	return slices.ContainsFunc(roles, func(role any) bool {
		fields, _ := role.(map[string]any)
		return fields["name"] == constants.ArgoCDRoleKubeAidAgent
	})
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
