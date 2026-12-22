// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package gateway

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
)

// edgeCommentRE matches one nginx comment: a `#` that starts a token (at the
// start of a line, or after whitespace, `;`, `{` or `}`) up to the end of the
// line. A `#` inside a word is part of the word to nginx; none of the configs
// read here quote one.
var edgeCommentRE = regexp.MustCompile(`(?m)(^|[ \t;{}])#.*$`)

// edgeLocationRE matches one `location` block at the start of a line: its
// modifier (none, =, ^~, ~ or ~*), its path or pattern, and its body. The
// location blocks of the bundled configs hold no nested braces.
var edgeLocationRE = regexp.MustCompile(`(?m)^[ \t]*location\s+(?:(=|\^~|~\*|~)\s+)?(\S+)\s*\{([^}]*)\}`)

type edgeLocation struct {
	modifier, path, body string
	re                   *regexp.Regexp // the compiled pattern of a regex location
}

// parseEdgeLocations reads the location blocks of an nginx config, comments
// stripped, in file order.
func parseEdgeLocations(config string) ([]edgeLocation, error) {
	config = edgeCommentRE.ReplaceAllString(config, "${1}")
	var out []edgeLocation
	for _, m := range edgeLocationRE.FindAllStringSubmatch(config, -1) {
		loc := edgeLocation{modifier: m[1], path: m[2], body: m[3]}
		switch loc.modifier {
		case "~", "~*":
			pattern := loc.path
			if loc.modifier == "~*" {
				pattern = "(?i)" + pattern
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				return nil, fmt.Errorf("location %s %s: %w", loc.modifier, loc.path, err)
			}
			loc.re = re
		}
		out = append(out, loc)
	}
	return out, nil
}

// selectEdgeLocation picks the location nginx serves uri from: an exact match
// first; else the longest prefix, which wins outright when it is ^~; else the
// first regex location (in file order) that matches; else that longest prefix.
// nil when no location covers uri.
func selectEdgeLocation(locs []edgeLocation, uri string) *edgeLocation {
	var longest *edgeLocation
	for i := range locs {
		l := &locs[i]
		switch l.modifier {
		case "=":
			if l.path == uri {
				return l
			}
		case "", "^~":
			if strings.HasPrefix(uri, l.path) && (longest == nil || len(l.path) > len(longest.path)) {
				longest = l
			}
		}
	}
	if longest != nil && longest.modifier == "^~" {
		return longest
	}
	for i := range locs {
		if l := &locs[i]; l.re != nil && l.re.MatchString(uri) {
			return l
		}
	}
	return longest
}

// checkEdgeReachesBackend refuses a config in which uri is not served by a
// location that proxies to upstream (a proxy_pass statement, not merely the
// word in a comment or a longer directive name).
func checkEdgeReachesBackend(config, upstream, uri string) error {
	locs, err := parseEdgeLocations(config)
	if err != nil {
		return err
	}
	loc := selectEdgeLocation(locs, uri)
	if loc == nil {
		return fmt.Errorf("no location covers %s", uri)
	}
	pass := regexp.MustCompile(`(?:\A|;)\s*proxy_pass\s+` + regexp.QuoteMeta(upstream) + `\s*;`)
	if !pass.MatchString(loc.body) {
		return fmt.Errorf("%s is served by `location %s %s`, which does not proxy_pass to %s", uri, loc.modifier, loc.path, upstream)
	}
	return nil
}

// runTokenProbeURIs are request paths under one run-token prefix: a subtree
// path for a prefix ending in a slash, else the path itself and one below it
// (runTokenPathAllowed reads "/mcp" as itself and /mcp/<slug>).
func runTokenProbeURIs(prefix string) []string {
	if strings.HasSuffix(prefix, "/") {
		return []string{prefix + "probe/path"}
	}
	return []string{prefix, prefix + "/probe"}
}

// The selection is nginx's, not a text search: each refused config names the
// path, and none of them routes it to the backend.
func TestEdgeLocationCheckSelectsAsNginxDoes(t *testing.T) {
	const uri = "/vault/v1/entries/x"
	for _, tc := range []struct {
		name, config string
		ok           bool
	}{
		{name: "a prefix location", config: "location /vault/v1/ { proxy_pass $backend; }\n", ok: true},
		{name: "a ^~ location over a claiming regex", config: "location ~ ^/vault/ { return 404; }\nlocation ^~ /vault/v1/ { proxy_pass $backend; }\n", ok: true},
		{name: "a multi-line block with comments", config: "location /vault/v1/ {  # releases\n    proxy_pass $backend;  # the gateway\n}\n", ok: true},
		{name: "no location at all", config: "location /v1/ { proxy_pass $backend; }\n"},
		{name: "a commented-out location", config: "# location /vault/v1/ { proxy_pass $backend; }\n"},
		{name: "a regex that claims the path without proxying", config: "location /vault/v1/ { proxy_pass $backend; }\nlocation ~ ^/vault/ { return 404; }\n"},
		{name: "an exact location for another path", config: "location = /vault/v1/ { proxy_pass $backend; }\n"},
		{name: "a location that serves files", config: "location /vault/ { try_files $uri =404; }\n"},
		{name: "proxy_pass only in a comment", config: "location /vault/v1/ { return 404; # proxy_pass $backend;\n}\n"},
		{name: "another upstream", config: "location /vault/v1/ { proxy_pass http://elsewhere; }\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkEdgeReachesBackend(tc.config, "$backend", uri)
			if tc.ok && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("accepted, want refused")
			}
		})
	}
}

// Every prefix a run token resolves on (runTokenPathPrefixes) must reach the
// backend through the bundled edge, or an agent's request on it dies at nginx
// with a 404 although the backend would serve it. The test reads the prefixes
// from the gateway itself, so a prefix added there without a location fails
// here.
func TestBundledEdgeRoutesEveryRunTokenPrefix(t *testing.T) {
	for _, cfg := range []struct{ path, upstream string }{
		{"../../../deploy/nginx/locations.conf", "$backend"},
		{"../../../deploy/k8s/nginx-configmap.yaml", "http://op-gateway-backend:8080"},
	} {
		raw, err := os.ReadFile(cfg.path)
		if err != nil {
			t.Fatalf("read %s: %v", cfg.path, err)
		}
		for _, prefix := range runTokenPathPrefixes {
			for _, uri := range runTokenProbeURIs(prefix) {
				if err := checkEdgeReachesBackend(string(raw), cfg.upstream, uri); err != nil {
					t.Errorf("%s: %v", cfg.path, err)
				}
			}
		}
	}
}
