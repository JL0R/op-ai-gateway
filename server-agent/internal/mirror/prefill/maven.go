// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package prefill

import (
	"context"
	"encoding/xml"
	"op-ai-server-agent/internal/mirror/clientcfg"
	"op-ai-server-agent/internal/mirror/maven"
	"op-ai-server-agent/internal/transfer"
	"os"
	"path/filepath"
	"strings"
)

const (
	typeMaven = "maven"
	// mavenDependencyPlugin is the goal every maven entry runs: it resolves
	// one coordinate with its transitive dependencies into the local
	// repository.
	mavenDependencyPlugin = "org.apache.maven.plugins:maven-dependency-plugin:3.8.1:get"
	// mavenSystemPath follows mvn's own directory in its PATH (java is
	// found through the agent's JAVA_HOME when it is absolute, else here).
	mavenSystemPath = "/usr/local/bin:/usr/bin:/bin"
	// mavenMirrorID is the id of settings.xml's one mirror.
	mavenMirrorID = "op-ai-mirror"
	// mavenOptsUnsafe are the characters a tree path may not hold for mvn:
	// the launcher expands MAVEN_OPTS (-Duser.home=<tree>) unquoted, so
	// the shell would split the path at blanks and glob-expand it.
	mavenOptsUnsafe = " \t*?["
)

// mavenRun is what the maven entries of a run share: the private tree the
// first one prepares (settings.xml and the run's local repository).
type mavenRun struct {
	started bool
	tree    string   // "" until created
	env     []string // mvn's whole environment
	src     string   // the maven source settings.xml's mirror points at
	// code is what every maven entry of the run fails with ("" = the tree
	// is ready).
	code string
}

// remove deletes the run's tree.
func (m *mavenRun) remove() {
	if m.tree != "" {
		_ = os.RemoveAll(m.tree)
	}
}

// mavenEntry resolves one coordinate with its transitive dependencies by
// "mvn dependency:get" run in the run's tree (its working directory, so no
// pom.xml of the agent's working directory is built) and returns its error
// code ("" = ok). mvn's fetches are not seen here: the endpoint's new records of the
// maven source (artifacts, POMs, sidecars, metadata, the plugin's own files
// included) are the entry's artifacts, as for apt.
func (r *Runner) mavenEntry(ctx context.Context, env *entryEnv, e transfer.MirrorPrefillEntry) string {
	src, code := r.mavenRefusal(env, e)
	if code != "" {
		return code
	}
	m := env.maven
	if !m.started {
		m.started = true
		m.code = r.mavenPrepare(env, src)
	}
	if m.code != "" {
		return m.code
	}
	mark := len(env.records())
	_, code = r.runTool(ctx, env, "mvn", r.opts.Mvn, m.tree, mavenArgs(m.tree, e.Spec), m.env)
	env.addRecords(mark, func(source string) bool { return source == m.src })
	if !env.fileDone() {
		return "" // over the report bound: the run ends
	}
	return code
}

// mavenRefusal returns the maven source of an entry that can run, else the
// code of one that cannot.
func (r *Runner) mavenRefusal(env *entryEnv, e transfer.MirrorPrefillEntry) (src, code string) {
	runID := env.run.RunID
	if !maven.ValidCoordinate(e.Spec) {
		r.log.Warn("mirror: prefill maven coordinate refused", "run", runID, "entry", e.Index)
		return "", codeSpecInvalid
	}
	if r.opts.Mvn == "" {
		r.log.Warn("mirror: prefill needs mvn, which is not configured", "run", runID, "entry", e.Index)
		return "", codeToolMissing
	}
	if src = primarySource(env.run.Sources, typeMaven); src == "" {
		return "", codeNoSource
	}
	if env.base == nil {
		r.log.Warn("mirror: maven prefill cannot run: the internal endpoint URL is not usable", "run", runID)
		return "", codeResolveFailed
	}
	return src, ""
}

// mavenPrepare writes the run's tree: settings.xml (the mirror: src on the
// endpoint, the run token included, so the file is 0600 in a 0700 tree)
// naming the tree's fresh local repository. It returns the code every
// maven entry of the run then fails with.
func (r *Runner) mavenPrepare(env *entryEnv, src string) string {
	runID := env.run.RunID
	if !clientcfg.ValidSourceName(src) {
		r.log.Warn("mirror: maven prefill cannot run: the maven source name is not valid", "run", runID)
		return codeResolveFailed
	}
	tree, err := newTree(r.opts.TempDir, "op-mirror-maven-")
	if err != nil {
		r.log.Warn("mirror: maven prefill could not create its directory", "run", runID, "error", logErr(err))
		return codeResolveFailed
	}
	m := env.maven
	m.tree, m.src = tree, src
	if strings.ContainsAny(tree, mavenOptsUnsafe) {
		r.log.Warn("mirror: maven prefill cannot run: the temporary directory's path holds a blank or a glob character", "run", runID)
		return codeResolveFailed
	}
	if writePrivate(filepath.Join(tree, "settings.xml"), mavenSettings(tree, env.base.String(), src)) != nil {
		r.log.Warn("mirror: maven prefill could not write its configuration", "run", runID)
		return codeResolveFailed
	}
	m.env = mavenEnv(r.opts.Mvn, tree, r.opts.Getenv("JAVA_HOME"))
	return ""
}

// mavenSettings is the run's settings.xml: the tree's local repository, no
// interaction, and one mirror of every repository ("*": the plugin's own
// and every POM's repositories too) at src on the endpoint base. Every
// value is XML-escaped.
func mavenSettings(tree, base, src string) string {
	return "<settings>\n" +
		"  <localRepository>" + xmlText(filepath.Join(tree, "repo")) + "</localRepository>\n" +
		"  <interactiveMode>false</interactiveMode>\n" +
		"  <mirrors><mirror><id>" + mavenMirrorID + "</id><mirrorOf>*</mirrorOf><url>" + xmlText(base+src+"/") + "</url></mirror></mirrors>\n" +
		"</settings>\n"
}

// xmlText is s escaped as XML character data.
func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s)) // a strings.Builder never fails a write
	return b.String()
}

// mavenEnv is mvn's whole environment:
//   - HOME is the tree, for the launcher script (~/.mavenrc) and every
//     other program it starts. Java takes its user.home from the user's
//     passwd entry, not from HOME, so MAVEN_OPTS sets -Duser.home to the
//     tree as well: Maven's ${user.home}/.m2 (toolchains.xml,
//     settings-security.xml, the default settings and repository) is the
//     tree's. MAVEN_OPTS holds nothing else (no URL, no token).
//   - MAVEN_BASEDIR is the tree: the launcher otherwise looks for a .mvn
//     directory (jvm.config, maven.config, extensions.xml) in the working
//     directory and every parent of it, and reads it.
//   - no mavenrc (MAVEN_SKIP_RC) and no arguments from the agent's
//     environment (MAVEN_ARGS empty);
//   - the agent's JAVA_HOME when it is an absolute path.
func mavenEnv(mvn, tree, javaHome string) []string {
	env := []string{
		"PATH=" + filepath.Dir(mvn) + ":" + mavenSystemPath,
		"HOME=" + tree,
		"LC_ALL=C",
		"MAVEN_SKIP_RC=true",
		"MAVEN_BASEDIR=" + tree,
		"MAVEN_OPTS=-Duser.home=" + tree,
		"MAVEN_ARGS=",
	}
	if filepath.IsAbs(javaHome) {
		env = append(env, "JAVA_HOME="+javaHome)
	}
	return env
}

// mavenArgs is mvn's argv (after the program name): batch mode, quiet, the
// tree's settings.xml as both the user and the global settings (so the
// installation's conf/settings.xml is not read), and dependency:get of spec
// with its transitive dependencies. The settings carry the mirror and the
// local repository; no -D flag names the endpoint.
func mavenArgs(tree, spec string) []string {
	settings := filepath.Join(tree, "settings.xml")
	return []string{"-B", "-q", "-s", settings, "-gs", settings, mavenDependencyPlugin, "-Dartifact=" + spec, "-Dtransitive=true"}
}
