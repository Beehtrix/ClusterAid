// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/util/version"
)

// Tests replace these.
var (
	osRelease = "/proc/sys/kernel/osrelease"
	selfMaps  = "/proc/self/maps"
)

// minCiliumVersion is the oldest kernel Cilium starts on, apart from RHEL 8.10's 4.18, which has
// what Cilium needs backported : https://docs.cilium.io/en/stable/operations/system_requirements/
const minCiliumVersion = "5.10"

// CheckCilium says when this machine's kernel is too old for Cilium. The agent would stop as it
// starts, and the node never get Ready.
func CheckCilium() error {
	content, err := os.ReadFile(osRelease)
	if err != nil {
		return fmt.Errorf("reading the kernel's version: %w", err)
	}
	release := strings.TrimSpace(string(content))
	running, err := version.ParseGeneric(release)
	if err != nil {
		return fmt.Errorf("parsing the kernel's version %q: %w", release, err)
	}
	if running.AtLeast(version.MustParseGeneric(minCiliumVersion)) || strings.Contains(release, ".el8_10") {
		return nil
	}
	return fmt.Errorf("this machine runs kernel %s, and Cilium, the cluster's network, needs %s or later: "+
		"upgrade its operating system, or set cloud.local.network to kube-router", release, minCiliumVersion)
}

// tcmallocAddressBits is how many bits an address must have for tcmalloc, Envoy's memory allocator,
// which tags addresses up there. Without them Envoy crashes as it starts.
const tcmallocAddressBits = 46

// RunsEnvoy reports whether Envoy can run on this machine's kernel. It can't on an arm64 kernel
// built for 39-bit addresses, like Raspberry Pi OS's : https://github.com/envoyproxy/envoy/issues/23339
// The kernel puts a program's stack near its highest address, so this program's own tells.
func RunsEnvoy() bool {
	maps, err := os.ReadFile(selfMaps)
	if err != nil {
		return true
	}
	for line := range strings.Lines(string(maps)) {
		start, _, _ := strings.Cut(line, "-")
		if address, err := strconv.ParseUint(start, 16, 64); err == nil && address >= 1<<tcmallocAddressBits {
			return true
		}
	}
	return false
}
