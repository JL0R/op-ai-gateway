// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2026 OnPrem AI Gateway contributors

//go:build linux

package areasync

import (
	"encoding/binary"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// watchMask is what a watched directory reports: any change to an entry in
// it, and its own removal or move.
const watchMask = unix.IN_CREATE | unix.IN_DELETE | unix.IN_MODIFY | unix.IN_ATTRIB |
	unix.IN_CLOSE_WRITE | unix.IN_MOVED_FROM | unix.IN_MOVED_TO |
	unix.IN_DELETE_SELF | unix.IN_MOVE_SELF | unix.IN_ONLYDIR

// inotifyEventSize is the fixed part of an inotify event (wd, mask, cookie,
// len), before the name.
const inotifyEventSize = unix.SizeofInotifyEvent

// inotifyWatcher watches every directory of the working tree that is not
// ignored, and arms new directories as they appear. Directories are opened
// through the os.Root and watched by their descriptor
// (/proc/self/fd/<fd>), so a watch never lands outside the working tree.
type inotifyWatcher struct {
	f      *os.File
	fd     int
	root   *os.Root
	skip   func(rel string) bool
	events chan struct{}
	// addWatch is unix.InotifyAddWatch; tests swap it to inject failures.
	addWatch func(fd int, pathname string, mask uint32) (int, error)

	mu   sync.Mutex
	dirs map[int]string // watch descriptor -> directory ("." for the root)
	// unwatched are the directories the kernel refused a watch for (the
	// per-user limit), by name. They are left to the rescan.
	unwatched map[string]struct{}
	// changed are the names the events since the last Drain concern; other
	// is set when some event named nothing (queue overflow, unknown watch).
	changed map[string]struct{}
	other   bool
	close   bool
}

func newWatcher(root *os.Root, skip func(rel string) bool) (watcher, error) {
	return newInotifyWatcher(root, skip, unix.InotifyAddWatch)
}

func newInotifyWatcher(root *os.Root, skip func(rel string) bool, addWatch func(int, string, uint32) (int, error)) (watcher, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	w := &inotifyWatcher{
		f: os.NewFile(uintptr(fd), "inotify"), fd: fd, root: root, skip: skip, addWatch: addWatch,
		events: make(chan struct{}, 1), dirs: map[int]string{},
		unwatched: map[string]struct{}{}, changed: map[string]struct{}{},
	}
	if err := w.addTree("."); err != nil {
		_ = w.f.Close()
		return nil, err
	}
	go w.loop()
	return w, nil
}

func (w *inotifyWatcher) Events() <-chan struct{} { return w.events }

// Drain returns the names (slash-separated, relative to the working tree)
// the events since the last call concerned, and whether some event named
// nothing.
func (w *inotifyWatcher) Drain() (names []string, other bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for n := range w.changed {
		names = append(names, n)
	}
	clear(w.changed)
	other, w.other = w.other, false
	return names, other
}

// Limited is the number of directories the kernel refused a watch for.
func (w *inotifyWatcher) Limited() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.unwatched)
}

func (w *inotifyWatcher) Close() error {
	w.mu.Lock()
	w.close = true
	w.mu.Unlock()
	return w.f.Close() // ends loop's read
}

// addTree watches dir and every directory below it that is not skipped. A
// directory that cannot be watched is left to the rescan.
func (w *inotifyWatcher) addTree(dir string) error {
	f, err := openDir(w.root, dir)
	if err != nil {
		return err
	}
	_ = f.Close()
	w.add(dir)
	return walkTree(w.root, dir, func(name string, d fs.DirEntry) bool {
		if !d.IsDir() || w.skip(name) {
			return false
		}
		w.add(name)
		return true
	}, nil)
}

// add watches the directory dir, opened with openDir (a link or a FIFO
// swapped in fails the open).
func (w *inotifyWatcher) add(dir string) {
	d, err := openDir(w.root, dir)
	if err != nil {
		return
	}
	defer d.Close()
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.close {
		return
	}
	wd, err := w.addWatch(w.fd, "/proc/self/fd/"+strconv.Itoa(int(d.Fd())), watchMask)
	if err != nil {
		w.unwatched[dir] = struct{}{}
		return
	}
	w.dirs[wd] = dir
	delete(w.unwatched, dir)
}

// forget drops the unwatched marks of the directory rel and everything
// below it: it is gone.
func (w *inotifyWatcher) forget(rel string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for d := range w.unwatched {
		if d == rel || strings.HasPrefix(d, rel+"/") {
			delete(w.unwatched, d)
		}
	}
}

func (w *inotifyWatcher) loop() {
	buf := make([]byte, 64<<10)
	for {
		n, err := w.f.Read(buf)
		if err != nil {
			return // closed
		}
		if w.handle(buf[:n]) {
			select {
			case w.events <- struct{}{}:
			default:
			}
		}
	}
}

// handle reads a batch of events: new directories are armed, removed
// watches forgotten. It reports whether any event concerns the tree
// (the engine's own staging files do not).
func (w *inotifyWatcher) handle(buf []byte) bool {
	changed := false
	for len(buf) >= inotifyEventSize {
		wd := int(int32(binary.NativeEndian.Uint32(buf[0:])))
		mask := binary.NativeEndian.Uint32(buf[4:])
		nameLen := int(binary.NativeEndian.Uint32(buf[12:]))
		if inotifyEventSize+nameLen > len(buf) {
			w.noteOther()
			return true
		}
		name := string(trimNUL(buf[inotifyEventSize : inotifyEventSize+nameLen]))
		buf = buf[inotifyEventSize+nameLen:]
		switch {
		case mask&unix.IN_Q_OVERFLOW != 0:
			changed = true
			w.noteOther()
		case mask&unix.IN_IGNORED != 0:
			w.mu.Lock()
			delete(w.dirs, wd)
			w.mu.Unlock()
		case isTempName(name):
		default:
			changed = true
			w.mu.Lock()
			dir, ok := w.dirs[wd]
			if ok {
				w.changed[path.Join(dir, name)] = struct{}{}
			} else {
				w.other = true
			}
			w.mu.Unlock()
			if ok && mask&unix.IN_ISDIR != 0 {
				rel := path.Join(dir, name)
				switch {
				case mask&(unix.IN_CREATE|unix.IN_MOVED_TO) != 0:
					if !w.skip(rel) {
						_ = w.addTree(rel)
					}
				case mask&(unix.IN_DELETE|unix.IN_MOVED_FROM) != 0:
					w.forget(rel)
				}
			}
		}
	}
	return changed
}

func (w *inotifyWatcher) noteOther() {
	w.mu.Lock()
	w.other = true
	w.mu.Unlock()
}

func trimNUL(b []byte) []byte {
	for len(b) > 0 && b[len(b)-1] == 0 {
		b = b[:len(b)-1]
	}
	return b
}
