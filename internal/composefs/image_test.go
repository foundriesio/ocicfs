// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package composefs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/opencontainers/go-digest"
)

// imageCase is a tree and the sha256 of the image mkcomposefs 1.0.8 writes for
// its dump.
type imageCase struct {
	name    string
	want    string
	noRust  string // why the Rust mkcomposefs is not asked for this tree
	entries []Entry
}

func stored(path string, size int64) Entry {
	return Entry{Path: path, Mode: 0o644, Size: size, Digest: d('a'), Verity: d('b')}
}

func imageCases() []imageCase {
	dir := func(path string) Entry { return Entry{Path: path, Mode: os.ModeDir | 0o755} }

	bigDir := []Entry{dir("/"), dir("/big"), stored("/big/"+strings.Repeat("m", 255), 100)}
	for i := range 300 {
		bigDir = append(bigDir, stored(fmt.Sprintf("/big/%s-%03d", strings.Repeat("n", 200), i), 100))
	}

	capability := "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"
	label := map[string]string{"security.selinux": "system_u:object_r:usr_t:s0", "security.capability": capability}
	xattrs := []Entry{dir("/"), dir("/x")}
	for _, name := range []string{"a", "b", "c"} {
		e := stored("/x/"+name, 100)
		e.Xattrs = label
		xattrs = append(xattrs, e)
	}
	acl := "\x02\x00\x00\x00\x01\x00\x06\x00\xff\xff\xff\xff\x04\x00\x04\x00\xff\xff\xff\xff\x20\x00\x04\x00\xff\xff\xff\xff"
	xattrs = append(xattrs,
		Entry{Path: "/x/acl", Mode: os.ModeDir | 0o750, Xattrs: map[string]string{"system.posix_acl_access": acl, "system.posix_acl_default": acl}},
		Entry{Path: "/x/names", Mode: os.ModeDir | 0o700, Xattrs: map[string]string{
			"lustre.lov": "v", "trusted.overlay.custom": "t", "user.overlay.custom": "u", "user.empty": "", "trusted.plain": strings.Repeat("p", 300),
		}},
	)

	return []imageCase{
		{name: "every kind", want: "4b165e216046feae9f3b567ddff0f8e5d97fd8e16e31e42206596e765dd21d54", entries: []Entry{
			{Path: "/", Mode: os.ModeDir | 0o755, Mtime: 1700000000},
			{Path: "/dir", Mode: os.ModeDir | 0o750, UID: 1000, GID: 1000, Mtime: 1700000000, MtimeNsec: 500, Xattrs: map[string]string{"user.k": "v"}},
			{Path: "/dir/data", Mode: 0o644, Size: 4096, Digest: d('a'), Verity: d('b'), Nlink: 2, Mtime: 1700000001},
			{Path: "/dir/data.link", Hardlink: "/dir/data"},
			{Path: "/dir/inline", Mode: 0o600, Content: []byte("k=v\n"), Mtime: 1700000002},
			{Path: "/dir/link", Mode: os.ModeSymlink | 0o777, Linkname: "data"},
			{Path: "/dev-null", Mode: os.ModeDevice | os.ModeCharDevice | 0o666, Devmajor: 1, Devminor: 3},
			{Path: "/fifo", Mode: os.ModeNamedPipe | 0o600},
			{Path: "/suid", Mode: os.ModeSetuid | 0o755, Size: 100, Digest: d('c'), Verity: d('e')},
		}},
		{name: "no root entry", want: "45ecefdef858dff0c96e28f56dbca06485cb886f063f900dbe9dd36dbf6b77af", entries: []Entry{dir("/only"), stored("/only/file", 65)}},
		// The image has a short and a long inode form; these values sit on
		// both sides of what the short one holds.
		{name: "inode form limits", want: "9649f2ab95d6d09d1f4b9d64de0200610c572d07d2d6688a2431b10011b4fa73", entries: []Entry{
			dir("/"),
			{Path: "/uid-short", Mode: 0o644, UID: 65535, Content: []byte("x")},
			{Path: "/uid-long", Mode: 0o644, UID: 65536, Content: []byte("x")},
			{Path: "/gid-short", Mode: 0o644, GID: 65535, Content: []byte("x")},
			{Path: "/gid-long", Mode: 0o644, GID: 65536, Content: []byte("x")},
			{Path: "/id-largest", Mode: 0o644, UID: 1<<31 - 1, GID: 1<<31 - 1, Content: []byte("x")},
			{Path: "/later", Mode: 0o644, Mtime: 1, Content: []byte("x")},
			{Path: "/later-nsec", Mode: 0o644, MtimeNsec: 999999999, Content: []byte("x")},
			stored("/size-smallest", InlineContentMax+1),
			stored("/size-block", 4096),
			stored("/size-short", 1<<32-1),
			stored("/size-long", 1<<32),
			stored("/size-huge", 1<<40),
		}},
		{name: "time before 1970", want: "38c8dce3d1a3897ad9ab5cb88a0eb3c2b2d8bef2ce87773213fb5607630f3f50", noRust: "it does not parse a negative time", entries: []Entry{
			{Path: "/", Mode: os.ModeDir | 0o755, Mtime: 5},
			{Path: "/old", Mode: 0o644, Mtime: -1, MtimeNsec: 1, Content: []byte("x")},
		}},
		{name: "directory over several blocks", want: "b997ac0543f299e8339baad351064337a940daee4599a376d9e7881e087b9a57", entries: bigDir},
		{name: "xattrs", want: "24791027fd11e1460a39ddaf8c1fb6a18fb1703d3477d52225f170024015c45c", entries: xattrs},
		{name: "inline content", want: "e2e2f7b1ce53024d15b4fbca878c7382522e189d953d884d4c7faebbe878fd50", entries: []Entry{
			dir("/"),
			{Path: "/empty", Mode: 0o644, Content: []byte{}},
			{Path: "/one", Mode: 0o644, Content: []byte("1")},
			{Path: "/largest", Mode: 0o644, Content: bytes.Repeat([]byte(" \n\t\\-"), 13)[:InlineContentMax]},
		}},
		{name: "symlinks", want: "e1b0f3b10f6a6b5b64c24a16ac411a2dacf03250895add53e7e2192d992db407", entries: []Entry{
			dir("/"),
			{Path: "/short", Mode: os.ModeSymlink | 0o777, Linkname: "s"},
			{Path: "/dash", Mode: os.ModeSymlink | 0o777, Linkname: "-"},
			{Path: "/long", Mode: os.ModeSymlink | 0o777, Linkname: strings.Repeat("t", 1024)},
		}},
		{name: "symlink of 4000 bytes", want: "e76ea3d5b4269af20a30c33160a5ac9fdddfbffd0e504a2fb07e1330d5a9c8b0", noRust: "it takes a target of at most 1024 bytes", entries: []Entry{
			{Path: "/longer", Mode: os.ModeSymlink | 0o777, Linkname: strings.Repeat("t", 4000)},
		}},
		{name: "special files", want: "c8d7e9c7454e84873f637ce2a3571503c41183b9b401ce5fc546d837dae0e12e", entries: []Entry{
			dir("/"), dir("/d"),
			{Path: "/d/whiteout", Mode: os.ModeDevice | os.ModeCharDevice},
			{Path: "/d/sock", Mode: os.ModeSocket | 0o600},
			{Path: "/d/fifo", Mode: os.ModeNamedPipe | 0o600},
			{Path: "/d/blk", Mode: os.ModeDevice | 0o660, Devmajor: 4095, Devminor: 1048575},
			{Path: "/d/chr", Mode: os.ModeDevice | os.ModeCharDevice | 0o666, Devmajor: 4095, Devminor: 1048575},
			{Path: "/d/sticky", Mode: os.ModeDir | os.ModeSticky | os.ModeSetgid | 0o777},
		}},
		// The image gives the root 256 whiteouts named 00 to ff; a name of
		// the tree takes the place of one.
		{name: "root names of the whiteouts", want: "ebae5a08568cc4081a31680d5e58f48a56e9e1bacf92962ed452cf50df4d0bec", entries: []Entry{
			dir("/"), stored("/00", 100), dir("/ff"), stored("/ff/child", 100),
			{Path: "/0a", Mode: os.ModeSymlink | 0o777, Linkname: "00"},
		}},
		// mkcomposefs takes this much xattr text in a dump line and no more.
		{name: "xattr text at the dump limit", want: "67edd125589b10e60acf0d1776cbb28f4976888e4c973c4c0100bb089a9608a5", entries: []Entry{
			{Path: "/f", Mode: 0o644, Content: []byte("x"), Xattrs: map[string]string{"user.a": strings.Repeat("\x01", 16382)}},
		}},
		{name: "hard link before its target", want: "c8ed7111bc5867375d89ac8dbd83ed097d54425064322b1872942ec662c1dbbb", noRust: "it wants the target first", entries: []Entry{
			dir("/"),
			{Path: "/a-link", Hardlink: "/z-target"},
			{Path: "/z-target", Mode: 0o644, Size: 100, Digest: d('a'), Verity: d('b'), Nlink: 2},
		}},
	}
}

// TestWriteImageMatchesMkcomposefs proves WriteImage writes the image
// mkcomposefs 1.0.8 writes for the dump of the same entries. The recorded
// digests make that hold without the tools; with mkcomposefs on PATH its
// output is compared too, and so is that of the Rust mkcomposefs (cfsctl).
func TestWriteImageMatchesMkcomposefs(t *testing.T) {
	mkcomposefs, _ := exec.LookPath("mkcomposefs")
	cfsctl, _ := exec.LookPath("cfsctl")
	if (mkcomposefs == "" || cfsctl == "") && os.Getenv("OCICFS_TEST_REQUIRE_TOOLS") != "" {
		t.Fatal("mkcomposefs or cfsctl not found, and OCICFS_TEST_REQUIRE_TOOLS is set")
	}
	for _, tc := range imageCases() {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ours := filepath.Join(dir, "ours.cfs")
			if err := WriteImage(context.Background(), ours, tc.entries); err != nil {
				t.Fatalf("WriteImage: %v", err)
			}
			image := mustRead(t, ours)
			if got := fmt.Sprintf("%x", sha256.Sum256(image)); got != tc.want {
				t.Errorf("image sha256 = %s, want %s", got, tc.want)
			}

			var dump bytes.Buffer
			if err := WriteDump(&dump, tc.entries); err != nil {
				t.Fatalf("WriteDump: %v", err)
			}
			dumpPath := filepath.Join(dir, "image.dump")
			mustWriteFile(t, dumpPath, dump.Bytes())
			if mkcomposefs != "" {
				ref := filepath.Join(dir, "c.cfs")
				runCmd(t, mkcomposefs, "--min-version=1", "--max-version=1", "--from-file", dumpPath, ref)
				if !bytes.Equal(image, mustRead(t, ref)) {
					t.Error("mkcomposefs wrote a different image from the dump")
				}
			}
			if cfsctl != "" && tc.noRust == "" {
				ref := filepath.Join(dir, "rust.cfs")
				runCmd(t, cfsctl, "mkcomposefs", "--min-version=1", "--max-version=1", "--from-file", dumpPath, ref)
				if !bytes.Equal(image, mustRead(t, ref)) {
					t.Error("the Rust mkcomposefs wrote a different image from the dump")
				}
			}
		})
	}
}

func TestWriteImageRejects(t *testing.T) {
	device := os.ModeDevice | os.ModeCharDevice | 0o600
	tests := []struct {
		name  string
		entry Entry
		want  string
	}{
		{"missing fs-verity digest", Entry{Path: "/f", Mode: 0o644, Size: 100, Digest: d('a')}, "fs-verity digest"},
		{"malformed fs-verity digest", Entry{Path: "/f", Mode: 0o644, Size: 100, Digest: d('a'), Verity: "abcd"}, "fs-verity digest"},
		{"fs-verity digest of another algorithm", Entry{Path: "/f", Mode: 0o644, Size: 100, Digest: d('a'), Verity: digest.Digest("sha512:" + strings.Repeat("b", 128))}, "fs-verity digest"},
		{"xattr text over the dump limit", Entry{Path: "/f", Mode: 0o644, Content: []byte("x"), Xattrs: map[string]string{"user.a": strings.Repeat("\x01", 16382) + "a"}}, "xattrs of 65536 bytes in the dump"},
		{"negative uid", Entry{Path: "/f", Mode: 0o644, UID: -1, Content: []byte("x")}, "uid -1"},
		{"negative gid", Entry{Path: "/f", Mode: 0o644, GID: -1, Content: []byte("x")}, "gid -1"},
		{"negative nanoseconds", Entry{Path: "/f", Mode: 0o644, MtimeNsec: -1, Content: []byte("x")}, "mtime nanoseconds -1"},
		{"nanoseconds of a second", Entry{Path: "/f", Mode: 0o644, MtimeNsec: 1e9, Content: []byte("x")}, "nanoseconds"},
		{"negative device major", Entry{Path: "/f", Mode: device, Devmajor: -1}, "device major -1"},
		{"device major over 32 bits", Entry{Path: "/f", Mode: device, Devmajor: 1 << 32}, "device major 4294967296"},
		{"device minor over 32 bits", Entry{Path: "/f", Mode: device, Devminor: 1 << 32}, "device minor 4294967296"},
		{"device major over 12 bits", Entry{Path: "/f", Mode: device, Devmajor: 4096}, "device number 4096:0"},
		{"device minor over 20 bits", Entry{Path: "/f", Mode: device, Devminor: 1 << 20}, "device number 0:1048576"},
		{"more links than names", Entry{Path: "/f", Mode: 0o644, Nlink: 2, Content: []byte("x")}, "link count 2, but 1 names"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "image.cfs")
			err := WriteImage(context.Background(), out, []Entry{tc.entry})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("WriteImage error = %v, want one with %q", err, tc.want)
			}
			if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("image left behind: %v", err)
			}
		})
	}
}

func TestWriteImageRejectsHardLinkChain(t *testing.T) {
	out := filepath.Join(t.TempDir(), "image.cfs")
	err := WriteImage(context.Background(), out, []Entry{
		{Path: "/a", Mode: 0o644, Nlink: 2, Content: []byte("x")},
		{Path: "/b", Hardlink: "/a"},
		{Path: "/c", Hardlink: "/b"},
	})
	if err == nil || !strings.Contains(err.Error(), `hard link to the hard link "/b"`) {
		t.Fatalf("WriteImage error = %v, want one about the chain", err)
	}
}

// doneAfter is a context that is done from its nth Err call on.
type doneAfter struct {
	context.Context
	n int
}

func (c *doneAfter) Err() error {
	if c.n--; c.n < 0 {
		return context.Canceled
	}
	return nil
}

// TestWriteImageStopsWhenCancelled cancels a build after its first buffer of
// image bytes and expects it to stop there and leave no image.
func TestWriteImageStopsWhenCancelled(t *testing.T) {
	entries := make([]Entry, 0, 5000)
	for i := range cap(entries) {
		entries = append(entries, stored(fmt.Sprintf("/file-%04d", i), 100))
	}
	out := filepath.Join(t.TempDir(), "image.cfs")
	// The first Err call is the check on entry, the second lets the first
	// buffer through.
	ctx := &doneAfter{Context: context.Background(), n: 2}
	if err := WriteImage(ctx, out, entries); !errors.Is(err, context.Canceled) {
		t.Fatalf("WriteImage error = %v, want context.Canceled", err)
	}
	if ctx.n != -1 {
		t.Fatalf("the context was asked %d more times after it was done", -1-ctx.n)
	}
	if _, err := os.Stat(out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("partial image left behind: %v", err)
	}
}
