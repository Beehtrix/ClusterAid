// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"context"
	"fmt"
	"os"

	"github.com/charmbracelet/huh"

	configpkg "github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/ui"
)

// MissingFile is a file general.yaml names that isn't on this machine.
type MissingFile struct {
	What, Path string

	// Key is set for an SSH private key.
	Key bool

	// CanAgent is set when a key in the SSH agent works too, and CanNew when a new key does.
	CanAgent, CanNew bool
}

// FoundFile is the operator's answer: the file's path here, or one of the other two.
type FoundFile struct {
	Path           string
	Agent, MakeNew bool
}

type missingFileChoice int

const (
	missingFileElsewhere missingFileChoice = iota + 1
	missingFileAgent
	missingFileNew
	missingFileStop
)

// AskMissingFile asks what to use for the file.
func AskMissingFile(ctx context.Context, file MissingFile) (FoundFile, error) {
	choice := missingFileElsewhere
	agentHasKeys := file.CanAgent && len(agentPublicKeys()) > 0
	if agentHasKeys {
		choice = missingFileAgent
	}
	var name string
	validate := validateFilePath
	if file.Key {
		validate = validateSSHKeyPath
	}
	err := ui.NewForm(
		huh.NewGroup(missingFileQuestion(file, agentHasKeys, &choice)),
		huh.NewGroup(
			huh.NewInput().Title("Where is it on this machine?").Value(&name).Validate(validate),
		).WithHideFunc(func() bool { return choice != missingFileElsewhere }),
	).RunWithContext(ctx)
	if err != nil {
		return FoundFile{}, err
	}
	switch choice {
	case missingFileAgent:
		return FoundFile{Agent: true}, nil
	case missingFileNew:
		return FoundFile{MakeNew: true}, nil
	case missingFileStop:
		return FoundFile{}, huh.ErrUserAborted
	case missingFileElsewhere:
	}
	path, err := utils.ToAbsolutePath(name)
	return FoundFile{Path: path}, err
}

func missingFileQuestion(file MissingFile, agentHasKeys bool, choice *missingFileChoice) *huh.Select[missingFileChoice] {
	var options []huh.Option[missingFileChoice]
	if file.CanAgent && agentHasKeys {
		options = append(options, huh.NewOption("Use my YubiKey or SSH agent", missingFileAgent))
	}
	options = append(options, huh.NewOption("Read it from another file", missingFileElsewhere))
	if file.CanNew {
		options = append(options, huh.NewOption("Make a new one               you add it to the repository, read-only", missingFileNew))
	}
	return huh.NewSelect[missingFileChoice]().
		Title(file.What + " isn't on this machine.").
		Description("general.yaml has it at " + file.Path).
		Options(append(options, huh.NewOption("Stop                         nothing was changed", missingFileStop))...).
		Value(choice)
}

func validateFilePath(name string) error {
	if err := nonEmpty(name); err != nil {
		return err
	}
	info, err := os.Stat(expandTilde(name))
	if err != nil {
		return fmt.Errorf("no file at %s", name)
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a directory", name)
	}
	return nil
}

// confirmKeyAddedFn waits until the new key is on the repository. Tests replace it.
var confirmKeyAddedFn = func(ctx context.Context) error {
	added := true
	err := ui.NewForm(huh.NewGroup(
		huh.NewConfirm().Title("Is the key on the repository?").Affirmative("Yes, go on").Negative("Stop").Value(&added),
	)).RunWithContext(ctx)
	if err == nil && !added {
		return huh.ErrUserAborted
	}
	return err
}

// NewArgoCDKey makes a key for Argo CD to read the repository with, waits until the operator added it
// there, and returns its path.
func NewArgoCDKey(ctx context.Context, clusterName, repoURL string) (string, error) {
	path := "~/.ssh/" + configpkg.ClusterKeyName(clusterName, "argocd")
	if foundKey(path, "") != "" {
		path = freeKeyPath(path)
	}
	title := configpkg.DeployKeyTitle(path, clusterName, "argocd")
	authorizedKey, err := createDeployKey(path, title)
	if err != nil {
		return "", err
	}

	step := deployKeysStep(repoURL, []newDeployKey{{name: title, authorizedKey: authorizedKey}})
	fmt.Fprintln(os.Stderr, ui.RenderSteps([]ui.Step{*step}))
	if err := confirmKeyAddedFn(ctx); err != nil {
		return "", err
	}
	return expandTilde(path), nil
}
