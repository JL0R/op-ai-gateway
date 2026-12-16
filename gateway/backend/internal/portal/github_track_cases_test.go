// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package portal

import (
	"encoding/json"
	"op-ai-gateway/internal/routing"
	"os"
	"strings"
	"testing"
)

// githubTrackCase is one row of testdata/github_track_cases.json, the table
// the portal's trackOf test (gateway/frontend githubSourceRules.test.ts)
// reads too.
type githubTrackCase struct {
	Repo  string               `json:"repo"`
	Tag   string               `json:"tag"`
	Asset string               `json:"asset"`
	Guess AssetGuess           `json:"guess"`
	Track *routing.GitHubTrack `json:"track"`
}

func loadGitHubTrackCases(t *testing.T) []githubTrackCase {
	t.Helper()
	raw, err := os.ReadFile("testdata/github_track_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []githubTrackCase `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Cases) == 0 {
		t.Fatal("no cases")
	}
	return doc.Cases
}

// TestGitHubTrackCasesMatchTheGateway keeps the portal's mirror of the
// tracked-entry rule honest: each case's guess is what ParseReleaseAsset
// answers, a tracked entry the portal derives is one the gateway accepts and
// matches against the asset, and where the portal derives none, the entry
// with the tag replaced by {build} (the portal's derivation) is refused.
func TestGitHubTrackCasesMatchTheGateway(t *testing.T) {
	for _, c := range loadGitHubTrackCases(t) {
		t.Run(c.Asset+"@"+c.Tag, func(t *testing.T) {
			if g := ParseReleaseAsset(c.Repo, c.Tag, c.Asset); g != c.Guess {
				t.Fatalf("guess = %+v, the table says %+v", g, c.Guess)
			}
			if c.Track != nil {
				checkTrackAccepted(t, c)
				return
			}
			naive := routing.GitHubTrack{
				Pattern: strings.Replace(c.Asset, c.Tag, githubBuildPlaceholder, 1),
				Name:    c.Guess.Name, Variant: c.Guess.Variant, Platform: c.Guess.Platform, Shared: c.Guess.Shared,
			}
			if err := validateGitHubTrackGuesses(c.Repo, []routing.GitHubTrack{naive}); err == nil {
				t.Fatalf("the gateway accepts %+v, the table says the asset cannot be tracked", naive)
			}
		})
	}
}

func checkTrackAccepted(t *testing.T, c githubTrackCase) {
	t.Helper()
	if err := validateGitHubTrackGuesses(c.Repo, []routing.GitHubTrack{*c.Track}); err != nil {
		t.Fatalf("the gateway refuses %+v: %v", *c.Track, err)
	}
	if _, ok := githubTrackMatch(c.Repo, c.Tag, *c.Track, c.Asset); !ok {
		t.Fatalf("%+v does not match its own asset", *c.Track)
	}
}
