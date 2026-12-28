// Copyright 2026 Obmondo
// SPDX-License-Identifier: Apache-2.0

package core

import (
	"encoding/base64"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/publicsuffix"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/Obmondo/clusteraid/pkg/config"
)

var (
	// routeHosts finds the names in a Traefik route's rule, such as Host(`a.example.com`).
	routeHosts  = regexp.MustCompile(`Host(?:SNI)?\(([^)]*)\)`)
	quotedNames = regexp.MustCompile("[`\"]([^`\"]+)[`\"]")

	// base64Text finds what may be base64 with a name or a token in it.
	base64Text = regexp.MustCompile(`[A-Za-z0-9+/]{12,}={0,2}`)

	zonePattern = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

	// secretKeyName tells a credential in a Secret from its other settings.
	secretKeyName = regexp.MustCompile(`(?i)key|token|pass|secret|credential`)
)

const (
	domainFilterFlag = "--domain-filter="
	keyImage         = "image"

	// minTokenLength keeps short values, such as a region, from counting as a token.
	minTokenLength = 8
)

// objectHostnames are the names an object answers on: an Ingress, a Gateway API route or gateway, a
// Traefik route or a Certificate.
func objectHostnames(object *unstructured.Unstructured) []string {
	spec := table(object.Object, "spec")
	var names []string
	add := func(value any) {
		if name, _ := value.(string); name != "" && name != "*" {
			names = append(names, strings.ToLower(name))
		}
	}
	addAll := func(value any) {
		list, _ := value.([]any)
		for _, name := range list {
			add(name)
		}
	}

	switch object.GetKind() {
	case kindIngress:
		for _, rule := range tables(spec["rules"]) {
			add(rule["host"])
		}
		for _, tls := range tables(spec["tls"]) {
			addAll(tls["hosts"])
		}
	case "HTTPRoute", "GRPCRoute", "TLSRoute":
		addAll(spec["hostnames"])
	case "Gateway", "ListenerSet":
		for _, listener := range tables(spec["listeners"]) {
			add(listener["hostname"])
		}
	case kindIngressRoute, "IngressRouteTCP":
		for _, route := range tables(spec["routes"]) {
			match, _ := route["match"].(string)
			for _, name := range routeNames(match) {
				add(name)
			}
		}
	case kindCertificate:
		addAll(spec["dnsNames"])
	}
	return names
}

func routeNames(match string) []string {
	var names []string
	for _, hosts := range routeHosts.FindAllStringSubmatch(match, -1) {
		for _, name := range quotedNames.FindAllStringSubmatch(hosts[1], -1) {
			names = append(names, name[1])
		}
	}
	return names
}

// tables are the maps in a list.
func tables(value any) []map[string]any {
	list, _ := value.([]any)
	var found []map[string]any
	for _, item := range list {
		if item, ok := item.(map[string]any); ok {
			found = append(found, item)
		}
	}
	return found
}

// domainFilters are the zones an external-dns manages, from its flags.
func domainFilters(object *unstructured.Unstructured) []string {
	var zones []string
	walkStrings(object.Object, func(text string) {
		if zone, found := strings.CutPrefix(text, domainFilterFlag); found && zone != "" {
			zones = append(zones, zone)
		}
	})
	return zones
}

// liveZones are the DNS zones of the live cluster's names: the ones its settings name, and for any
// other name the domain it was registered under. The longest come first.
func liveZones(live *config.GeneralConfig, hostnames, filters []string) []string {
	var zones []string
	add := func(zone string) {
		if zone = strings.ToLower(strings.Trim(zone, ".")); zone != "" && !slices.Contains(zones, zone) {
			zones = append(zones, zone)
		}
	}
	if acme := live.Cluster.ACMEDNS01; acme != nil {
		filters = append(slices.Clone(filters), acme.DNSZones...)
	}
	for _, zone := range filters {
		add(zone)
	}
	for _, name := range append(slices.Clone(hostnames), liveHostnames(live)...) {
		name = strings.ToLower(strings.TrimPrefix(name, "*."))
		inside := strings.HasSuffix(name, ".svc") || strings.HasSuffix(name, ".cluster.local")
		if inside || !strings.Contains(name, ".") {
			continue
		}
		if slices.ContainsFunc(zones, func(zone string) bool { return inZone(name, zone) }) {
			continue
		}
		registered, err := publicsuffix.EffectiveTLDPlusOne(name)
		if err != nil {
			registered = name
		}
		add(registered)
	}
	slices.SortStableFunc(zones, func(a, b string) int { return len(b) - len(a) })
	return zones
}

// inZone reports whether the name is the zone's, or below it.
func inZone(name, zone string) bool { return name == zone || strings.HasSuffix(name, "."+zone) }

// copyZoneProblem says why the copy can't use the zone, or "".
func copyZoneProblem(zone string, live []string) string {
	if _, err := publicsuffix.EffectiveTLDPlusOne(zone); err != nil || !zonePattern.MatchString(zone) {
		return "write a DNS zone, such as copy.example.net"
	}
	for _, each := range live {
		switch {
		case zone == each:
			return "that's the live cluster's zone"
		case inZone(zone, each):
			return "it's in the live cluster's zone " + each
		case inZone(each, zone):
			return "the live cluster's zone " + each + " is in it"
		}
	}
	return ""
}

// zoneIndex is where the zone starts in lowercase text, as a name of its own or as the end of one, or -1.
func zoneIndex(text, zone string, from int) int {
	isName := func(at int) bool {
		return at >= 0 && at < len(text) &&
			(text[at] == '_' || (text[at] >= 'a' && text[at] <= 'z') || (text[at] >= '0' && text[at] <= '9'))
	}
	for {
		found := strings.Index(text[from:], zone)
		if found < 0 {
			return -1
		}
		start, end := from+found, from+found+len(zone)
		goesOnBefore := isName(start-1) || (start > 0 && text[start-1] == '-')
		goesOnAfter := isName(end) || (end < len(text) && text[end] == '.' && isName(end+1))
		if !goesOnBefore && !goesOnAfter {
			return start
		}
		from = start + 1
	}
}

// toCopyZone moves every live name in text to the copy's zone: keycloak.example.com becomes
// keycloak.copy.example.net.
func toCopyZone(text string, live []string, zone string) string {
	for _, from := range live {
		var moved strings.Builder
		lower, at := asciiLower(text), 0
		for start := zoneIndex(lower, from, at); start >= 0; start = zoneIndex(lower, from, at) {
			moved.WriteString(text[at:start] + zone)
			at = start + len(from)
		}
		moved.WriteString(text[at:])
		text = moved.String()
	}
	return text
}

// asciiLower keeps every byte where it is, which strings.ToLower doesn't for all of Unicode.
func asciiLower(text string) string {
	lower := []byte(text)
	for i, char := range lower {
		if char >= 'A' && char <= 'Z' {
			lower[i] = char + 'a' - 'A'
		}
	}
	return string(lower)
}

// readings are the text, and what it says once it's decoded from a URL or from base64.
func readings(text string) []string {
	all := []string{text}
	if decoded, err := url.PathUnescape(text); err == nil && decoded != text {
		all = append(all, decoded)
	}
	for _, encoded := range base64Text.FindAllString(text, -1) {
		if decoded, err := decodeBase64(encoded); err == nil && utf8.ValidString(decoded) {
			all = append(all, decoded)
		}
	}
	return all
}

func decodeBase64(text string) (string, error) {
	decoded, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(strings.TrimSpace(text), "="))
	return string(decoded), err
}

// liveMarks is what must not be in anything the copy runs.
type liveMarks struct {
	zones, buckets []string
	tokens         []liveToken
}

type liveToken struct{ name, value string }

func (l *liveMarks) addToken(name, value string) {
	if value = strings.TrimSpace(value); len(value) >= minTokenLength {
		l.tokens = append(l.tokens, liveToken{name, value})
	}
}

func (l *liveMarks) addSecret(secret drillSecret, what string) {
	for key, value := range secret.data {
		if secretKeyName.MatchString(key) {
			l.addToken(what+" of "+secret.namespace+"/"+secret.name, value)
		}
	}
}

// leftIn names what of the live cluster is still in the text: a name in one of its zones, one of its
// buckets, or one of its tokens. It never gives a token's value.
func (l liveMarks) leftIn(text string) []string {
	var left []string
	for _, reading := range readings(text) {
		lower := asciiLower(reading)
		for _, zone := range l.zones {
			if zoneIndex(lower, zone, 0) >= 0 || strings.Contains(lower, strings.ReplaceAll(zone, ".", `\.`)) {
				left = append(left, "a name in the live zone "+zone)
			}
		}
		for _, bucket := range l.buckets {
			if containsHostname(reading, bucket) {
				left = append(left, "the live bucket "+bucket)
			}
		}
		for _, token := range l.tokens {
			if strings.Contains(reading, token.value) {
				left = append(left, "the live "+token.name)
			}
		}
	}
	slices.Sort(left)
	return slices.Compact(left)
}

func walkStrings(value any, visit func(string)) {
	switch value := value.(type) {
	case string:
		visit(value)
	case []any:
		for _, item := range value {
			walkStrings(item, visit)
		}
	case map[string]any:
		for _, item := range value {
			walkStrings(item, visit)
		}
	}
}

// containersOf are the containers of a workload, or nil.
func containersOf(object *unstructured.Unstructured) []map[string]any {
	spec := podSpec(object)
	return append(tables(spec["initContainers"]), tables(spec["containers"])...)
}

// moveObject moves the live names in an object to the copy's zone. A container's image stays: the
// nodes pull it from where the live ones do.
func moveObject(object *unstructured.Unstructured, live []string, zone string) {
	containers := containersOf(object)
	images := make([]any, len(containers))
	for i, container := range containers {
		images[i] = container[keyImage]
	}
	moveNames(object.Object, live, zone)
	for i, container := range containers {
		if images[i] != nil {
			container[keyImage] = images[i]
		}
	}
}

func moveNames(value any, live []string, zone string) any {
	switch value := value.(type) {
	case string:
		return toCopyZone(value, live, zone)
	case []any:
		for i := range value {
			value[i] = moveNames(value[i], live, zone)
		}
	case map[string]any:
		for key, item := range value {
			value[key] = moveNames(item, live, zone)
		}
	}
	return value
}

// textWithoutImages is the object as YAML without its containers' images, which may name a live registry.
func textWithoutImages(object *unstructured.Unstructured) (string, error) {
	object = object.DeepCopy()
	for _, container := range containersOf(object) {
		delete(container, keyImage)
	}
	text, err := yaml.Marshal(object.Object)
	return string(text), err
}
