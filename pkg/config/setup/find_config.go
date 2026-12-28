// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package setup

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/config/clusterdir"
	"github.com/Obmondo/clusteraid/pkg/config/parser"
	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils/failure"
)

const (
	generalConfigName = "general.yaml"
	secretsConfigName = "secrets.yaml"
)

// findGeneralConfig looks for general.yaml, or the copy bootstrap commits, in the configs directory.
// That may also be a checkout of kubeaid-config: then the cluster's folder in it becomes the configs
// directory. ask picks between several folders; without it, they're an error.
func findGeneralConfig(folder string, ask func([]string) (string, error)) (bool, error) {
	found, err := useConfigsDirectory(globals.ConfigsDirectory)
	if found || err != nil {
		return found, err
	}

	k8s := filepath.Join(globals.ConfigsDirectory, "k8s")
	if folder = cmp.Or(folder, globals.ClusterName); folder != "" {
		return useConfigsDirectory(filepath.Join(k8s, folder))
	}

	folders, err := foldersWithGeneralConfig(k8s)
	if err != nil || len(folders) == 0 {
		return false, err
	}
	if len(folders) == 1 {
		return useConfigsDirectory(filepath.Join(k8s, folders[0]))
	}
	if ask == nil {
		failure.MarkConfigMistake()
		return false, fmt.Errorf("%s has several clusters, pass --%s <name> to say which one:\n  %s",
			k8s, constants.FlagNameClusterName, strings.Join(folders, "\n  "))
	}
	if folder, err = ask(folders); err != nil {
		return false, err
	}
	return useConfigsDirectory(filepath.Join(k8s, folder))
}

// useConfigsDirectory makes directory the configs directory, when it has a general.yaml.
func useConfigsDirectory(directory string) (bool, error) {
	name, err := generalConfigIn(directory)
	if name == "" || err != nil {
		return false, err
	}
	globals.ConfigsDirectory, globals.GeneralConfigFileName = directory, name
	return true, nil
}

// generalConfigIn is the name of the general.yaml in directory, or "".
func generalConfigIn(directory string) (string, error) {
	for _, name := range append([]string{generalConfigName}, committedGeneralConfigNames...) {
		found, err := fileExists(filepath.Join(directory, name))
		if err != nil {
			return "", err
		}
		if found {
			return name, nil
		}
	}
	return "", nil
}

func foldersWithGeneralConfig(k8s string) ([]string, error) {
	entries, err := os.ReadDir(k8s)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("listing %s: %w", k8s, err)
	}

	var folders []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name, err := generalConfigIn(filepath.Join(k8s, entry.Name()))
		if err != nil {
			return nil, err
		}
		if name != "" {
			folders = append(folders, entry.Name())
		}
	}
	return folders, nil
}

func fileExists(name string) (bool, error) {
	_, err := os.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("checking %s: %w", name, err)
	}
	return true, nil
}

// findSecretsConfig looks for the cluster's secrets.yaml, first in given, the configs directory the
// run started with. Outside the configs directory it may be another cluster's, so there it must fit
// the parsed general.yaml. looked says where it looked, and what's wrong with a file it can't use.
func findSecretsConfig(given string) (found bool, looked []string, err error) {
	for _, directory := range secretsDirectories(given) {
		file := filepath.Join(directory, secretsConfigName)
		exists, err := fileExists(file)
		if err != nil {
			return false, nil, err
		}
		if !exists {
			looked = append(looked, failure.DisplayPath(file))
			continue
		}
		if !sameDirectory(directory, globals.ConfigsDirectory) {
			if _, err := parser.ReadSecretsFile(file); err != nil {
				looked = append(looked, failure.DisplayPath(file)+": "+err.Error())
				continue
			}
		}
		useSecretsDirectory(directory)
		return true, nil, nil
	}
	return false, looked, nil
}

func secretsDirectories(given string) []string {
	directories := []string{given, globals.ConfigsDirectory}
	if absolute, err := filepath.Abs(globals.ConfigsDirectory); err == nil && filepath.Base(filepath.Dir(absolute)) == "k8s" {
		// A printed command names the cluster's folder, also when the run started with the checkout.
		directories = append(directories, filepath.Dir(filepath.Dir(absolute)))
	}
	if own, err := clusterdir.For(config.ParsedGeneralConfig.Cluster.Name); err == nil {
		directories = append(directories, own)
	}

	var distinct []string
	for _, directory := range directories {
		if !slices.ContainsFunc(distinct, func(other string) bool { return sameDirectory(directory, other) }) {
			distinct = append(distinct, directory)
		}
	}
	return distinct
}

func useSecretsDirectory(directory string) {
	globals.SecretsDirectory = ""
	if !sameDirectory(directory, globals.ConfigsDirectory) {
		globals.SecretsDirectory = directory
	}
}

func sameDirectory(one, other string) bool {
	oneAbsolute, err := filepath.Abs(one)
	otherAbsolute, otherErr := filepath.Abs(other)
	return err == nil && otherErr == nil && oneAbsolute == otherAbsolute
}

// directoryForSecrets is where recover writes config files: the configs directory, or the cluster's
// own one when that's in a git checkout.
func directoryForSecrets(clusterName string) (string, error) {
	inCheckout, err := insideGitCheckout(globals.ConfigsDirectory)
	if err != nil || !inCheckout {
		return globals.ConfigsDirectory, err
	}
	return clusterdir.For(clusterName)
}

// insideGitCheckout also works for a directory that doesn't exist yet.
func insideGitCheckout(directory string) (bool, error) {
	directory, err := filepath.Abs(directory)
	if err != nil {
		return false, err
	}
	for {
		resolved, err := filepath.EvalSymlinks(directory)
		if err == nil {
			directory = resolved
			break
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("checking %s: %w", directory, err)
		}
		directory = filepath.Dir(directory)
	}
	for {
		found, err := fileExists(filepath.Join(directory, ".git"))
		if found || err != nil {
			return found, err
		}
		if directory == filepath.Dir(directory) {
			return false, nil
		}
		directory = filepath.Dir(directory)
	}
}
