// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kubernetes

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"time"

	veleroV1 "github.com/vmware-tanzu/velero/pkg/apis/velero/v1"
	"github.com/vmware-tanzu/velero/pkg/label"
	appsV1 "k8s.io/api/apps/v1"
	coreV1 "k8s.io/api/core/v1"
	k8sAPIErrors "k8s.io/apimachinery/pkg/api/errors"
	metaV1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/constants"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
	"github.com/Obmondo/clusteraid/pkg/utils/progress"
)

// Velero copies a disk's files back only into a running pod from the backup, one that has Velero's own
// init container. So the restore brings such pods, changed on their way in: only the init container and
// the disks are left of them. They have no labels a controller could adopt them by, and they're deleted
// before any app starts.

const (
	veleroNodeAgent = "node-agent"

	// veleroPVCNameAnnotation is on a PodVolumeBackup of a PersistentVolumeClaim's disk. Other volumes,
	// such as an emptyDir, have none.
	veleroPVCNameAnnotation = "velero.io/pvc-name"

	// veleroWaitContainer waits in the pod until the files are there.
	veleroWaitContainer = "restore-wait"

	// heldPodName stands in for every pod of a namespace that receives no files. Velero restores the
	// first, and finds that the rest exist already.
	heldPodName = "clusteraid-not-started"
)

var (
	// veleroCleanUpWait is how long the init container gets to remove Velero's own files from the disk.
	veleroCleanUpWait = time.Minute
	// veleroPodsGoneWait is how long the pods get to go.
	veleroPodsGoneWait = 5 * time.Minute
)

// copiedDisk is the disk a file copy is of, as namespace/name, or "" when it isn't one.
func copiedDisk(fileCopy *veleroV1.PodVolumeBackup) string {
	name := fileCopy.Annotations[veleroPVCNameAnnotation]
	if name == "" {
		return ""
	}
	return fileCopy.Spec.Pod.Namespace + "/" + name
}

// listFileCopies lists what the backup copied file by file, of the pods that have a disk among it.
func listFileCopies(ctx context.Context, clusterClient client.Client, backupName string) ([]veleroV1.PodVolumeBackup, error) {
	fileCopies := &veleroV1.PodVolumeBackupList{}
	err := clusterClient.List(ctx, fileCopies, client.InNamespace(constants.NamespaceVelero),
		client.MatchingLabels{veleroV1.BackupNameLabel: label.GetValidName(backupName)})
	if err != nil {
		return nil, fmt.Errorf("listing the file copies in %s: %w", backupName, err)
	}

	withDisk := map[string]bool{}
	pod := func(fileCopy veleroV1.PodVolumeBackup) string {
		return fileCopy.Spec.Pod.Namespace + "/" + fileCopy.Spec.Pod.Name
	}
	for _, fileCopy := range fileCopies.Items {
		if copiedDisk(&fileCopy) != "" {
			withDisk[pod(fileCopy)] = true
		}
	}
	return slices.DeleteFunc(fileCopies.Items, func(fileCopy veleroV1.PodVolumeBackup) bool {
		return !withDisk[pod(fileCopy)]
	}), nil
}

// nodeAgentRuns reports whether the cluster has Velero's node agent, which copies the files, and waits
// until it's ready.
func nodeAgentRuns(ctx context.Context, clusterClient client.Client) (bool, error) {
	key := client.ObjectKey{Namespace: constants.NamespaceVelero, Name: veleroNodeAgent}
	installed := false
	err := wait.PollUntilContextTimeout(ctx, veleroPollInterval, veleroSyncWait, true, func(ctx context.Context) (bool, error) {
		agent := &appsV1.DaemonSet{}
		err := clusterClient.Get(ctx, key, agent)
		if k8sAPIErrors.IsNotFound(err) {
			installed = false
			return true, nil
		}
		if err != nil {
			slog.WarnContext(ctx, "Couldn't read Velero's node agent. Trying again", logger.Error(err))
			return false, nil
		}
		installed = true
		return agent.Status.NumberReady > 0, nil
	})
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return false, fmt.Errorf("the node agent of Velero, which copies disks back file by file, isn't running after %s",
			progress.FormatDuration(veleroSyncWait))
	}
	return installed, nil
}

// podModifiers are Velero's resource modifiers: https://velero.io/docs/v1.18/restore-resource-modifiers
type podModifiers struct {
	Version string            `json:"version"`
	Rules   []podModifierRule `json:"resourceModifierRules"`
}

type podModifierRule struct {
	Conditions podConditions `json:"conditions"`
	Patches    []podPatch    `json:"patches"`
}

type podConditions struct {
	GroupResource     string     `json:"groupResource"`
	Namespaces        []string   `json:"namespaces,omitempty"`
	ResourceNameRegex string     `json:"resourceNameRegex,omitempty"`
	Matches           []podMatch `json:"matches,omitempty"`
}

type podMatch struct {
	Path  string `json:"path"`
	Value string `json:"value"`
}

type podPatch struct {
	Operation string `json:"operation"`
	From      string `json:"from,omitempty"`
	Path      string `json:"path"`
	// Value is JSON.
	Value string `json:"value,omitempty"`
}

// renderPodModifiers writes the rules that leave of a restored pod only what receives the files.
//
// Velero applies the rules in order, each to the pod as the ones before left it, and creates a pod
// even when a rule fails. So the first one takes everything away, with changes that can't fail, and
// the later ones put back what is needed. Until the last one, the pod's own spec is in /replaced.
func renderPodModifiers(fileCopies []veleroV1.PodVolumeBackup) (string, error) {
	held, err := json.Marshal(coreV1.PodSpec{
		SchedulingGates: []coreV1.PodSchedulingGate{{Name: "clusteraid.obmondo.com/not-started"}},
		Containers:      []coreV1.Container{{Name: "none", Image: "none", SecurityContext: restrictedContainer()}},
	})
	if err != nil {
		return "", fmt.Errorf("rendering the pod that's held back: %w", err)
	}

	everyPod := podConditions{GroupResource: "pods"}
	rules := []podModifierRule{{Conditions: everyPod, Patches: []podPatch{
		{Operation: "move", From: "/spec", Path: "/replaced"},
		{Operation: "add", Path: "/spec", Value: string(held)},
		{Operation: "add", Path: "/metadata/name", Value: `"` + heldPodName + `"`},
		{Operation: "add", Path: "/metadata/labels", Value: "{}"},
		{Operation: "add", Path: "/metadata/annotations", Value: "{}"},
	}}}
	// The next rules copy these, and a copy of what isn't there fails.
	for _, field := range []podPatch{
		{Path: "/replaced/securityContext", Value: "{}"},
		{Path: "/replaced/nodeSelector", Value: "{}"},
		{Path: "/replaced/tolerations", Value: "[]"},
		{Path: "/replaced/affinity", Value: "{}"},
		{Path: "/replaced/affinity/nodeAffinity", Value: "{}"},
	} {
		rules = append(rules, podModifierRule{Conditions: everyPod, Patches: []podPatch{
			{Operation: "test", Path: field.Path, Value: "null"},
			{Operation: "add", Path: field.Path, Value: field.Value},
		}})
	}

	receivers, err := receivingPods(fileCopies)
	if err != nil {
		return "", err
	}
	rules = append(rules, receivers...)
	rules = append(rules, podModifierRule{Conditions: everyPod, Patches: []podPatch{{Operation: "remove", Path: "/replaced"}}})

	rendered, err := yaml.Marshal(podModifiers{Version: "v1", Rules: rules})
	return string(rendered), err
}

// receivingPods has a rule for each pod that receives files: Velero's init container, the volumes it
// mounts, and where the pod may run, since that decides where its disks are made.
func receivingPods(fileCopies []veleroV1.PodVolumeBackup) ([]podModifierRule, error) {
	type podName struct{ namespace, name string }
	var pods []podName
	volumes := map[podName][]coreV1.Volume{}
	for i := range fileCopies {
		fileCopy := &fileCopies[i]
		pod := podName{fileCopy.Spec.Pod.Namespace, fileCopy.Spec.Pod.Name}
		if volumes[pod] == nil {
			pods = append(pods, pod)
		}
		source := coreV1.VolumeSource{EmptyDir: &coreV1.EmptyDirVolumeSource{}}
		if claim := fileCopy.Annotations[veleroPVCNameAnnotation]; claim != "" {
			source = coreV1.VolumeSource{PersistentVolumeClaim: &coreV1.PersistentVolumeClaimVolumeSource{ClaimName: claim}}
		}
		volumes[pod] = append(volumes[pod], coreV1.Volume{Name: fileCopy.Spec.Volume, VolumeSource: source})
	}

	var rules []podModifierRule
	for _, pod := range pods {
		spec, err := json.Marshal(receivingPodSpec(volumes[pod]))
		if err != nil {
			return nil, fmt.Errorf("rendering the pod that receives the files of %s/%s: %w", pod.namespace, pod.name, err)
		}
		rules = append(rules, podModifierRule{
			Conditions: podConditions{
				GroupResource: "pods", Namespaces: []string{pod.namespace},
				ResourceNameRegex: "^" + regexp.QuoteMeta(pod.name) + "$",
				Matches:           []podMatch{{Path: "/spec/initContainers/0/name", Value: veleroWaitContainer}},
			},
			Patches: []podPatch{
				{Operation: "add", Path: "/spec", Value: string(spec)},
				{Operation: "add", Path: "/spec/initContainers", Value: "[]"},
				{Operation: "move", From: "/replaced/initContainers/0", Path: "/spec/initContainers/0"},
				{Operation: "copy", From: "/spec/initContainers/0/image", Path: "/spec/containers/0/image"},
				{Operation: "copy", From: "/replaced/securityContext", Path: "/spec/securityContext"},
				{Operation: "copy", From: "/replaced/nodeSelector", Path: "/spec/nodeSelector"},
				{Operation: "copy", From: "/replaced/tolerations", Path: "/spec/tolerations"},
				{Operation: "copy", From: "/replaced/affinity/nodeAffinity", Path: "/spec/affinity/nodeAffinity"},
				{Operation: "add", Path: "/metadata/name", Value: `"` + pod.name + `"`},
			},
		})
	}
	return rules, nil
}

// receivingPodSpec is the pod without Velero's init container. Its own container mounts nothing, and
// ends at once.
func receivingPodSpec(volumes []coreV1.Volume) coreV1.PodSpec {
	return coreV1.PodSpec{
		Containers: []coreV1.Container{{
			Name: "done", Image: "none", Command: []string{"/velero", "version", "--client-only"},
			SecurityContext: restrictedContainer(),
		}},
		Volumes:                       volumes,
		Affinity:                      &coreV1.Affinity{},
		RestartPolicy:                 coreV1.RestartPolicyNever,
		AutomountServiceAccountToken:  ptr.To(false),
		TerminationGracePeriodSeconds: ptr.To(int64(0)),
	}
}

// restrictedContainer has what a namespace with the restricted pod security standard asks for.
func restrictedContainer() *coreV1.SecurityContext {
	return &coreV1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &coreV1.Capabilities{Drop: []coreV1.Capability{"ALL"}},
		RunAsNonRoot:             ptr.To(true),
		RunAsUser:                ptr.To(int64(1000)),
		SeccompProfile:           &coreV1.SeccompProfile{Type: coreV1.SeccompProfileTypeRuntimeDefault},
	}
}

// addFileCopies has the restore bring the pods that receive the files.
func addFileCopies(
	ctx context.Context, clusterClient client.Client, restore *veleroV1.Restore, fileCopies []veleroV1.PodVolumeBackup,
) error {
	rules, err := renderPodModifiers(fileCopies)
	if err != nil {
		return err
	}
	modifiers := &coreV1.ConfigMap{
		ObjectMeta: metaV1.ObjectMeta{Name: restore.Name, Namespace: constants.NamespaceVelero},
		Data:       map[string]string{"modifiers.yaml": rules},
	}
	err = clusterClient.Create(ctx, modifiers)
	if k8sAPIErrors.IsAlreadyExists(err) {
		err = clusterClient.Update(ctx, modifiers)
	}
	if err != nil {
		return fmt.Errorf("saving how Velero changes the pods in %s: %w", restore.Name, err)
	}

	restore.Spec.IncludedResources = append(slices.Clone(restore.Spec.IncludedResources), "pods")
	restore.Spec.ResourceModifier = &coreV1.TypedLocalObjectReference{Kind: "ConfigMap", Name: modifiers.Name}
	return nil
}

// restoresFiles reports whether the restore brings pods that receive files.
func restoresFiles(restore *veleroV1.Restore) bool { return restore.Spec.ResourceModifier != nil }

func ofRestore(restoreName string) client.MatchingLabels {
	return client.MatchingLabels{veleroV1.RestoreNameLabel: label.GetValidName(restoreName)}
}

// removeRestoredPods deletes the pods the restore brought, and waits until they're gone: while one is
// there, an app's own pod of that name can't start.
func removeRestoredPods(ctx context.Context, clusterClient client.Client, restore *veleroV1.Restore) error {
	if !restoresFiles(restore) {
		return nil
	}
	if restore.Status.Phase == veleroV1.RestorePhaseCompleted {
		waitForCleanUp(ctx, clusterClient, restore.Name)
	}

	var left []string
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, veleroPollInterval, veleroPodsGoneWait, true, func(ctx context.Context) (bool, error) {
		pods := &coreV1.PodList{}
		if lastErr = clusterClient.List(ctx, pods, ofRestore(restore.Name)); lastErr != nil {
			return false, nil
		}
		left = nil
		for i := range pods.Items {
			pod := &pods.Items[i]
			left = append(left, pod.Namespace+"/"+pod.Name)
			err := clusterClient.Delete(ctx, pod, client.GracePeriodSeconds(0), client.Preconditions{UID: &pod.UID})
			if client.IgnoreNotFound(err) != nil {
				lastErr = err
			}
		}
		return len(left) == 0, nil
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("the pods Velero restored the disks through couldn't be deleted (%s): %w",
			strings.Join(left, ", "), firstError(lastErr, err))
	}
	return nil
}

func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// waitForCleanUp gives the init containers the time to remove the .velero folder from the disks. An
// app may trip over it, but the data is back either way.
func waitForCleanUp(ctx context.Context, clusterClient client.Client, restoreName string) {
	err := wait.PollUntilContextTimeout(ctx, veleroPollInterval, veleroCleanUpWait, true, func(ctx context.Context) (bool, error) {
		pods := &coreV1.PodList{}
		if err := clusterClient.List(ctx, pods, ofRestore(restoreName)); err != nil {
			return false, nil //nolint:nilerr // The next look may work.
		}
		return !slices.ContainsFunc(pods.Items, func(pod coreV1.Pod) bool {
			return slices.ContainsFunc(pod.Status.InitContainerStatuses, func(status coreV1.ContainerStatus) bool {
				return status.Name == veleroWaitContainer && status.State.Terminated == nil
			})
		}), nil
	})
	if err != nil {
		slog.WarnContext(ctx, "Some restored disks may still have Velero's .velero folder", slog.String("restore-name", restoreName))
	}
}

// listFileRestores lists how far each file copy is.
func listFileRestores(ctx context.Context, clusterClient client.Client, restoreName string) ([]veleroV1.PodVolumeRestore, error) {
	fileRestores := &veleroV1.PodVolumeRestoreList{}
	err := clusterClient.List(ctx, fileRestores, client.InNamespace(constants.NamespaceVelero), ofRestore(restoreName))
	if err != nil {
		return nil, fmt.Errorf("listing the file restores of %s: %w", restoreName, err)
	}
	return fileRestores.Items, nil
}

func fileRestoreDone(fileRestore veleroV1.PodVolumeRestore) bool {
	return fileRestore.Status.Phase == veleroV1.PodVolumeRestorePhaseCompleted
}

// missingFiles names the disks that were copied file by file and didn't come back. Velero calls a
// restore complete when it had no errors, even if it skipped one.
func missingFiles(
	ctx context.Context, clusterClient client.Client, restoreName string, fileCopies []veleroV1.PodVolumeBackup,
) ([]string, error) {
	if len(fileCopies) == 0 {
		return nil, nil
	}
	fileRestores, err := listFileRestores(ctx, clusterClient, restoreName)
	if err != nil {
		return nil, err
	}

	var missing []string
	for i := range fileCopies {
		fileCopy := &fileCopies[i]
		disk := copiedDisk(fileCopy)
		wasEmpty := fileCopy.Status.Phase == veleroV1.PodVolumeBackupPhaseCompleted && fileCopy.Status.SnapshotID == ""
		if disk == "" || wasEmpty {
			continue
		}
		done := slices.ContainsFunc(fileRestores, func(fileRestore veleroV1.PodVolumeRestore) bool {
			return fileRestoreDone(fileRestore) && fileRestore.Spec.Volume == fileCopy.Spec.Volume &&
				fileRestore.Spec.Pod.Namespace == fileCopy.Spec.Pod.Namespace && fileRestore.Spec.Pod.Name == fileCopy.Spec.Pod.Name
		})
		if done {
			continue
		}

		// The restore leaves out the disks of CloudNativePG's databases, which have their own backups.
		key := client.ObjectKey{Namespace: fileCopy.Spec.Pod.Namespace, Name: fileCopy.Annotations[veleroPVCNameAnnotation]}
		err := clusterClient.Get(ctx, key, &coreV1.PersistentVolumeClaim{})
		if k8sAPIErrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("looking for the disk %s: %w", disk, err)
		}
		missing = append(missing, disk)
	}
	slices.Sort(missing)
	return slices.Compact(missing), nil
}

// fileRestoreNote says how many disks have their files back, or "" when none is under way.
func fileRestoreNote(fileRestores []veleroV1.PodVolumeRestore) string {
	if len(fileRestores) == 0 {
		return ""
	}
	done := 0
	for _, fileRestore := range fileRestores {
		if fileRestoreDone(fileRestore) {
			done++
		}
	}
	return fmt.Sprintf("Copying the files: %d of %d volumes done", done, len(fileRestores))
}
