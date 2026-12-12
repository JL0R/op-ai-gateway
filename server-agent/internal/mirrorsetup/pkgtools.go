// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package mirrorsetup

import (
	"op-ai-server-agent/internal/mirror/clientcfg"
	"os"
	"path"
	"slices"
	"strings"
)

// The system-wide conda, npm and Maven config files (--conda, --npm,
// --maven with --system-tools).
const (
	condarcPath       = "/etc/conda/.condarc"
	npmrcPath         = "/etc/npmrc"
	mavenSettingsPath = "/etc/maven/settings.xml"
	// maxCondaChannels bounds the --conda entries of one run.
	maxCondaChannels = 16
)

// condaChannel is one --conda NAME=CHANNEL: the profile's conda source and
// the channel it serves.
type condaChannel struct {
	Name    string `json:"name"`
	Channel string `json:"channel"`
}

// validatePkg fills f.conda from the raw --conda values and checks --npm
// and --maven.
func (f *flags) validatePkg(raw listValues) error {
	var err error
	if f.conda, err = parseCondaChannels(raw); err != nil {
		return err
	}
	if f.npm != "" && !clientcfg.ValidSourceName(f.npm) {
		return usageErr("--npm %q is not a valid source name", f.npm)
	}
	if f.maven != "" && !clientcfg.ValidSourceName(f.maven) {
		return usageErr("--maven %q is not a valid source name", f.maven)
	}
	return nil
}

// parseCondaChannels parses NAME=CHANNEL[,NAME=CHANNEL] values: at most
// maxCondaChannels, names valid and unique, channels valid and unique (so
// the list is its own clientcfg.Profile.CondaChannels order, which the
// agent's setup status compares).
func parseCondaChannels(raw listValues) ([]condaChannel, error) {
	var out []condaChannel
	for _, v := range raw {
		for item := range strings.SplitSeq(v, ",") {
			name, ch, ok := strings.Cut(item, "=")
			switch {
			case !ok:
				return nil, usageErr("--conda takes NAME=CHANNEL")
			case !clientcfg.ValidSourceName(name):
				return nil, usageErr("--conda %q is not a valid source name", name)
			case !clientcfg.ValidCondaChannel(ch):
				return nil, usageErr("--conda %s: %q is not a valid conda channel", name, ch)
			case slices.ContainsFunc(out, func(c condaChannel) bool { return c.Name == name }):
				return nil, usageErr("--conda names %q twice", name)
			case slices.ContainsFunc(out, func(c condaChannel) bool { return c.Channel == ch }):
				return nil, usageErr("--conda gives channel %q twice", ch)
			}
			if out = append(out, condaChannel{Name: name, Channel: ch}); len(out) > maxCondaChannels {
				return nil, usageErr("--conda takes at most %d channels", maxCondaChannels)
			}
		}
	}
	return out, nil
}

// pkgProfile is the client profile the package files are made from: the
// forwarder at 127.0.0.1:--port and the --conda, --npm and --maven values.
func pkgProfile(f flags) clientcfg.Profile {
	p := clientcfg.Profile{Host: "127.0.0.1", Port: f.port, NPM: f.npm, Maven: f.maven}
	for _, c := range f.conda {
		p.Conda = append(p.Conda, clientcfg.CondaChannel{Source: c.Name, Channel: c.Channel})
	}
	return p
}

// recordPkg records the --conda, --npm and --maven values in st, with or
// without the files (as --hf). The conda list is the profile's
// CondaChannels, exactly the order the agent's setup status compares.
func (st *state) recordPkg(f flags) {
	for _, c := range pkgProfile(f).CondaChannels() {
		st.Conda = append(st.Conda, condaChannel{Name: c.Source, Channel: c.Channel})
	}
	st.NPM, st.Maven = f.npm, f.maven
}

// applyPkgTools writes .condarc, npmrc and settings.xml, in that order,
// each only for its flag; settings.xml only where a distribution Maven has
// its /etc/maven directory (mirror-setup never creates it).
func (s *setup) applyPkgTools(st *state, f flags) error {
	p := pkgProfile(f)
	files := []struct {
		path    string
		content []byte
	}{
		{condarcPath, clientcfg.Condarc(p)},
		{npmrcPath, clientcfg.Npmrc(p)},
		{mavenSettingsPath, clientcfg.MavenSettings(p)},
	}
	for _, fc := range files {
		if fc.content == nil {
			continue
		}
		if fc.path == mavenSettingsPath && !s.mavenDir() {
			s.say(msgPrefix + "maven: no /etc/maven (no distribution Maven); settings.xml not written")
			continue
		}
		if err := s.writeManaged(st, fc.path, fc.content); err != nil {
			return opErr("write "+fc.path, err)
		}
	}
	return nil
}

// mavenDir reports whether /etc/maven is a real directory (a link there is
// not followed: settings.xml would land wherever it points).
func (s *setup) mavenDir() bool {
	fi, err := os.Lstat(s.abs(path.Dir(mavenSettingsPath)))
	return err == nil && fi.IsDir()
}
