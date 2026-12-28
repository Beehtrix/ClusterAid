// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"k8c.io/kubeone/pkg/executor"
	coreV1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/cloud/hetzner"
	"github.com/Obmondo/clusteraid/pkg/config"
	"github.com/Obmondo/clusteraid/pkg/globals"
	"github.com/Obmondo/clusteraid/pkg/utils"
	"github.com/Obmondo/clusteraid/pkg/utils/logger"
)

//go:embed etcd_restore.sh
var etcdRestoreScript string

// nodeShell runs the functions of etcd_restore.sh on one node.
type nodeShell interface {
	run(function string, variables map[string]string, stdin io.Reader) (string, error)
	Close() error
}

type sshNodeShell struct{ connection executor.Interface }

func (s sshNodeShell) run(function string, variables map[string]string, stdin io.Reader) (string, error) {
	var stdout, stderr bytes.Buffer
	_, err := s.connection.POpen(nodeCommand(function, variables), stdin, &stdout, &stderr)
	if err != nil {
		return "", nodeError(stderr.String(), err)
	}
	return stdout.String(), nil
}

func (s sshNodeShell) Close() error { return s.connection.Close() }

// nodeCommand is the shell command for one function. The script goes in the command, so standard
// input stays free for a file.
func nodeCommand(function string, variables map[string]string) string {
	var script strings.Builder
	for name, value := range variables {
		script.WriteString(name + "=" + utils.ShellQuote(value) + "\n")
	}
	script.WriteString(etcdRestoreScript + "\n" + function + "\n")
	return "bash -c " + utils.ShellQuote(script.String())
}

// nodeError prefers what the script said to the exit status.
func nodeError(stderr string, err error) error {
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if last := lines[len(lines)-1]; last != "" {
		return errors.New(last)
	}
	return err
}

// controlPlaneNode is a control-plane server of the cluster, and what's on its disk.
type controlPlaneNode struct {
	name, address string
	// off and powerKnown are what the provider says about the server.
	off, powerKnown bool

	// shell is nil when the server doesn't answer over SSH.
	shell nodeShell
	// fingerprint is of the SSH host key the server answered with.
	fingerprint string

	// etcd is nil when the disk doesn't hold what a control-plane node needs.
	etcd   *etcdMember
	quorum string
	// plan is what an earlier run restored on this node, or nil.
	plan *etcdRestorePlan
	// back is set once an earlier run finished this node.
	back bool
}

// etcdMember is what etcd's static pod says about a node's member.
type etcdMember struct {
	manifest                      string
	name, peerURL, dataDir, image string
}

// Tests replace these.
var (
	controlPlaneNodesFn = controlPlaneNodes
	keepAPIAddressFn    = func(ctx context.Context, addresses []string) error {
		provider, ok := globals.CloudProvider.(*hetzner.Hetzner)
		if !ok {
			return nil
		}
		return provider.KeepFailoverIPOn(ctx, addresses)
	}
)

// controlPlaneNodes lists the control-plane servers and connects to the ones that answer.
func controlPlaneNodes(ctx context.Context) ([]*controlPlaneNode, error) {
	provider, ok := globals.CloudProvider.(*hetzner.Hetzner)
	if !ok {
		return nil, errors.New("the cloud provider isn't Hetzner")
	}
	servers, err := provider.ControlPlaneServers(ctx, config.ParsedGeneralConfig.Cluster.Name)
	if err != nil {
		return nil, err
	}

	var nodes []*controlPlaneNode
	for _, server := range servers {
		node := &controlPlaneNode{name: server.Name, address: server.PublicIP, off: server.Off, powerKnown: server.PowerKnown}
		nodes = append(nodes, node)
		if server.Off {
			continue
		}
		connection, err := provider.ConnectToControlPlaneServer(ctx, server)
		if err != nil {
			slog.WarnContext(ctx, "Couldn't connect to a control-plane server", slog.String("server", server.Name), logger.Error(err))
			continue
		}
		node.shell, node.fingerprint = sshNodeShell{connection}, connection.Fingerprint
	}
	return nodes, nil
}

// inspect reads what's on the node. It changes nothing.
func (n *controlPlaneNode) inspect() error {
	output, err := n.shell.run("inspect", nil, nil)
	if err != nil {
		return err
	}
	found := map[string]string{}
	for _, line := range strings.Split(output, "\n") {
		if name, value, ok := strings.Cut(line, "="); ok {
			found[name] = strings.TrimSpace(value)
		}
	}
	n.quorum, n.back = found["quorum"], found["back"] != ""

	if found["missing"] == "" && found["manifest"] != "" {
		manifest, err := base64.StdEncoding.DecodeString(found["manifest"])
		if err != nil {
			return fmt.Errorf("reading etcd's manifest: %w", err)
		}
		if n.etcd, err = parseEtcdMember(string(manifest)); err != nil {
			return err
		}
	}
	if found["restored"] == "" || found["plan"] == "" {
		return nil
	}
	plan, err := base64.StdEncoding.DecodeString(found["plan"])
	if err != nil {
		return fmt.Errorf("reading the earlier run's plan: %w", err)
	}
	n.plan = &etcdRestorePlan{}
	if err := json.Unmarshal(plan, n.plan); err != nil {
		return fmt.Errorf("reading the earlier run's plan: %w", err)
	}
	return nil
}

func parseEtcdMember(manifest string) (*etcdMember, error) {
	pod := &coreV1.Pod{}
	if err := yaml.Unmarshal([]byte(manifest), pod); err != nil {
		return nil, fmt.Errorf("parsing etcd's manifest: %w", err)
	}
	if len(pod.Spec.Containers) == 0 {
		return nil, errors.New("etcd's manifest has no container")
	}
	container := pod.Spec.Containers[0]
	flag := func(name string) string {
		for _, argument := range slices.Concat(container.Command, container.Args) {
			if value, ok := strings.CutPrefix(argument, "--"+name+"="); ok {
				return value
			}
		}
		return ""
	}
	member := &etcdMember{
		manifest: manifest, image: container.Image, name: flag("name"),
		peerURL: flag("initial-advertise-peer-urls"), dataDir: strings.TrimRight(flag("data-dir"), "/"),
	}
	if member.name == "" || member.peerURL == "" || member.dataDir == "" || member.image == "" {
		return nil, errors.New("etcd's manifest doesn't say its name, peer URL, data directory and image")
	}
	return member, nil
}

var (
	initialClusterLine      = regexp.MustCompile(`(?m)^(\s*- )["']?--initial-cluster=.*$`)
	initialClusterStateLine = regexp.MustCompile(`(?m)^\s*- ["']?--initial-cluster-state=.*\n`)
)

// joiningManifest is the member's manifest, set to join a running cluster.
func (m etcdMember) joiningManifest(initialCluster string) (string, error) {
	manifest := initialClusterStateLine.ReplaceAllString(m.manifest, "")
	if len(initialClusterLine.FindAllString(manifest, -1)) != 1 {
		return "", errors.New("etcd's manifest has no --initial-cluster to change")
	}
	return initialClusterLine.ReplaceAllString(manifest,
		"${1}--initial-cluster="+initialCluster+"\n${1}--initial-cluster-state=existing"), nil
}

// etcdMemberList is what `etcdctl member list` prints as JSON.
type etcdMemberList struct {
	Members []struct {
		ID        uint64   `json:"ID"`
		Name      string   `json:"name"`
		PeerURLs  []string `json:"peerURLs"`
		IsLearner bool     `json:"isLearner"`
	} `json:"members"`
}

// find returns a node's member ID, as etcdctl takes it, or "" when the cluster doesn't have it.
func (l etcdMemberList) find(member etcdMember) (id string, learner bool) {
	for _, listed := range l.Members {
		if slices.Contains(listed.PeerURLs, member.peerURL) {
			return fmt.Sprintf("%x", listed.ID), listed.IsLearner
		}
	}
	return "", false
}

// initialCluster lists every member for one that joins. A member that hasn't started has no name yet.
func (l etcdMemberList) initialCluster(joining etcdMember) string {
	var members []string
	for _, listed := range l.Members {
		name := listed.Name
		if slices.Contains(listed.PeerURLs, joining.peerURL) {
			name = joining.name
		}
		for _, url := range listed.PeerURLs {
			members = append(members, name+"="+url)
		}
	}
	return strings.Join(members, ",")
}
