// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"errors"
	"op-ai-gateway/internal/routing"
	"testing"
)

// TestAgentStartRepoRefusesOptionRefsAndPorts pins that a repository named at
// start can neither smuggle a git option in as its ref (a ref beginning with
// "-" reaches `git fetch` in the image) nor name a port the git broker would
// silently drop (it builds the broker URL from the host alone).
func TestAgentStartRepoRefusesOptionRefsAndPorts(t *testing.T) {
	tpl := routing.AgentTemplate{RepoURL: "https://git.example/r.git", RepoRef: "main", RepoUserEditable: true}
	for name, tt := range map[string]struct {
		in   AgentRepoInput
		want error
	}{
		"dash ref":          {AgentRepoInput{Ref: "--upload-pack=touch"}, ErrAgentFieldInvalid},
		"single dash ref":   {AgentRepoInput{Ref: "-x"}, ErrAgentFieldInvalid},
		"url with port":     {AgentRepoInput{URL: "https://git.example:8443/r.git"}, ErrAgentRepoURLInvalid},
		"plain ref":         {AgentRepoInput{Ref: "feature/x-y"}, nil},
		"ref with a dash":   {AgentRepoInput{Ref: "release-1"}, nil},
		"same host no port": {AgentRepoInput{URL: "https://git.example/other.git"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			plan := AgentStartPlan{RepoURL: tpl.RepoURL, RepoRef: tpl.RepoRef}
			in := tt.in
			err := agentStartRepo(&plan, tpl, &in)
			if !errors.Is(err, tt.want) {
				t.Fatalf("err = %v, want %v", err, tt.want)
			}
		})
	}
}
