// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package gocomposefs

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// verity returns a made-up fs-verity digest and the payload path of the
// backing file it names.
func verity(i int) ([]byte, string) {
	d := sha256.Sum256([]byte(fmt.Sprint(i)))
	h := hex.EncodeToString(d[:])
	return d[:], h[:2] + "/" + h[2:]
}

// external returns a regular file whose data is outside the image.
func external(p string, size int64, i int) Entry {
	v, payload := verity(i)
	return Entry{Path: p, Mode: 0o644, Size: size, Payload: payload, Verity: v}
}

// goldenTree is the tree whose image mkcomposefs 1.0.8 writes with the
// sha256 TestGolden expects.
func goldenTree() []Entry {
	const mtime = 1700000000
	digest := func(i int) ([]byte, string) {
		h := fmt.Sprintf("%064x", i+1)
		raw, _ := hex.DecodeString(h)
		return raw, h[:2] + "/" + h[2:]
	}
	ext := func(p string, size int64, i int, sec int64) Entry {
		v, payload := digest(i)
		return Entry{Path: p, Mode: 0o644, Size: size, Payload: payload, Verity: v, Mtime: sec}
	}
	entries := []Entry{
		{Path: "/", Mode: fs.ModeDir | 0o755, Mtime: mtime},
		{Path: "/dir", Mode: fs.ModeDir | 0o755, Mtime: mtime},
	}
	for i := 0; i < 300; i++ {
		entries = append(entries, ext(fmt.Sprintf("/dir/file-%03d", i), int64(1000+i), i%7, mtime))
	}
	const acl = "\x02\x00\x00\x00\x01\x00\x06\x00\xff\xff\xff\xff\x04\x00\x04\x00\xff\xff\xff\xff\x20\x00\x04\x00\xff\xff\xff\xff"
	shared := map[string]string{}
	for i := 0; i < 129; i++ {
		shared[fmt.Sprintf("user.s%03d", i)] = "v"
	}
	entries = append(entries,
		ext("/big", 5<<30, 400, mtime),
		ext("/linked", 77, 401, mtime-5),
		ext("/old", 10, 402, -5),
		Entry{Path: "/dir/zz-link", Hardlink: "/linked"},
		Entry{Path: "/inline", Mode: 0o644, Mtime: mtime, Content: bytes.Repeat([]byte("x"), 3000)},
		Entry{Path: "/sym", Mode: fs.ModeSymlink | 0o777, Mtime: mtime, Symlink: "dir/file-000"},
		Entry{Path: "/dir/sub", Mode: fs.ModeDir | 0o700, Mtime: mtime},
		ext("/dir/sub/deep", 1, 403, mtime),
		Entry{Path: "/dir/sub/link", Hardlink: "/linked"},
		Entry{Path: "/fifo", Mode: fs.ModeNamedPipe | 0o644, Mtime: mtime},
		Entry{Path: "/sock", Mode: fs.ModeSocket | 0o600, Mtime: mtime},
		Entry{Path: "/blk", Mode: fs.ModeDevice | 0o660, DevMajor: 8, DevMinor: 1, Mtime: mtime},
		Entry{Path: "/chr", Mode: fs.ModeDevice | fs.ModeCharDevice | 0o666, DevMajor: 1, DevMinor: 5, Mtime: mtime},
		Entry{
			Path: "/owned", Mode: fs.ModeDir | 0o750, UID: 70000, GID: 80000, Mtime: mtime, MtimeNsec: 123456789,
			Xattrs: map[string]string{"system.posix_acl_access": acl, "other.attr": "v"},
		},
		Entry{Path: "/x1", Mode: 0o644, Mtime: mtime, Xattrs: shared},
		Entry{Path: "/x2", Mode: 0o644, Mtime: mtime, Xattrs: shared},
		Entry{Path: "/long", Mode: fs.ModeSymlink | 0o777, Mtime: mtime, Symlink: strings.Repeat("t", 4000)},
		Entry{Path: "/inline2", Mode: 0o644, Mtime: mtime, Content: bytes.Repeat([]byte("y"), 4500)},
	)
	return entries
}

// TestGolden pins the image of the golden tree to the one mkcomposefs 1.0.8
// writes for it.
func TestGolden(t *testing.T) {
	const want = "afee1ee7b9e96de32c06d141a51927f0ce8741e322c0a26cfa3ac4feafc03d0c"
	var buf bytes.Buffer
	if err := Write(&buf, goldenTree()); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(buf.Bytes())); got != want {
		t.Errorf("image sha256 %s, want %s", got, want)
	}
}

// TestMatchesMkcomposefs expects the image of each tree to be the one the
// installed mkcomposefs writes for the dump of the same tree.
func TestMatchesMkcomposefs(t *testing.T) {
	mkcomposefs, err := exec.LookPath("mkcomposefs")
	if err != nil {
		if os.Getenv("OCICFS_TEST_REQUIRE_TOOLS") != "" {
			t.Fatal("mkcomposefs not found, and OCICFS_TEST_REQUIRE_TOOLS is set")
		}
		t.Skip("mkcomposefs not found")
	}
	for name, entries := range map[string][]Entry{
		"golden":  goldenTree(),
		"links":   linkTree(),
		"mixed":   mixedTree(),
		"xattrs":  xattrTree(),
		"bigdir":  bigDirTree(),
		"mtimes":  mtimeTree(),
		"many":    manyTree(4000),
		"limits":  limitsTree(),
		"no root": {{Path: "/f", Mode: 0o600, Content: []byte("data")}},
		"empty":   nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var image bytes.Buffer
			if err := Write(&image, entries); err != nil {
				t.Fatal(err)
			}
			ref := runMkcomposefs(t, mkcomposefs, entries)
			if !bytes.Equal(image.Bytes(), ref) {
				got := image.Bytes()
				i := 0
				for i < len(ref) && i < len(got) && ref[i] == got[i] {
					i++
				}
				t.Fatalf("image differs from mkcomposefs: %d bytes against %d, first difference at byte %d", len(got), len(ref), i)
			}
			t.Logf("%d entries, %d bytes, sha256 %x", len(entries), len(ref), sha256.Sum256(ref))
		})
	}
}

func runMkcomposefs(t *testing.T, mkcomposefs string, entries []Entry) []byte {
	t.Helper()
	tmp := t.TempDir()
	dumpPath, refPath := filepath.Join(tmp, "dump"), filepath.Join(tmp, "ref")
	if err := os.WriteFile(dumpPath, []byte(dump(entries)), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(mkcomposefs, "--min-version=1", "--max-version=1", "--from-file", dumpPath, refPath).CombinedOutput(); err != nil { // #nosec G204 -- the reference tool with fixed flags and test paths
		t.Fatalf("mkcomposefs: %v: %s", err, out)
	}
	ref, err := os.ReadFile(refPath) // #nosec G304 -- a file the test wrote
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

// mixedTree has every file type, nested directories, inline and external
// files, hard links, whiteouts and root names that the root whiteouts would
// take.
func mixedTree() []Entry {
	v, payload := verity(1)
	entries := []Entry{
		{Path: "/", Mode: fs.ModeDir | 0o755, UID: 1, GID: 2, Mtime: 1000, Xattrs: map[string]string{"security.selinux": "system_u:object_r:root_t:s0"}},
		{Path: "/a", Mode: fs.ModeDir | 0o755, Mtime: 1000},
		{Path: "/a/b", Mode: fs.ModeDir | 0o711, Mtime: 1000},
		{Path: "/a/b/c", Mode: fs.ModeDir | 0o700, Mtime: 1000},
		{Path: "/a/b/c/d", Mode: fs.ModeDir | 0o755, Mtime: 1000},
		{Path: "/a/b/c/d/empty", Mode: 0o644, Mtime: 1000, Content: []byte{}},
		{Path: "/a/b/c/d/empty-nil", Mode: 0o644, Mtime: 1000},
		{Path: "/a/b/c/d/inline", Mode: 0o4755, Mtime: 1000, Content: []byte("hello\nworld \\ = -")},
		{Path: "/a/b/c/d/inline-block", Mode: 0o644, Mtime: 1000, Content: bytes.Repeat([]byte{0, 1, 2, 0xff}, 1100)},
		{Path: "/a/b/c/d/inline-max", Mode: 0o644, Mtime: 1000, Content: bytes.Repeat([]byte("z"), 5000)},
		{Path: "/a/b/c/d/inline-half", Mode: 0o644, Mtime: 1000, Content: bytes.Repeat([]byte("h"), 2049)},
		{Path: "/a/b/c/d/large", Mode: 0o755, Mtime: 1000, Size: 3 << 30, Payload: payload, Verity: v},
		{Path: "/a/b/c/d/no-verity", Mode: 0o644, Mtime: 1000, Size: 12345, Payload: "ab/cdef"},
		{Path: "/a/b/c/d/no-payload", Mode: 0o644, Mtime: 1000, Size: 1},
		{Path: "/a/b/c/d/most-chunks", Mode: 0o644, Mtime: 1000, Size: 1000 << 43},
		{Path: "/a/b/c/d/hole-huge", Mode: 0o644, Mtime: 1000, Size: 1 << 50, Payload: payload, Verity: v},
		{Path: "/a/short", Mode: fs.ModeSymlink | 0o777, Mtime: 1000, Symlink: "b/c"},
		{Path: "/a/long", Mode: fs.ModeSymlink | 0o777, Mtime: 1000, Symlink: strings.Repeat("l/", 2000)},
		{Path: "/a/dash", Mode: fs.ModeSymlink | 0o777, Mtime: 1000, Symlink: "-"},
		// The primary name is deep; its links sort earlier breadth first.
		external("/z/deep/primary", 4096, 2),
		{Path: "/z", Mode: fs.ModeDir | 0o755, Mtime: 1000},
		{Path: "/z/deep", Mode: fs.ModeDir | 0o755, Mtime: 1000},
		{Path: "/0link", Hardlink: "/z/deep/primary"},
		{Path: "/a/0link", Hardlink: "/z/deep/primary"},
		// Same directory, the link sorting before the primary.
		{Path: "/a/b/c/d/x-link", Hardlink: "/a/b/c/d/y-primary"},
		{Path: "/a/b/c/d/y-primary", Mode: 0o644, Mtime: 1000, Content: []byte("p")},
		// A link to a link.
		{Path: "/a/b/c/d/x-link2", Hardlink: "/a/b/c/d/x-link"},
		// Root names a root whiteout would take.
		{Path: "/00", Mode: fs.ModeDir | 0o755, Mtime: 1000},
		{Path: "/0a", Mode: 0o644, Mtime: 1000, Content: []byte("zero-a")},
		{Path: "/ff", Hardlink: "/0a"},
		// Whiteouts, at the root and below.
		{Path: "/wh", Mode: fs.ModeDevice | fs.ModeCharDevice | 0o600, Mtime: 1000},
		{Path: "/a/b/wh", Mode: fs.ModeDevice | fs.ModeCharDevice, Mtime: 1000, Size: 1 << 32, Xattrs: map[string]string{"user.k": "v"}},
		{Path: "/dev", Mode: fs.ModeDir | 0o755, Mtime: 1000},
		{Path: "/dev/null", Mode: fs.ModeDevice | fs.ModeCharDevice | 0o666, Mtime: 1000, DevMajor: 1, DevMinor: 3},
		{Path: "/dev/sda1", Mode: fs.ModeDevice | 0o660, Mtime: 1000, DevMajor: 8, DevMinor: 1},
		{Path: "/dev/big", Mode: fs.ModeDevice | fs.ModeCharDevice | 0o600, Mtime: 1000, DevMajor: 4000, DevMinor: 300000},
		{Path: "/dev/fifo", Mode: fs.ModeNamedPipe | 0o644, Mtime: 1000},
		{Path: "/dev/sock", Mode: fs.ModeSocket | 0o755, Mtime: 1000},
		{Path: "/dev/sticky", Mode: fs.ModeDir | fs.ModeSticky | fs.ModeSetgid | 0o777, Mtime: 1000},
		{Path: "/sp ace\tand\nnew", Mode: 0o644, Mtime: 1000, Content: []byte("x")},
	}
	for i := range entries {
		if entries[i].Path == "/z/deep/primary" {
			entries[i].Mtime = 1000
		}
	}
	return entries
}

// xattrTree has SELinux labels on every file, overlay xattrs to escape,
// ACLs and a shared xattr table of several blocks.
func xattrTree() []Entry {
	labels := []string{"system_u:object_r:usr_t:s0", "system_u:object_r:bin_t:s0", "system_u:object_r:etc_t:s0"}
	entries := []Entry{
		{Path: "/", Mode: fs.ModeDir | 0o755, Xattrs: map[string]string{
			"security.selinux":         "system_u:object_r:root_t:s0",
			"trusted.overlay.opaque":   "y",
			"trusted.overlay.redirect": "/elsewhere",
		}},
		{Path: "/d", Mode: fs.ModeDir | 0o755, Xattrs: map[string]string{
			"security.selinux":         labels[0],
			"system.posix_acl_default": "\x02\x00\x00\x00",
		}},
	}
	for i := 0; i < 400; i++ {
		e := external(fmt.Sprintf("/d/f%03d", i), int64(100+i), i)
		e.Xattrs = map[string]string{
			"security.selinux": labels[i%3],
			// Shared by two files each: 200 values of about 50 bytes.
			"user.pair": fmt.Sprintf("%048d", i/2),
		}
		switch i % 5 {
		case 0:
			e.Xattrs["trusted.overlay.metacopy"] = "tree"
			e.Xattrs["trusted.overlay.overlay.x"] = "twice"
		case 1:
			e.Xattrs["user.overlay.opaque"] = "y"
			e.Xattrs["user.overlay.redirect"] = "/r"
		case 2:
			e.Xattrs["trusted.other"] = strings.Repeat("v", 300)
			e.Xattrs["lustre.lov"] = "l"
		case 3:
			e.Xattrs["system.posix_acl_access"] = "\x02\x00\x00\x00\x01\x00\x06\x00"
		}
		entries = append(entries, e)
	}
	// One file with a big xattr, one with many small ones.
	big := external("/big-xattr", 10, 1000)
	big.Xattrs = map[string]string{"user.big": strings.Repeat("b", 30000)}
	many := Entry{Path: "/many-xattrs", Mode: 0o644, Content: []byte("m"), Xattrs: map[string]string{}}
	for i := 0; i < 300; i++ {
		many.Xattrs[fmt.Sprintf("user.m%03d", i)] = fmt.Sprint(i % 3)
	}
	return append(entries, big, many)
}

// bigDirTree has a directory whose names take several blocks, and others
// whose names end near a block boundary.
func bigDirTree() []Entry {
	entries := []Entry{{Path: "/big", Mode: fs.ModeDir | 0o755}}
	for i := 0; i < 1500; i++ {
		entries = append(entries, Entry{Path: fmt.Sprintf("/big/%s-%04d", strings.Repeat("n", i%200), i), Mode: 0o644, Content: []byte{}})
	}
	for n := 140; n < 175; n++ {
		dir := fmt.Sprintf("/d%03d", n)
		entries = append(entries, Entry{Path: dir, Mode: fs.ModeDir | 0o755})
		for i := 0; i < n; i++ {
			entries = append(entries, Entry{Path: fmt.Sprintf("%s/%010d", dir, i), Mode: fs.ModeSymlink | 0o777, Symlink: strings.Repeat("s", i%60+1)})
		}
	}
	return entries
}

// linkTree has a file with the most names the 32-byte inode counts and one
// with a name more. The names are spread over directories, which mkcomposefs
// reads much faster than one large directory of links.
func linkTree() []Entry {
	entries := []Entry{
		{Path: "/", Mode: fs.ModeDir | 0o755},
		{Path: "/a", Mode: 0o644, Content: []byte("a")},
		{Path: "/b", Mode: 0o644, Content: []byte("b")},
	}
	for i := 1; i <= 0xFFFF; i++ {
		dir := fmt.Sprintf("/d%03d", i/256)
		if i == 1 || i%256 == 0 {
			entries = append(entries, Entry{Path: dir, Mode: fs.ModeDir | 0o755})
		}
		if i < 0xFFFF {
			entries = append(entries, Entry{Path: fmt.Sprintf("%s/a%05d", dir, i), Hardlink: "/a"})
		}
		entries = append(entries, Entry{Path: fmt.Sprintf("%s/b%05d", dir, i), Hardlink: "/b"})
	}
	return entries
}

// mtimeTree has mtimes before, at and after 1970, nanoseconds, and owners
// that need the 64-byte inode.
func mtimeTree() []Entry {
	return []Entry{
		{Path: "/", Mode: fs.ModeDir | 0o755, Mtime: 0},
		{Path: "/neg", Mode: 0o644, Mtime: -1, MtimeNsec: 999999999, Content: []byte("n")},
		{Path: "/negbig", Mode: 0o644, Mtime: -2000000000, Content: []byte{}},
		{Path: "/zero", Mode: 0o644, Mtime: 0, Content: []byte{}},
		{Path: "/zerons", Mode: 0o644, Mtime: 0, MtimeNsec: 1, Content: []byte{}},
		{Path: "/future", Mode: 0o644, Mtime: 1 << 40, Content: []byte{}},
		{Path: "/uid", Mode: 0o644, Mtime: -2000000000, UID: 65536, Content: []byte{}},
		{Path: "/gid", Mode: 0o644, Mtime: -2000000000, GID: 1 << 31, Content: []byte{}},
		{Path: "/big", Mode: 0o644, Mtime: -2000000000, Size: 1 << 33, Payload: "aa/bb"},
		{Path: "/fifo", Mode: fs.ModeNamedPipe | 0o644, Mtime: -2000000000, Size: 1<<32 - 1},
	}
}

// manyTree has about n entries of every kind over a few levels.
func manyTree(n int) []Entry {
	entries := []Entry{{Path: "/", Mode: fs.ModeDir | 0o755, Mtime: 1600000000, Xattrs: map[string]string{"security.selinux": "system_u:object_r:root_t:s0"}}}
	dirs := []string{""}
	for i := 0; len(entries) < n; i++ {
		parent := dirs[i*7%len(dirs)]
		p := fmt.Sprintf("%s/e%d", parent, i)
		e := Entry{Path: p, Mtime: 1600000000 + int64(i%13), UID: uint32(i % 3), Xattrs: map[string]string{"security.selinux": fmt.Sprintf("system_u:object_r:t%d_t:s0", i%17)}}
		switch i % 11 {
		case 0, 1:
			e.Mode = fs.ModeDir | 0o755
			dirs = append(dirs, p)
		case 2, 3, 4:
			e = external(p, int64(i*997%100000+1), i)
			e.Mtime = 1600000000
		case 5:
			e.Mode, e.Content = 0o644, bytes.Repeat([]byte{byte(i)}, i%70)
		case 6:
			e.Mode, e.Symlink = fs.ModeSymlink|0o777, strings.Repeat("t", i%300+1)
		case 7:
			e = Entry{Path: p, Hardlink: entries[len(entries)-3].Path}
			if entries[len(entries)-3].Mode.IsDir() || entries[len(entries)-3].Hardlink != "" {
				e = Entry{Path: p, Mode: fs.ModeDevice | fs.ModeCharDevice | 0o644}
			}
		case 8:
			e.Mode = fs.ModeNamedPipe | 0o600
		case 9:
			e.Mode, e.DevMajor, e.DevMinor = fs.ModeDevice|0o600, uint32(i%256), uint32(i)
		case 10:
			e.Mode, e.Content = 0o600, []byte{}
		}
		entries = append(entries, e)
	}
	return entries
}

// dump writes entries as the composefs-dump(5) file mkcomposefs reads.
func dump(entries []Entry) string {
	sorted := append([]Entry(nil), entries...)
	hasRoot := false
	for _, e := range sorted {
		hasRoot = hasRoot || e.Path == "/"
	}
	if !hasRoot {
		sorted = append(sorted, Entry{Path: "/", Mode: fs.ModeDir | 0o755})
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })
	// The NLINK column of a file is the number of its names.
	linkTo, names := map[string]string{}, map[string]int{}
	for _, e := range sorted {
		if e.Hardlink != "" {
			linkTo[e.Path] = e.Hardlink
		}
	}
	for _, target := range linkTo {
		for linkTo[target] != "" {
			target = linkTo[target]
		}
		names[target]++
	}
	var b strings.Builder
	for _, e := range sorted {
		if e.Hardlink != "" {
			fmt.Fprintf(&b, "%s 0 @120000 - - - - 0.0 %s - -\n", escape(e.Path), escape(e.Hardlink))
			continue
		}
		size, payload, content, digest := e.Size, "-", "-", "-"
		switch {
		case e.Mode.IsDir():
			size = 0
		case e.Mode&fs.ModeSymlink != 0:
			size, payload = int64(len(e.Symlink)), escape(e.Symlink)
		case e.Content != nil:
			size = int64(len(e.Content))
			if len(e.Content) > 0 {
				content = escape(string(e.Content))
			}
		case e.Mode.IsRegular():
			if e.Payload != "" {
				payload = escape(e.Payload)
			}
			if e.Verity != nil {
				digest = hex.EncodeToString(e.Verity)
			}
		}
		rdev := uint64(0)
		if e.Mode&fs.ModeDevice != 0 {
			major, minor := uint64(e.DevMajor), uint64(e.DevMinor)
			rdev = major&0xfffff000<<32 | major&0xfff<<8 | minor&0xffffff00<<12 | minor&0xff
		}
		fmt.Fprintf(&b, "%s %d %o %d %d %d %d %d.%09d %s %s %s", escape(e.Path), size, unixMode(e.Mode),
			1+names[e.Path], e.UID, e.GID, rdev, e.Mtime, e.MtimeNsec, payload, content, digest)
		keys := make([]string, 0, len(e.Xattrs))
		for k := range e.Xattrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, " %s=%s", escape(k), escape(e.Xattrs[k]))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// escape escapes every byte but letters, digits, '/', '.' and '_'.
func escape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '/' || c == '.' || c == '_' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String()
}

// limitsTree has xattrs and device numbers at the largest values
// libcomposefs and the image take.
func limitsTree() []Entry {
	long := func(n int) string { return strings.Repeat("x", n) }
	digest, _ := verity(1)
	return []Entry{
		// 12 + 7 + len(name) + len(value) = 32767 for each of these.
		{Path: "/ext", Mode: 0o644, Size: 10, Payload: long(4095), Verity: digest, Xattrs: map[string]string{"user.a": long(32742)}},
		{Path: "/esc", Mode: 0o644, Content: []byte{}, Xattrs: map[string]string{"trusted.overlay.a": long(32731)}},
		{Path: "/dir", Mode: fs.ModeDir | 0o755, Xattrs: map[string]string{"user.a": long(32742)}},
		{Path: "/dir/whiteout", Mode: fs.ModeDevice | fs.ModeCharDevice | 0o644, Xattrs: map[string]string{"user.a": long(32742)}},
		{Path: "/chr", Mode: fs.ModeDevice | fs.ModeCharDevice | 0o644, DevMajor: 0xfff, DevMinor: 0xfffff},
		{Path: "/blk", Mode: fs.ModeDevice | 0o644, DevMajor: 0xfff, DevMinor: 0xfffff},
	}
}

// TestRejects feeds Write what libcomposefs refuses to write and what the
// image cannot hold.
func TestRejects(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	file := func(p string) Entry { return Entry{Path: p, Mode: 0o644, Content: []byte{}} }
	withXattrs := func(x map[string]string) Entry {
		return Entry{Path: "/", Mode: fs.ModeDir | 0o755, Xattrs: x}
	}
	for name, entries := range map[string][]Entry{
		"name of 256 bytes":                        {file("/" + long(256))},
		"symlink target of 4096 bytes":             {{Path: "/l", Mode: fs.ModeSymlink, Symlink: long(4096)}},
		"empty symlink target":                     {{Path: "/l", Mode: fs.ModeSymlink}},
		"more than 1024 chunks":                    {{Path: "/f", Mode: 0o644, Size: 1<<53 + 1}},
		"5001 bytes of data":                       {{Path: "/f", Mode: 0o644, Content: make([]byte, 5001)}},
		"xattr value of 65536 bytes":               {withXattrs(map[string]string{"user.a": long(65536)})},
		"xattr name of 256 bytes":                  {withXattrs(map[string]string{"user." + long(251): ""})},
		"empty xattr name":                         {withXattrs(map[string]string{"": "v"})},
		"overlay xattr name of 256 bytes":          {withXattrs(map[string]string{"trusted.overlay." + long(240): ""})},
		"NUL in a name":                            {file("/a\x00b")},
		"NUL in a symlink target":                  {{Path: "/l", Mode: fs.ModeSymlink, Symlink: "a\x00b"}},
		"NUL in an xattr name":                     {withXattrs(map[string]string{"user.a\x00b": "v"})},
		"xattrs of 32768 bytes in all":             {withXattrs(map[string]string{"user.a": long(32743)})},
		"overlay xattrs of 32768 bytes":            {withXattrs(map[string]string{"trusted.overlay.a": long(32732)})},
		"device major of 4096":                     {{Path: "/c", Mode: fs.ModeDevice | fs.ModeCharDevice | 0o644, DevMajor: 0x1000}},
		"device minor of 1<<20":                    {{Path: "/b", Mode: fs.ModeDevice | 0o644, DevMinor: 0x100000}},
		"no room for the chunk entries":            {{Path: "/f", Mode: 0o644, Size: 1018 << 43, Xattrs: map[string]string{"user.a": long(20)}}},
		"relative path":                            {file("f")},
		"unclean path":                             {file("/a/../f")},
		"two entries for a path":                   {file("/f"), file("/f")},
		"missing parent":                           {file("/a/f")},
		"parent not a directory":                   {file("/a"), file("/a/f")},
		"root not a directory":                     {file("/")},
		"hard link to nothing":                     {{Path: "/l", Hardlink: "/none"}},
		"hard link to itself":                      {{Path: "/l", Hardlink: "/l"}},
		"hard link loop":                           {{Path: "/l", Hardlink: "/m"}, {Path: "/m", Hardlink: "/l"}},
		"hard link to a directory":                 {{Path: "/d", Mode: fs.ModeDir}, {Path: "/l", Hardlink: "/d"}},
		"fs-verity digest of 31 bytes":             {{Path: "/f", Mode: 0o644, Size: 1, Verity: make([]byte, 31)}},
		"payload of 4096 bytes":                    {{Path: "/f", Mode: 0o644, Size: 1, Payload: long(4096)}},
		"negative size":                            {{Path: "/f", Mode: 0o644, Size: -1}},
		"whiteout with trusted.overlay.whiteout":   {{Path: "/d", Mode: fs.ModeDir | 0o755}, {Path: "/d/w", Mode: fs.ModeDevice | fs.ModeCharDevice, Xattrs: map[string]string{"trusted.overlay.whiteout": ""}}},
		"whiteout with user.overlay.whiteout":      {{Path: "/d", Mode: fs.ModeDir | 0o755}, {Path: "/d/w", Mode: fs.ModeDevice | fs.ModeCharDevice, Xattrs: map[string]string{"user.overlay.whiteout": ""}}},
		"whiteout under trusted.overlay.opaque":    {{Path: "/d", Mode: fs.ModeDir | 0o755, Xattrs: map[string]string{"trusted.overlay.opaque": ""}}, {Path: "/d/w", Mode: fs.ModeDevice | fs.ModeCharDevice}},
		"whiteout under user.overlay.opaque":       {{Path: "/d", Mode: fs.ModeDir | 0o755, Xattrs: map[string]string{"user.overlay.opaque": ""}}, {Path: "/d/w", Mode: fs.ModeDevice | fs.ModeCharDevice}},
		"whiteout under trusted.overlay.whiteouts": {{Path: "/d", Mode: fs.ModeDir | 0o755, Xattrs: map[string]string{"trusted.overlay.whiteouts": ""}}, {Path: "/d/w", Mode: fs.ModeDevice | fs.ModeCharDevice}},
		"whiteout under user.overlay.whiteouts":    {{Path: "/d", Mode: fs.ModeDir | 0o755, Xattrs: map[string]string{"user.overlay.whiteouts": ""}}, {Path: "/d/w", Mode: fs.ModeDevice | fs.ModeCharDevice}},
		"hard link to a whiteout":                  {{Path: "/w", Mode: fs.ModeDevice | fs.ModeCharDevice}, {Path: "/l", Hardlink: "/w"}},
		"empty file with a digest":                 {{Path: "/f", Mode: 0o644, Verity: make([]byte, 32)}},
		"empty file with a payload":                {{Path: "/f", Mode: 0o644, Payload: "ab/cd"}},
		"fifo of 1<<32 bytes":                      {{Path: "/p", Mode: fs.ModeNamedPipe | 0o644, Size: 1 << 32}},
		"socket of 1<<32 bytes":                    {{Path: "/s", Mode: fs.ModeSocket | 0o644, Size: 1 << 32}},
		"device of 1<<32 bytes":                    {{Path: "/c", Mode: fs.ModeDevice | fs.ModeCharDevice | 0o644, DevMajor: 5, Size: 1 << 32}},
		"mtime nanoseconds of a second":            {{Path: "/f", Mode: 0o644, Content: []byte{}, MtimeNsec: 1e9}},
		"NUL in a payload":                         {{Path: "/f", Mode: 0o644, Size: 1, Payload: "ab\x00cd"}},
		"root whiteout named as the image's own":   {{Path: "/7f", Mode: fs.ModeDevice | fs.ModeCharDevice | 0o644}},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			err := Write(&buf, entries)
			if err == nil {
				t.Fatalf("no error; wrote %d bytes", buf.Len())
			}
			if buf.Len() != 0 {
				t.Errorf("wrote %d bytes before failing with: %v", buf.Len(), err)
			}
			t.Log(err)
		})
	}
}

// failAfter is a writer that fails from its nth Write call on and counts the
// calls.
type failAfter struct{ n, calls int }

func (f *failAfter) Write(p []byte) (int, error) {
	if f.calls++; f.calls > f.n {
		return 0, errors.New("disk full")
	}
	return len(p), nil
}

// TestWriteStopsOnError expects Write to return the error of its writer and
// to stop there. Going through the rest of the tree would allocate as much
// as writing all of it does.
func TestWriteStopsOnError(t *testing.T) {
	entries := manyTree(20000)
	w := &failAfter{n: 1}
	err := Write(w, entries)
	if err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("Write error = %v, want the writer's", err)
	}
	if w.calls != 2 {
		t.Fatalf("Write called its writer %d times, want 2", w.calls)
	}
	whole := testing.AllocsPerRun(1, func() { _ = Write(io.Discard, entries) })
	failed := testing.AllocsPerRun(1, func() { _ = Write(&failAfter{n: 1}, entries) })
	if failed > 0.8*whole {
		t.Fatalf("%.0f allocations with a failing writer, %.0f for the whole image: Write did not stop", failed, whole)
	}
}

// TestLongHardLinkChain accepts a chain of 100,000 links.
func TestLongHardLinkChain(t *testing.T) {
	entries := []Entry{{Path: "/l000000", Mode: 0o644, Content: []byte("x")}}
	for i := 1; i < 100000; i++ {
		entries = append(entries, Entry{Path: fmt.Sprintf("/l%06d", i), Hardlink: fmt.Sprintf("/l%06d", i-1)})
	}
	if err := Write(io.Discard, entries); err != nil {
		t.Fatal(err)
	}
}

func TestSharedXattrsFit(t *testing.T) {
	const most = (math.MaxUint32 - cfsBlockSize) * 4
	for sharedLen, want := range map[int64]bool{0: true, most: true, most + 3: true, most + 4: false, 1 << 40: false} {
		if got := cfsSharedXattrsFit(sharedLen); got != want {
			t.Errorf("cfsSharedXattrsFit(%d) = %v, want %v", sharedLen, got, want)
		}
	}
}

// TestAtLimits writes the largest values Write accepts.
func TestAtLimits(t *testing.T) {
	long := func(n int) string { return strings.Repeat("x", n) }
	err := Write(&bytes.Buffer{}, []Entry{
		{Path: "/" + long(255), Mode: 0o644, Content: make([]byte, 5000)},
		{Path: "/l", Mode: fs.ModeSymlink | 0o777, Symlink: long(4095), Xattrs: map[string]string{
			"user." + long(250):            long(32000),
			"trusted.overlay." + long(239): "", // 255 bytes before the escape
		}},
		{Path: "/h", Mode: 0o644, Size: 1002 << 43}, // the chunk entries fill the block
		{Path: "/p", Mode: 0o644, Size: 1, Payload: long(4095)},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestXXH32(t *testing.T) {
	for _, tc := range []struct {
		in   string
		seed uint32
		want uint32
	}{
		{"", 0, 0x02CC5D05},
		{"a", 0, 0x550D7456},
		{"abc", 0, 0x32D153FF},
		{"Nobody inspects the spammish repetition", 0, 0xE2293B2F},
	} {
		if got := xxh32([]byte(tc.in), tc.seed); got != tc.want {
			t.Errorf("xxh32(%q, %d) = %#x, want %#x", tc.in, tc.seed, got, tc.want)
		}
	}
}
