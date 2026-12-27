// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	argoCDV1Alpha1 "github.com/argoproj/argo-cd/v3/pkg/apis/application/v1alpha1"
	helmValues "helm.sh/helm/v3/pkg/cli/values"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8sYAML "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/utils/kubernetes"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
)

// errChartElsewhere is a chart that's neither in KubeAid nor in kubeaid-config.
var errChartElsewhere = errors.New("its chart is in another repo")

// appRepos are the clones the apps' charts and values files are read from.
type appRepos struct {
	kubeAidURL, kubeAidDir string
	configURL, configDir   string
	// clusterDir is the cluster's folder in configDir.
	clusterDir string
}

func (r appRepos) dirOf(url string) (string, bool) {
	switch repoName(url) {
	case repoName(r.configURL):
		return r.configDir, true
	case repoName(r.kubeAidURL):
		return r.kubeAidDir, true
	}
	return "", false
}

var repoURLPrefix = regexp.MustCompile(`^([a-z+]+://)?([^@/]+@)?`)

// repoName is a repo's host and path, the same for its SSH and its HTTPS address.
func repoName(url string) string {
	name := repoURLPrefix.ReplaceAllString(strings.ToLower(strings.TrimSpace(url)), "")
	name = strings.TrimSuffix(strings.TrimSuffix(name, "/"), ".git")
	host, rest, found := strings.Cut(name, "/")
	if before, after, hasColon := strings.Cut(host, ":"); hasColon {
		host = before
		// A port isn't part of the name. After an SSH address' colon, the path starts.
		if strings.Trim(after, "0123456789") != "" {
			host += "/" + after
		}
	}
	if !found {
		return host
	}
	return host + "/" + rest
}

// clusterApps reads the cluster's Argo CD apps as Argo CD does: argocd-apps is a chart too.
func clusterApps(ctx context.Context, repos appRepos) ([]argoCDV1Alpha1.Application, error) {
	objects, err := renderChart(ctx, path.Join(repos.clusterDir, "argocd-apps"), "root", "argocd", &helmValues.Options{})
	if err != nil {
		return nil, fmt.Errorf("reading the Argo CD apps: %w", err)
	}
	var apps []argoCDV1Alpha1.Application
	for _, object := range objects {
		if object.GetKind() != kindApplication || object.GroupVersionKind().Group != "argoproj.io" {
			continue
		}
		var app argoCDV1Alpha1.Application
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(object.Object, &app); err != nil {
			return nil, fmt.Errorf("reading the Argo CD app %s: %w", object.GetName(), err)
		}
		apps = append(apps, app)
	}
	return apps, nil
}

// appObjects renders what an app creates. extraValues, if set, is a values file that goes after the
// app's own ones.
func appObjects(
	ctx context.Context, app *argoCDV1Alpha1.Application, repos appRepos, extraValues string,
) ([]unstructured.Unstructured, error) {
	refs := map[string]string{}
	sources := app.Spec.GetSources()
	for _, source := range sources {
		if dir, known := repos.dirOf(source.RepoURL); known && source.Ref != "" {
			refs["$"+source.Ref] = dir
		}
	}

	var objects []unstructured.Unstructured
	for _, source := range sources {
		if source.Path == "" && source.Chart == "" {
			continue
		}
		dir, known := repos.dirOf(source.RepoURL)
		if !known || source.Chart != "" {
			return nil, errChartElsewhere
		}
		rendered, err := sourceObjects(ctx, app, source, filepath.Join(dir, source.Path), dir, refs, extraValues)
		if err != nil {
			return nil, err
		}
		objects = append(objects, rendered...)
	}
	return objects, nil
}

func sourceObjects(
	ctx context.Context, app *argoCDV1Alpha1.Application, source argoCDV1Alpha1.ApplicationSource,
	sourceDir, repoDir string, refs map[string]string, extraValues string,
) ([]unstructured.Unstructured, error) {
	if _, err := os.Stat(filepath.Join(sourceDir, "Chart.yaml")); errors.Is(err, fs.ErrNotExist) {
		return plainObjects(sourceDir)
	}

	release, options, removeFiles, err := chartOptions(app, source, sourceDir, repoDir, refs, extraValues)
	defer removeFiles()
	if err != nil {
		return nil, err
	}
	return renderChart(ctx, sourceDir, release, app.Spec.Destination.Namespace, options)
}

// chartOptions is the release name and the values Argo CD installs the app's chart with.
// removeFiles deletes the temporary files among them.
func chartOptions(
	app *argoCDV1Alpha1.Application, source argoCDV1Alpha1.ApplicationSource,
	sourceDir, repoDir string, refs map[string]string, extraValues string,
) (release string, options *helmValues.Options, removeFiles func(), err error) {
	options = &helmValues.Options{}
	removeFiles = func() {}
	release = app.Name
	if helm := source.Helm; helm != nil {
		if helm.ReleaseName != "" {
			release = helm.ReleaseName
		}
		for _, name := range helm.ValueFiles {
			file, err := valuesFilePath(name, sourceDir, repoDir, refs)
			if err != nil {
				return "", nil, removeFiles, err
			}
			if _, err := os.Stat(file); errors.Is(err, fs.ErrNotExist) && helm.IgnoreMissingValueFiles {
				continue
			}
			options.ValueFiles = append(options.ValueFiles, file)
		}
	}
	if extraValues != "" {
		options.ValueFiles = append(options.ValueFiles, extraValues)
	}
	if helm := source.Helm; helm != nil {
		inline := helm.ValuesYAML()
		if len(bytes.TrimSpace(inline)) > 0 {
			file, err := tempValuesFile(inline)
			if err != nil {
				return "", nil, removeFiles, err
			}
			removeFiles = func() { _ = os.Remove(file) }
			options.ValueFiles = append(options.ValueFiles, file)
		}
		for _, parameter := range helm.Parameters {
			set := parameter.Name + "=" + parameter.Value
			if parameter.ForceString {
				options.StringValues = append(options.StringValues, set)
				continue
			}
			options.Values = append(options.Values, set)
		}
	}
	return release, options, removeFiles, nil
}

// valuesFilePath is where Argo CD reads a values file: in the repo a $ref names, or beside the chart.
func valuesFilePath(name, chartDir, repoDir string, refs map[string]string) (string, error) {
	if strings.Contains(name, "://") {
		return "", fmt.Errorf("its values file %s isn't in git", name)
	}
	if strings.HasPrefix(name, "$") {
		ref, rest, _ := strings.Cut(name, "/")
		dir, known := refs[ref]
		if !known {
			return "", fmt.Errorf("its values file %s is in another repo", name)
		}
		return filepath.Join(dir, rest), nil
	}
	if strings.HasPrefix(name, "/") {
		return filepath.Join(repoDir, name), nil
	}
	return filepath.Join(chartDir, name), nil
}

func tempValuesFile(content []byte) (string, error) {
	file, err := os.CreateTemp("", "clusteraid-values-*.yaml")
	if err != nil {
		return "", fmt.Errorf("writing values: %w", err)
	}
	_, writeErr := file.Write(content)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(file.Name())
		return "", fmt.Errorf("writing values: %w", err)
	}
	return file.Name(), nil
}

func renderChart(
	ctx context.Context, chartDir, release, namespace string, options *helmValues.Options,
) ([]unstructured.Unstructured, error) {
	rendered, err := kubernetes.HelmRenderManifest(ctx, &kubernetes.HelmRenderArgs{
		ChartPath: chartDir, ReleaseName: release, Namespace: namespace, Values: options,
	})
	if err != nil {
		return nil, err
	}
	return parseObjects([]byte(rendered))
}

// plainObjects reads a folder of manifests without a chart. What isn't a manifest is skipped.
func plainObjects(dir string) ([]unstructured.Unstructured, error) {
	var objects []unstructured.Unstructured
	err := filepath.WalkDir(dir, func(file string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if extension := filepath.Ext(file); entry.IsDir() || (extension != ".yaml" && extension != ".yml") {
			return nil
		}
		content, err := os.ReadFile(file) //nolint:gosec // In a clone of the operator's own repo.
		if err != nil {
			return err
		}
		found, err := parseObjects(content)
		if err != nil {
			slog.Info("Skipped a file that isn't a manifest", slog.String("file", file), logger.Error(err))
			return nil
		}
		objects = append(objects, found...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading its manifests: %w", err)
	}
	return objects, nil
}

func parseObjects(content []byte) ([]unstructured.Unstructured, error) {
	var objects []unstructured.Unstructured
	reader := k8sYAML.NewYAMLReader(bufio.NewReader(bytes.NewReader(content)))
	for {
		document, err := reader.Read()
		if errors.Is(err, io.EOF) {
			return objects, nil
		}
		if err != nil {
			return nil, err
		}
		var object map[string]any
		if err := yaml.Unmarshal(document, &object); err != nil {
			return nil, err
		}
		if kind, _ := object["kind"].(string); kind != "" {
			objects = append(objects, unstructured.Unstructured{Object: object})
		}
	}
}
