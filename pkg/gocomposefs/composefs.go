// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

// Package gocomposefs writes composefs images: EROFS images whose regular
// files carry their metadata only, with the data in separate backing files
// that overlayfs reads through the image. The images are those of composefs
// format version 1, byte for byte as mkcomposefs --min-version=1
// --max-version=1 (composefs 1.0.8) writes them for the same tree.
//
// The package is provisional. Its API may change, and it will move to a
// module of its own: any minor release of this module may remove it, and a
// build that needs both this package and such a release then fails. Pin a
// version or copy the package.
package gocomposefs

import (
	"fmt"
	"io"
	"io/fs"
	"math"
	"path"
	"sort"
	"strings"
)

// Entry is one name in the image.
type Entry struct {
	Path      string      // absolute, clean path in the image; "/" is the root
	Mode      fs.FileMode // file type and permission bits
	UID, GID  uint32      // owner
	Size      int64       // size of a regular file whose data is outside the image; kept for devices, fifos and sockets
	DevMajor  uint32      // device number of a device node, the major below 1<<12 and the minor below 1<<20; a character device 0:0 is an overlayfs whiteout
	DevMinor  uint32
	Mtime     int64             // modification time in seconds since the epoch, negative before 1970
	MtimeNsec uint32            // sub-second part of the modification time, below 1e9
	Xattrs    map[string]string // extended attributes
	Symlink   string            // target of a symbolic link
	Hardlink  string            // path of another entry this name shares the inode of; every other field is then ignored
	Content   []byte            // regular file data stored in the image, at most 5000 bytes; nil for data outside it
	Payload   string            // regular file whose data is outside the image: the path of its backing file, relative to the data directory
	Verity    []byte            // regular file whose data is outside the image: the 32-byte sha256 fs-verity digest of its backing file, or nil
}

// Write writes the composefs image of entries to w. The entries may come in
// any order, a directory must have an entry of its own except for the root,
// which is a directory 0755 owned by 0:0 with mtime 0 when there is none.
// Nothing is written when the entries are refused.
func Write(w io.Writer, entries []Entry) error {
	root, err := buildTree(entries)
	if err != nil {
		return err
	}
	return writeImage(w, root)
}

// buildTree builds the tree of entries as composefs stores it: overlayfs
// xattrs of the entries are escaped, a regular file whose data is outside the
// image gets the overlayfs metacopy and redirect xattrs, a whiteout becomes
// an escaped whiteout file, and the root gets the 256 whiteouts 00 to ff and
// is made opaque.
func buildTree(entries []Entry) (*inode, error) {
	sorted := make([]*Entry, len(entries))
	for i := range entries {
		sorted[i] = &entries[i]
	}
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })

	byPath := map[string]*inode{}
	linkTo := map[string]string{} // a further name -> the path it names
	var links []*Entry
	var all []*inode
	if len(sorted) == 0 || sorted[0].Path != "/" {
		root, err := newInode(&Entry{Path: "/", Mode: fs.ModeDir | 0o755})
		if err != nil {
			return nil, err
		}
		byPath["/"] = root
		all = append(all, root)
	}
	for _, e := range sorted {
		p := e.Path
		if p == "" || p[0] != '/' || path.Clean(p) != p {
			return nil, fmt.Errorf("composefs: %q: not a clean absolute path", p)
		}
		if _, ok := byPath[p]; ok || linkTo[p] != "" {
			return nil, fmt.Errorf("composefs: %s: more than one entry", p)
		}
		if p == "/" && (e.Hardlink != "" || !e.Mode.IsDir()) {
			return nil, fmt.Errorf("composefs: the root is not a directory")
		}
		var parent *inode
		if p != "/" {
			parent = byPath[path.Dir(p)]
			if parent == nil || parent.fileType() != statTypeDir {
				return nil, fmt.Errorf("composefs: %s: no parent directory", p)
			}
			if name := path.Base(p); len(name) > cfsMaxNameLen || strings.IndexByte(name, 0) >= 0 {
				return nil, fmt.Errorf("composefs: %q: name longer than %d bytes or with a NUL", p, cfsMaxNameLen)
			}
		}
		if e.Hardlink != "" {
			linkTo[p] = e.Hardlink
			links = append(links, e)
			continue
		}
		n, err := newInode(e)
		if err != nil {
			return nil, err
		}
		byPath[p] = n
		all = append(all, n)
		if parent != nil {
			n.parent = parent
			parent.children = append(parent.children, cfsDirent{name: path.Base(p), node: n})
		}
	}

	for _, e := range links {
		target := e.Hardlink
		for i := 0; ; i++ {
			next, ok := linkTo[target]
			if !ok {
				break
			}
			if i == len(links) {
				return nil, fmt.Errorf("composefs: %s: hard link loop", e.Path)
			}
			target = next
		}
		// Point the whole chain at its end, so a long chain is walked once.
		for p := e.Path; p != target; {
			p, linkTo[p] = linkTo[p], target
		}
		n := byPath[target]
		if n == nil {
			return nil, fmt.Errorf("composefs: %s: hard link to %s, which is not in the image", e.Path, target)
		}
		if n.fileType() == statTypeDir {
			return nil, fmt.Errorf("composefs: %s: hard link to the directory %s", e.Path, target)
		}
		if isWhiteout(n) {
			return nil, fmt.Errorf("composefs: %s: hard link to the whiteout %s", e.Path, target)
		}
		n.nlink++
		parent := byPath[path.Dir(e.Path)]
		parent.children = append(parent.children, cfsDirent{name: path.Base(e.Path), node: n, link: true})
	}

	// Every whiteout is checked before any is marked: marking sets xattrs
	// on the directory, which the check must not take for the tree's own.
	for _, n := range all {
		if isWhiteout(n) {
			if err := checkWhiteout(n); err != nil {
				return nil, err
			}
		}
	}
	for _, n := range all {
		if isWhiteout(n) {
			markWhiteout(n)
		}
	}
	root := byPath["/"]
	all = append(all, addRootWhiteouts(root)...)
	for _, n := range all {
		if err := cfsValidate(n); err != nil {
			return nil, err
		}
	}
	return root, nil
}

// newInode returns the inode of an entry that is not a hard link.
func newInode(e *Entry) (*inode, error) {
	if e.MtimeNsec >= 1e9 {
		return nil, fmt.Errorf("composefs: %s: mtime nanoseconds %d, want less than 1e9", e.Path, e.MtimeNsec)
	}
	if e.Size < 0 {
		return nil, fmt.Errorf("composefs: %s: negative size %d", e.Path, e.Size)
	}
	if len(e.Payload) > cfsMaxPayloadLen || strings.IndexByte(e.Payload, 0) >= 0 {
		return nil, fmt.Errorf("composefs: %s: payload of %d bytes, want at most %d and no NUL", e.Path, len(e.Payload), cfsMaxPayloadLen)
	}
	if e.Verity != nil && len(e.Verity) != 32 {
		return nil, fmt.Errorf("composefs: %s: fs-verity digest of %d bytes, want 32", e.Path, len(e.Verity))
	}
	n := &inode{
		path:     e.Path,
		mode:     unixMode(e.Mode),
		uid:      e.UID,
		gid:      e.GID,
		mtime:    e.Mtime,
		mtimeNs:  e.MtimeNsec,
		size:     uint64(e.Size),
		nlink:    1,
		symlink:  e.Symlink,
		xattrMap: make(map[string]string, len(e.Xattrs)),
	}
	// overlayfs reads the image's own overlay xattrs; those of the tree are
	// stored escaped, as overlayfs expects them. libcomposefs limits the
	// xattrs an inode is given, counted with the names they come with.
	xattrsLen := sizeXattrBodyHeader
	for k, v := range e.Xattrs {
		xattrsLen += 2*sizeXattrEntry - 1 + len(k) + len(v)
		if rest, ok := strings.CutPrefix(k, "trusted.overlay."); ok {
			k = cfsEscapedXattrPrefix + rest
		}
		n.xattrMap[k] = v
	}
	if xattrsLen > cfsMaxXattrsLen {
		return nil, fmt.Errorf("composefs: %s: xattrs of %d bytes, at most %d", e.Path, xattrsLen, cfsMaxXattrsLen)
	}
	switch n.fileType() {
	case statTypeChrdev, statTypeBlkdev:
		// A larger number would lose its high bits, and a character
		// device could turn into the whiteout 0:0.
		if e.DevMajor > 0xfff || e.DevMinor > 0xfffff {
			return nil, fmt.Errorf("composefs: %s: device number %d:%d does not fit in 32 bits", e.Path, e.DevMajor, e.DevMinor)
		}
		n.rdev = encodeDev(e.DevMajor, e.DevMinor)
	}
	switch n.fileType() {
	case statTypeChrdev, statTypeBlkdev, statTypeFifo, statTypeSock:
		// A whiteout is stored empty, whatever its size.
		if e.Size > math.MaxUint32 && !isWhiteout(n) {
			return nil, fmt.Errorf("composefs: %s: size %d of a special file does not fit in 32 bits", e.Path, e.Size)
		}
	case statTypeReg:
		switch {
		case e.Content != nil:
			n.size = uint64(len(e.Content))
			if len(e.Content) > 0 {
				n.content = e.Content
			}
		case n.size == 0 && (e.Payload != "" || e.Verity != nil):
			return nil, fmt.Errorf("composefs: %s: an empty file with a payload or an fs-verity digest", e.Path)
		case n.size > 0:
			n.external = true
			// struct ovl_metacopy: version 0, length 36, flags 0, sha256.
			metacopy := ""
			if e.Verity != nil {
				metacopy = "\x00\x24\x00\x01" + string(e.Verity)
			}
			n.xattrMap["trusted.overlay.metacopy"] = metacopy
			if e.Payload != "" {
				n.xattrMap["trusted.overlay.redirect"] = "/" + e.Payload
			}
		}
	}
	return n, nil
}

// isWhiteout reports whether n is a whiteout: a character device 0:0.
func isWhiteout(n *inode) bool {
	return n.fileType() == statTypeChrdev && n.rdev == 0
}

// checkWhiteout refuses a whiteout that markWhiteout cannot mark without
// replacing an xattr of the tree, and one in the root with a name of the
// whiteouts addRootWhiteouts adds.
func checkWhiteout(n *inode) error {
	if name := path.Base(n.path); n.parent.path == "/" && len(name) == 2 && strings.Trim(name, "0123456789abcdef") == "" {
		return fmt.Errorf("composefs: %s: whiteout with a name the image gives its own root whiteouts", n.path)
	}
	for _, k := range []string{"trusted.overlay.overlay.whiteout", "user.overlay.whiteout"} {
		if _, ok := n.xattrMap[k]; ok {
			return fmt.Errorf("composefs: %s: whiteout with an overlay whiteout xattr", n.path)
		}
	}
	for _, k := range []string{"trusted.overlay.overlay.whiteouts", "user.overlay.whiteouts", "trusted.overlay.overlay.opaque", "user.overlay.opaque"} {
		if _, ok := n.parent.xattrMap[k]; ok {
			return fmt.Errorf("composefs: %s: directory of a whiteout with an overlay whiteouts or opaque xattr", n.parent.path)
		}
	}
	return nil
}

// markWhiteout turns a whiteout, a character device 0:0, into the empty
// file with escaped whiteout xattrs that overlayfs reads as a whiteout from
// the image, and marks its directory.
func markWhiteout(n *inode) {
	n.mode = statTypeReg | n.mode&^statTypeMask
	n.size = 0
	n.xattrMap["trusted.overlay.overlay.whiteout"] = ""
	n.xattrMap["user.overlay.whiteout"] = ""
	dir := n.parent.xattrMap
	dir["trusted.overlay.overlay.whiteouts"] = ""
	dir["user.overlay.whiteouts"] = ""
	dir["trusted.overlay.overlay.opaque"] = "x"
	dir["user.overlay.opaque"] = "x"
}

// addRootWhiteouts makes the root opaque and adds a whiteout for every name
// 00 to ff the root does not have. It returns the inodes it adds.
func addRootWhiteouts(root *inode) []*inode {
	root.xattrMap["trusted.overlay.opaque"] = "y"
	taken := map[string]bool{}
	for _, d := range root.children {
		taken[d.name] = true
	}
	var added []*inode
	for i := 0; i < 256; i++ {
		name := fmt.Sprintf("%02x", i)
		if taken[name] {
			continue
		}
		n := &inode{
			path:     "/" + name,
			mode:     statTypeChrdev | 0o644,
			uid:      root.uid,
			gid:      root.gid,
			mtime:    root.mtime,
			mtimeNs:  root.mtimeNs,
			nlink:    1,
			xattrMap: map[string]string{},
			parent:   root,
		}
		if label, ok := root.xattrMap["security.selinux"]; ok {
			n.xattrMap["security.selinux"] = label
		}
		root.children = append(root.children, cfsDirent{name: name, node: n})
		added = append(added, n)
	}
	return added
}

// unixMode returns the st_mode of a file mode.
func unixMode(m fs.FileMode) uint16 {
	mode := uint16(m.Perm()) // #nosec G115 -- nine permission bits
	if m&fs.ModeSetuid != 0 {
		mode |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		mode |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		mode |= 0o1000
	}
	switch {
	case m&fs.ModeDir != 0:
		mode |= statTypeDir
	case m&fs.ModeSymlink != 0:
		mode |= statTypeSymlink
	case m&fs.ModeCharDevice != 0:
		mode |= statTypeChrdev
	case m&fs.ModeDevice != 0:
		mode |= statTypeBlkdev
	case m&fs.ModeNamedPipe != 0:
		mode |= statTypeFifo
	case m&fs.ModeSocket != 0:
		mode |= statTypeSock
	default:
		mode |= statTypeReg
	}
	return mode
}

// encodeDev returns the 32-bit device number EROFS stores: the low 32 bits
// of the Linux dev_t.
func encodeDev(major, minor uint32) uint32 {
	return minor&0xff | (major&0xfff)<<8 | (minor&0xfff00)<<12
}
