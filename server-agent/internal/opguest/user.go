// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

package opguest

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
)

// Cred is the identity a workload process runs as.
type Cred struct {
	UID, GID uint32
	Groups   []uint32
}

type passwdEntry struct {
	name     string
	uid, gid uint32
	home     string
}

type groupEntry struct {
	name    string
	gid     uint32
	members []string
}

// ResolveUser maps an image or start-config user ("", "name", "uid",
// "uid:gid", "name:group" and the mixed forms) to a Cred through
// <root>/etc/passwd and <root>/etc/group, as runc does:
//   - "" is root (uid 0);
//   - a numeric uid not in passwd gets gid 0, a name not in passwd fails;
//   - without an explicit group the user's passwd gid applies, and the
//     supplementary groups are the groups that list the user as a member;
//   - an explicit group (a gid, or a name from /etc/group) replaces the
//     primary gid and adds no supplementary groups.
func ResolveUser(root, user string) (Cred, error) {
	userArg, groupArg, hasGroup := strings.Cut(user, ":")
	if userArg == "" {
		userArg = "0"
	}
	passwd, err := readPasswd(root)
	if err != nil {
		return Cred{}, err
	}
	cred, name, err := lookupUser(passwd, userArg)
	if err != nil {
		return Cred{}, err
	}

	if hasGroup {
		if groupArg == "" {
			return Cred{}, errors.New("opguest: empty group")
		}
		gid, err := resolveGroup(root, groupArg)
		if err != nil {
			return Cred{}, err
		}
		cred.GID = gid
		return cred, nil
	}
	if name == "" {
		return cred, nil
	}
	cred.Groups, err = memberGroups(root, name)
	if err != nil {
		return Cred{}, err
	}
	return cred, nil
}

// lookupUser maps userArg (a uid or a user name) to its uid and passwd gid,
// and the passwd name ("" for a numeric uid not in passwd, which gets gid
// 0). A user name not in passwd fails.
func lookupUser(passwd []passwdEntry, userArg string) (Cred, string, error) {
	if uid, ok := parseID(userArg); ok {
		cred := Cred{UID: uid}
		for _, p := range passwd {
			if p.uid == uid {
				cred.GID = p.gid
				return cred, p.name, nil
			}
		}
		return cred, "", nil
	}
	i := slices.IndexFunc(passwd, func(p passwdEntry) bool { return p.name == userArg })
	if i < 0 {
		return Cred{}, "", fmt.Errorf("opguest: user %q not found", userArg)
	}
	return Cred{UID: passwd[i].uid, GID: passwd[i].gid}, passwd[i].name, nil
}

// memberGroups is the gids of the groups in <root>/etc/group that list
// name as a member, each once, in file order.
func memberGroups(root, name string) ([]uint32, error) {
	groups, err := readGroup(root)
	if err != nil {
		return nil, err
	}
	var gids []uint32
	for _, g := range groups {
		if slices.Contains(g.members, name) && !slices.Contains(gids, g.gid) {
			gids = append(gids, g.gid)
		}
	}
	return gids, nil
}

// homeDir is the home of uid from <root>/etc/passwd, or "/" when it has no
// entry or an empty home: the HOME runc gives a process whose env lacks one.
func homeDir(root string, uid uint32) (string, error) {
	passwd, err := readPasswd(root)
	if err != nil {
		return "", err
	}
	for _, p := range passwd {
		if p.uid == uid {
			if p.home != "" {
				return p.home, nil
			}
			break
		}
	}
	return "/", nil
}

func resolveGroup(root, arg string) (uint32, error) {
	if gid, ok := parseID(arg); ok {
		return gid, nil
	}
	groups, err := readGroup(root)
	if err != nil {
		return 0, err
	}
	for _, g := range groups {
		if g.name == arg {
			return g.gid, nil
		}
	}
	return 0, fmt.Errorf("opguest: group %q not found", arg)
}

// parseID reports whether s is a decimal id that fits uint32. A signed or
// oversized number is not an id, and no user or group is named like one.
func parseID(s string) (uint32, bool) {
	if s == "" || s[0] < '0' || s[0] > '9' {
		return 0, false
	}
	n, err := strconv.ParseUint(s, 10, 32)
	return uint32(n), err == nil
}

func readPasswd(root string) ([]passwdEntry, error) {
	var out []passwdEntry
	err := readColonFile(root, "etc/passwd", func(f []string) {
		if len(f) < 4 {
			return
		}
		uid, ok1 := parseID(f[2])
		gid, ok2 := parseID(f[3])
		if ok1 && ok2 {
			e := passwdEntry{name: f[0], uid: uid, gid: gid}
			if len(f) > 5 {
				e.home = f[5]
			}
			out = append(out, e)
		}
	})
	return out, err
}

func readGroup(root string) ([]groupEntry, error) {
	var out []groupEntry
	err := readColonFile(root, "etc/group", func(f []string) {
		if len(f) < 3 {
			return
		}
		gid, ok := parseID(f[2])
		if !ok {
			return
		}
		g := groupEntry{name: f[0], gid: gid}
		if len(f) > 3 && f[3] != "" {
			g.members = strings.Split(f[3], ",")
		}
		out = append(out, g)
	})
	return out, err
}

// readColonFile calls line for each non-comment line of <root>/<name>. A
// missing file has no lines, and so has the empty root (a guest without a
// root filesystem, as in tests); the path is resolved inside root.
func readColonFile(root, name string, line func([]string)) error {
	if root == "" {
		return nil
	}
	p, err := scopedPath(root, name)
	if err != nil {
		return err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		t := strings.TrimSpace(sc.Text())
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		line(strings.Split(t, ":"))
	}
	return sc.Err()
}
