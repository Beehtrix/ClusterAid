// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package prompt

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/Obmondo/clusteraid/pkg/utils/hostkey"
)

// Tests replace it.
var scanHostKey = hostkey.Scan

// commonGitHosts is the set of hosts whose SSH server keys are
// already shipped in the embedded pkg/utils/git/templates/known_hosts
// (sourced from ArgoCD's argocd-ssh-known-hosts-cm). The prompt
// skips keyscan for these — the embedded entries cover them and a
// fresh scan would just produce a duplicate.
var commonGitHosts = map[string]bool{
	"github.com":        true,
	"gitlab.com":        true,
	"ssh.dev.azure.com": true,
	"bitbucket.org":     true,
}

// populateGitKnownHosts walks the kubeaid + kubeaid-config repo
// URLs the operator just supplied, runs ssh-keyscan on any
// SSH-form URL whose host isn't already covered by the embedded
// known_hosts, and appends the captured lines to cfg.GitKnownHosts
// for general.yaml.tmpl to render under git.knownHosts.
//
// Failures are non-fatal — printed as a warning so the operator
// can hand-populate git.knownHosts after the fact when the host
// is unreachable at prompt time.
func populateGitKnownHosts(cfg *PromptedConfig) {
	candidates := []string{
		cfg.KubeaidForkURL,
		cfg.KubeaidConfigForkURL,
	}

	seen := map[string]bool{}
	for _, raw := range candidates {
		host, port, err := parseHostPortFromGitURL(raw)
		if err != nil || host == "" {
			// HTTPS URL, empty, or unparseable — skip silently.
			// HTTPS doesn't need known_hosts; unparseable inputs
			// would have been caught by sshGitURL upstream.
			continue
		}
		if commonGitHosts[host] {
			continue
		}
		dedupeKey := fmt.Sprintf("%s:%d", host, port)
		if seen[dedupeKey] {
			continue
		}
		seen[dedupeKey] = true

		key, err := scanHostKey(context.Background(), host, port)
		if err != nil {
			fmt.Printf("  ⚠ Could not fetch SSH host key for %s: %v\n", dedupeKey, err)
			fmt.Printf("    Add the line manually to git.knownHosts in general.yaml.\n")
			continue
		}
		cfg.GitKnownHosts = append(cfg.GitKnownHosts, hostkey.Line(host, port, key))
		fmt.Printf("  Captured SSH host key for %s\n", dedupeKey)
	}
}

// parseHostPortFromGitURL extracts host + port from a Git URL.
// Returns ("", 0, nil) for HTTPS URLs (no SSH host to scan).
func parseHostPortFromGitURL(rawURL string) (host string, port int, err error) {
	rawURL = strings.TrimSpace(rawURL)

	// scheme://[user@]host[:port]/...
	if strings.Contains(rawURL, "://") {
		if strings.HasPrefix(rawURL, "https://") || strings.HasPrefix(rawURL, "http://") {
			return "", 0, nil
		}
		// strip scheme
		afterScheme := rawURL[strings.Index(rawURL, "://")+3:]
		// strip user@
		if at := strings.Index(afterScheme, "@"); at >= 0 {
			afterScheme = afterScheme[at+1:]
		}
		// take everything before first /
		hostPort := afterScheme
		if slash := strings.Index(afterScheme, "/"); slash >= 0 {
			hostPort = afterScheme[:slash]
		}
		if h, p, err := net.SplitHostPort(hostPort); err == nil {
			pn, _ := strconv.Atoi(p)
			return h, pn, nil
		}
		return hostPort, 22, nil
	}

	// scp-style: [user@]host:path  (always SSH, default port)
	rest := rawURL
	if at := strings.Index(rest, "@"); at >= 0 {
		rest = rest[at+1:]
	}
	if colon := strings.Index(rest, ":"); colon >= 0 {
		return rest[:colon], 22, nil
	}
	return "", 0, fmt.Errorf("unrecognized git URL form: %q", rawURL)
}

// addServerKnownHosts reads the SSH host key of each server that isn't in the known hosts yet, adds its
// line, and shows the fingerprints for the operator to compare. A server that doesn't answer only gets
// a warning: it can be added by hand.
func addServerKnownHosts(cfg *PromptedConfig) {
	port, err := strconv.Atoi(cfg.BareMetalSSHPort)
	if err != nil {
		return
	}

	var added, missed []string
	for _, address := range slices.Concat(cfg.BareMetalControlPlaneHosts, cfg.BareMetalWorkerHosts) {
		if known, err := hostkey.KnownKey(cfg.BareMetalKnownHosts, address, port); err == nil && known != nil {
			continue
		}
		key, err := scanHostKey(context.Background(), address, port)
		if err != nil {
			missed = append(missed, fmt.Sprintf("    %s: %v", address, err))
			continue
		}
		cfg.BareMetalKnownHosts = append(cfg.BareMetalKnownHosts, hostkey.Line(address, port, key))
		added = append(added, fmt.Sprintf("    %-20s %s", address, ssh.FingerprintSHA256(key)))
	}

	if len(added) > 0 {
		fmt.Println("  Saved the SSH host keys of your servers. Compare them if you want to be sure:")
		for _, line := range added {
			fmt.Println(line)
		}
		fmt.Println("  On a server, this shows its keys: cat /etc/ssh/ssh_host_*_key.pub | ssh-keygen -lf -")
	}
	if len(missed) > 0 {
		fmt.Println("  ⚠ Couldn't read the SSH host key of:")
		for _, line := range missed {
			fmt.Println(line)
		}
		fmt.Printf("    Before the bootstrap, add the output of `ssh-keyscan -p %d <address>` to knownHosts,\n", port)
		fmt.Println("    under the provider's ssh in general.yaml.")
	}
}
