// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package gocomposefs

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
	"sort"
	"strings"
)

// The image is an EROFS image with a fixed layout, preceded by a 32-byte
// header. The layout is that of composefs format version 1 as mkcomposefs
// 1.0.8 writes it, so that the same tree gives the same bytes:
//
//   - the header, then the superblock, then the inodes, all from block 0;
//   - inodes breadth first, the children of a directory by name;
//   - an xattr that more than one inode has, once in a table after the inodes;
//   - the data of directories and of files stored in the image, after that;
//   - the earliest mtime as the build time, so that an inode with that mtime
//     and small enough numbers takes the 32-byte form.
//
// A file whose data is outside the image has 4-byte chunk entries that point
// nowhere. The image does not set the chunked-file feature flag, because
// libcomposefs does not.
const (
	cfsMagic         = 0xd078629a
	cfsHeaderVersion = 1
	cfsFlagHasACL    = 1
	cfsFormatVersion = 1

	// The most shared xattrs one inode refers to; further ones stay inline.
	cfsMaxSharedXattrs = 0x80

	// What libcomposefs accepts; anything beyond is an error here too.
	cfsMaxNameLen       = 255
	cfsMaxSymlinkLen    = 4095
	cfsMaxPayloadLen    = 4095
	cfsMaxInlineContent = 5000
	cfsMaxChunks        = 1024
	cfsMaxXattrNameLen  = 255
	cfsMaxXattrValueLen = 0xFFFF
	cfsMaxXattrsLen     = 0x7FFF // the xattrs an entry gives its inode, as libcomposefs counts them

	// libcomposefs checks the length of a trusted.overlay. name before it
	// puts another "overlay." into it.
	cfsEscapedXattrPrefix = "trusted.overlay.overlay."
	cfsEscapeLen          = len("overlay.")

	cfsBlockSize = 4096
	cfsSlotSize  = 32
)

// inode is one inode of the image: what the tree gives it, then where the
// layout puts it.
type inode struct {
	path     string
	mode     uint16 // st_mode
	uid, gid uint32
	mtime    int64
	mtimeNs  uint32
	size     uint64 // the size the tree gives a regular file, device, fifo or socket
	nlink    uint32
	rdev     uint32
	symlink  string
	content  []byte // regular file data stored in the image
	external bool   // regular file whose data is outside the image
	xattrMap map[string]string
	children []cfsDirent // directories: the names in it, "." and ".." aside
	parent   *inode

	dirents  []cfsDirent // directories: every name, "." and ".." included, sorted
	xattrs   []cfsXattr  // sorted by key
	ino      uint32
	nBlocks  int // whole data blocks
	tail     int // bytes stored after the inode
	compact  bool
	xattrLen int
	ipad     int // padding in front of the inode
	nid      uint64
}

type cfsDirent struct {
	name string
	node *inode
	link bool // a further name of the inode, which is stored elsewhere
}

type cfsXattr struct {
	key, value string
	shared     int // offset in the shared xattr table, or -1
}

func (n *inode) fileType() uint16 { return n.mode & statTypeMask }

// cfsMaxMetadata is the most bytes of inodes and shared xattrs an image may
// have: an offset is an int, and one inode or xattr is far smaller than the
// megabyte kept free here.
const cfsMaxMetadata = math.MaxInt - 1<<20

// cfsSharedXattrsFit reports whether inodes can name every shared xattr of a
// table of this length: they do by its offset in 4-byte units, as a uint32,
// from the start of the table's block.
func cfsSharedXattrsFit(sharedLen int64) bool {
	return sharedLen/4 <= math.MaxUint32-cfsBlockSize
}

// cfsOutBufferSize is the size of the buffer the image is written through.
const cfsOutBufferSize = 256 << 10

// cfsOut writes the image in order through a fixed-size buffer and counts the
// bytes, which the padding needs. It keeps the first write error.
type cfsOut struct {
	w   *bufio.Writer
	pos int
	err error
}

func (o *cfsOut) Write(p []byte) (int, error) {
	o.pos += len(p)
	n, err := o.w.Write(p)
	if err != nil && o.err == nil {
		o.err = err
	}
	return n, err
}

func (o *cfsOut) write(p []byte)       { _, _ = o.Write(p) }
func (o *cfsOut) writeString(s string) { o.write([]byte(s)) }
func (o *cfsOut) zeros(n int)          { o.write(make([]byte, n)) }

// pad writes zeros up to the next multiple of align.
func (o *cfsOut) pad(align int) {
	if r := o.pos % align; r != 0 {
		o.zeros(align - r)
	}
}

// writeImage writes the tree under root as a composefs version 1 image.
// Nothing is written when the tree cannot be laid out.
func writeImage(out io.Writer, root *inode) error {
	order := cfsOrder(root)
	if uint64(len(order)) > math.MaxUint32 {
		return fmt.Errorf("composefs: %d inodes, at most %d", len(order), uint32(math.MaxUint32))
	}

	minSec, minNs, hasACL := cfsEarliest(order)

	shared := cfsShareXattrs(order)
	sharedLen := 0
	for _, x := range shared {
		if sharedLen += cfsXattrEntryLen(x.key, x.value); sharedLen > cfsMaxMetadata {
			return errors.New("composefs: more shared xattrs than an image holds")
		}
	}

	inodesEnd, dataBlocks, err := cfsPlaceInodes(order, minSec, minNs)
	if err != nil {
		return err
	}
	if !cfsSharedXattrsFit(int64(sharedLen)) || inodesEnd > cfsMaxMetadata-sharedLen {
		return fmt.Errorf("composefs: %d bytes of inodes and %d of shared xattrs, more than an image holds", inodesEnd, sharedLen)
	}
	dataStart := roundUp(inodesEnd+sharedLen, cfsBlockSize)
	blocks := dataStart/cfsBlockSize + dataBlocks
	if uint64(blocks) > math.MaxUint32 { // #nosec G115 -- a block count is not negative
		return fmt.Errorf("composefs: image of %d blocks, at most %d", blocks, uint32(math.MaxUint32))
	}

	buf := &cfsOut{w: bufio.NewWriterSize(out, cfsOutBufferSize)}
	var hdr [superBlockOffset]byte
	binary.LittleEndian.PutUint32(hdr[0:], cfsMagic)
	binary.LittleEndian.PutUint32(hdr[4:], cfsHeaderVersion)
	if hasACL {
		binary.LittleEndian.PutUint32(hdr[8:], cfsFlagHasACL)
	}
	binary.LittleEndian.PutUint32(hdr[12:], cfsFormatVersion)
	buf.write(hdr[:])

	sb := superBlock{
		MagicNumber:   erofsMagic,
		FeatureCompat: featureCompatMtime | featureCompatXattrFilter,
		BlkSizeBits:   12,
		RootNid:       uint16(order[0].nid), // #nosec G115 -- the root is the first inode, right after the superblock
		Inos:          uint64(len(order)),
		BuildTime:     uint64(minSec), // #nosec G115 -- a time before 1970 is stored in two's complement
		BuildTimeNs:   minNs,
		Blocks:        uint32(blocks), // #nosec G115 -- checked above
		MetaBlkAddr:   0,
		XattrBlkAddr:  uint32(inodesEnd / cfsBlockSize), // #nosec G115 -- within the blocks checked above
	}
	_ = binary.Write(buf, binary.LittleEndian, &sb)

	// Data blocks are handed out in inode order.
	nextBlock := dataStart / cfsBlockSize
	for _, n := range order {
		blk := 0
		if n.nBlocks > 0 {
			blk = nextBlock
			nextBlock += n.nBlocks
		}
		n.writeInode(buf, uint32(blk), inodesEnd%cfsBlockSize)
		if buf.err != nil {
			return fmt.Errorf("composefs: write: %w", buf.err)
		}
	}
	buf.pad(cfsSlotSize)
	for _, x := range shared {
		cfsWriteXattr(buf, x.key, x.value)
	}
	buf.pad(cfsBlockSize)
	for _, n := range order {
		n.writeDataBlocks(buf)
		if buf.err != nil {
			return fmt.Errorf("composefs: write: %w", buf.err)
		}
	}
	if err := buf.w.Flush(); err != nil {
		return fmt.Errorf("composefs: write: %w", err)
	}
	return nil
}

// cfsOrder returns the inodes of the tree in the order composefs stores
// them: breadth first, children by name. An inode with several names is
// stored at the name that is not a link. It also fills in the directory
// entries and the link counts of directories.
func cfsOrder(root *inode) []*inode {
	root.parent = root
	order := []*inode{root}
	for i := 0; i < len(order); i++ {
		n := order[i]
		n.ino = uint32(i)
		if n.fileType() != statTypeDir {
			continue
		}
		n.nlink = 2
		sort.Slice(n.children, func(a, b int) bool { return n.children[a].name < n.children[b].name })
		for _, d := range n.children {
			if !d.link {
				order = append(order, d.node)
			}
			if d.node.fileType() == statTypeDir {
				n.nlink++
			}
		}
		n.dirents = append(append(make([]cfsDirent, 0, len(n.children)+2), n.children...),
			cfsDirent{name: ".", node: n}, cfsDirent{name: "..", node: n.parent})
		sort.Slice(n.dirents, func(a, b int) bool { return n.dirents[a].name < n.dirents[b].name })
	}
	return order
}

// cfsEarliest returns the earliest mtime of the tree, which is the build time
// of the image, and whether any inode has an ACL.
func cfsEarliest(order []*inode) (sec int64, ns uint32, hasACL bool) {
	sec, ns = order[0].mtime, order[0].mtimeNs
	for _, n := range order {
		if n.mtime < sec || (n.mtime == sec && n.mtimeNs < ns) {
			sec, ns = n.mtime, n.mtimeNs
		}
		if _, ok := n.xattrMap["system.posix_acl_access"]; ok {
			hasACL = true
		}
		if _, ok := n.xattrMap["system.posix_acl_default"]; ok {
			hasACL = true
		}
	}
	return sec, ns, hasACL
}

// cfsPlaceInodes gives every inode its form, its padding and its nid. It
// returns the offset at which the inodes end and the number of data blocks
// they need.
func cfsPlaceInodes(order []*inode, minSec int64, minNs uint32) (inodesEnd, dataBlocks int, err error) {
	// Inodes start right after the superblock; nids count from the start of
	// the block.
	pos := superBlockOffset + sizeSuperBlock
	for _, n := range order {
		if pos > cfsMaxMetadata {
			return 0, 0, errors.New("composefs: more inodes and xattrs than an image holds")
		}
		n.layoutData()
		// A device, fifo or socket stores no size, but the one the tree
		// gives it still counts here.
		size := n.size
		if n.fileType() == statTypeDir || n.fileType() == statTypeSymlink {
			size = n.isize()
		}
		n.compact = n.mtime == minSec && n.mtimeNs == minNs &&
			n.nlink <= 0xFFFF && n.uid <= 0xFFFF && n.gid <= 0xFFFF &&
			size <= 0xFFFFFFFF
		n.xattrLen = n.xattrAreaLen()

		aligned := roundUp(pos, cfsSlotSize)
		n.ipad = aligned - pos
		pos = aligned
		extra := n.padForTail(pos)
		n.ipad += extra
		pos += extra
		if n.external && n.nBlocks > 0 {
			// libcomposefs moves the chunk entries to a block of their
			// own here, where a reader does not look for them.
			_, chunks := cfsChunking(n.size)
			return 0, 0, fmt.Errorf("composefs: %s: no room for the %d chunk entries of a file of %d bytes", n.path, chunks, n.size)
		}

		n.nid = uint64(pos / cfsSlotSize) // #nosec G115 -- an offset is not negative
		dataBlocks += n.nBlocks
		pos += n.inodeLen() + n.xattrLen + n.tail
	}
	return roundUp(pos, cfsSlotSize), dataBlocks, nil
}

// cfsValidate rejects an inode that libcomposefs would not write.
func cfsValidate(n *inode) error {
	switch n.fileType() {
	case statTypeDir, statTypeChrdev, statTypeBlkdev, statTypeFifo, statTypeSock:
	case statTypeSymlink:
		if l := len(n.symlink); l == 0 || l > cfsMaxSymlinkLen || strings.IndexByte(n.symlink, 0) >= 0 {
			return fmt.Errorf("composefs: %s: symlink target of %d bytes, want 1 to %d and no NUL", n.path, l, cfsMaxSymlinkLen)
		}
	case statTypeReg:
		if n.external {
			// One block of chunk entries at most.
			if chunkBits, _ := cfsChunking(n.size); n.size > cfsMaxChunks<<chunkBits {
				return fmt.Errorf("composefs: %s: a file of %d bytes outside the image needs more than %d chunks", n.path, n.size, cfsMaxChunks)
			}
		} else if n.size > cfsMaxInlineContent {
			return fmt.Errorf("composefs: %s: %d bytes of data in the image, at most %d", n.path, n.size, cfsMaxInlineContent)
		}
	default:
		return fmt.Errorf("composefs: %s: invalid file type %#o", n.path, n.fileType())
	}

	for k, v := range n.xattrMap {
		l := len(k)
		if strings.HasPrefix(k, cfsEscapedXattrPrefix) {
			l -= cfsEscapeLen
		}
		if l == 0 || l > cfsMaxXattrNameLen || strings.IndexByte(k, 0) >= 0 {
			return fmt.Errorf("composefs: %s: xattr name %q: want 1 to %d bytes and no NUL", n.path, k, cfsMaxXattrNameLen)
		}
		if len(v) > cfsMaxXattrValueLen {
			return fmt.Errorf("composefs: %s: xattr %s: value of %d bytes, at most %d", n.path, k, len(v), cfsMaxXattrValueLen)
		}
	}
	return nil
}

// cfsShareXattrs sorts the xattrs of every inode, moves every xattr that
// more than one inode carries to the shared table and returns the table in
// its on-disk order.
func cfsShareXattrs(order []*inode) []cfsXattr {
	type kv struct{ key, value string }
	count := map[kv]int{}
	for _, n := range order {
		n.xattrs = n.xattrs[:0]
		for k, v := range n.xattrMap {
			n.xattrs = append(n.xattrs, cfsXattr{key: k, value: v, shared: -1})
			count[kv{k, v}]++
		}
		sort.Slice(n.xattrs, func(i, j int) bool { return n.xattrs[i].key < n.xattrs[j].key })
	}
	var table []cfsXattr
	for k, c := range count {
		if c > 1 {
			table = append(table, cfsXattr{key: k.key, value: k.value})
		}
	}
	// Descending by key, then longer values first, then descending by value.
	sort.Slice(table, func(i, j int) bool {
		a, b := table[i], table[j]
		if a.key != b.key {
			return a.key > b.key
		}
		if len(a.value) != len(b.value) {
			return len(a.value) > len(b.value)
		}
		return a.value > b.value
	})
	offsets := map[kv]int{}
	off := 0
	for i := range table {
		offsets[kv{table[i].key, table[i].value}] = off
		off += cfsXattrEntryLen(table[i].key, table[i].value)
	}
	for _, n := range order {
		nShared := 0
		for i := range n.xattrs {
			x := &n.xattrs[i]
			if off, ok := offsets[kv{x.key, x.value}]; ok && nShared < cfsMaxSharedXattrs {
				x.shared = off
				nShared++
			}
		}
	}
	return table
}

// layoutData decides how much of the inode's data goes to whole blocks and
// how much is stored after the inode.
func (n *inode) layoutData() {
	switch n.fileType() {
	case statTypeDir:
		runs := n.direntRuns()
		last := 0
		for _, d := range runs[len(runs)-1] {
			last += sizeDirent + len(d.name)
		}
		n.nBlocks = len(runs) - 1
		// Never more than half a block after the inode.
		if last > cfsBlockSize/2 {
			n.nBlocks++
			last = 0
		}
		n.tail = last
	case statTypeSymlink:
		n.tail = len(n.symlink)
	case statTypeReg:
		switch {
		case n.content != nil:
			n.nBlocks = len(n.content) / cfsBlockSize
			n.tail = len(n.content) % cfsBlockSize
			if n.tail > cfsBlockSize/2 {
				n.nBlocks++
				n.tail = 0
			}
		case n.external:
			_, chunks := cfsChunking(n.size)
			n.tail = chunks * 4
		}
	}
}

// cfsChunking returns the chunk size, as a power of two, and the number of
// chunks for a file of the given size: as few chunks as the format allows.
func cfsChunking(size uint64) (chunkBits, chunks int) {
	chunkBits = bits.Len64(size - 1)
	if chunkBits < 12 {
		chunkBits = 12
	}
	if chunkBits-12 > layoutChunkFormatBits {
		chunkBits = layoutChunkFormatBits + 12
	}
	return chunkBits, int((size + 1<<chunkBits - 1) >> chunkBits) // #nosec G115 -- a size below 2^63 has at most 2^20 chunks of the largest size
}

// isize is the inode's i_size.
func (n *inode) isize() uint64 {
	switch n.fileType() {
	case statTypeDir:
		return uint64(n.nBlocks)*cfsBlockSize + uint64(n.tail) // #nosec G115 -- block counts and tails are not negative
	case statTypeReg:
		return n.size
	case statTypeSymlink:
		return uint64(len(n.symlink))
	}
	return 0
}

func (n *inode) inodeLen() int {
	if n.compact {
		return sizeInodeCompact
	}
	return sizeInodeExtended
}

func (n *inode) xattrAreaLen() int {
	if len(n.xattrs) == 0 {
		return 0
	}
	l := sizeXattrBodyHeader
	for _, x := range n.xattrs {
		if x.shared >= 0 {
			l += 4
		} else {
			l += cfsXattrEntryLen(x.key, x.value)
		}
	}
	return roundUp(l, 4)
}

// padForTail returns the padding to put in front of an inode at pos so that
// the data after it does not cross a block boundary. Data that cannot be made
// to fit moves to a block of its own.
func (n *inode) padForTail(pos int) int {
	nonTail := n.inodeLen() + n.xattrLen
	total := nonTail + n.tail

	if n.fileType() == statTypeSymlink {
		// Keep the target with the inode when they fit in one block.
		crosses := pos/cfsBlockSize != (pos+total-1)/cfsBlockSize
		if total/cfsBlockSize > 0 {
			n.nBlocks++
			n.tail = 0
		}
		if crosses {
			return roundUp(pos, cfsBlockSize) - pos
		}
		return 0
	}

	rem := cfsBlockSize - (pos+nonTail)%cfsBlockSize
	if rem >= n.tail {
		return 0
	}
	// Start the tail in the next block.
	pad := roundUp(rem, cfsSlotSize)
	if n.tail <= cfsBlockSize-(pos+nonTail+pad)%cfsBlockSize {
		return pad
	}
	n.nBlocks++
	n.tail = 0
	return roundUp(pos, cfsBlockSize) - pos
}

// writeInode writes the padding in front of the inode, the inode in its
// 32-byte or 64-byte form, its xattrs and what is stored right behind it: the
// chunk entries of a file whose data is elsewhere, or the last bytes of the
// data. blkAddr is the first data block of the inode; sharedBase is the
// offset of the shared xattr table in its block.
func (n *inode) writeInode(buf *cfsOut, blkAddr uint32, sharedBase int) {
	buf.zeros(n.ipad)

	layout := uint16(layoutFlatPlain)
	if n.tail > 0 {
		layout = layoutFlatInline
	}
	size := n.isize()
	data := blkAddr
	switch n.fileType() {
	case statTypeChrdev, statTypeBlkdev:
		data = n.rdev
	case statTypeReg:
		if n.external {
			layout = layoutChunkBased
			chunkBits, _ := cfsChunking(n.size)
			data = uint32(chunkBits - 12) // #nosec G115 -- at most layoutChunkFormatBits
		}
	case statTypeSymlink:
		if n.nBlocks == 0 {
			size = uint64(n.tail) // #nosec G115 -- a tail is not negative
		}
	}

	if n.compact {
		_ = binary.Write(buf, binary.LittleEndian, &inodeCompact{
			Format:     layout << 1,
			XattrCount: xattrCount(n.xattrLen),
			Mode:       n.mode,
			Nlink:      uint16(n.nlink), // #nosec G115 -- a compact inode has values that fit
			Size:       uint32(size),    // #nosec G115 -- a compact inode has values that fit
			InodeData:  data,
			Inode:      n.ino,
			UID:        uint16(n.uid), // #nosec G115 -- a compact inode has values that fit
			GID:        uint16(n.gid), // #nosec G115 -- a compact inode has values that fit
		})
	} else {
		_ = binary.Write(buf, binary.LittleEndian, &inodeExtended{
			Format:     layout<<1 | 1,
			XattrCount: xattrCount(n.xattrLen),
			Mode:       n.mode,
			Size:       size,
			InodeData:  data,
			Inode:      n.ino,
			UID:        n.uid,
			GID:        n.gid,
			Mtime:      uint64(n.mtime), // #nosec G115 -- a time before 1970 is stored in two's complement
			MtimeNs:    n.mtimeNs,
			Nlink:      n.nlink,
		})
	}

	if n.xattrLen > 0 {
		start := buf.pos
		filter := uint32(0)
		nShared := uint8(0)
		for _, x := range n.xattrs {
			index, suffix := xattrSplit(x.key)
			filter |= 1 << (xxh32([]byte(suffix), xattrFilterSeed+uint32(index)) & 31)
			if x.shared >= 0 {
				nShared++
			}
		}
		_ = binary.Write(buf, binary.LittleEndian, &xattrHeader{NameFilter: ^filter, SharedCount: nShared})
		for _, x := range n.xattrs {
			if x.shared >= 0 {
				_ = binary.Write(buf, binary.LittleEndian, uint32((sharedBase+x.shared)/4)) // #nosec G115 -- writeImage checks the size of the shared xattrs
			}
		}
		for _, x := range n.xattrs {
			if x.shared < 0 {
				cfsWriteXattr(buf, x.key, x.value)
			}
		}
		buf.zeros(start + n.xattrLen - buf.pos)
	}

	if n.tail == 0 {
		return
	}
	switch n.fileType() {
	case statTypeDir:
		_, tail := n.direntChunks()
		cfsWriteDirents(buf, tail)
	case statTypeSymlink:
		buf.writeString(n.symlink)
	case statTypeReg:
		if n.external {
			// 4-byte chunk entries with no block: the data is elsewhere.
			buf.write(bytes.Repeat([]byte{0xff}, n.tail))
		} else {
			buf.write(n.content[len(n.content)-n.tail:])
		}
	}
}

func (n *inode) writeDataBlocks(buf *cfsOut) {
	if n.nBlocks == 0 {
		return
	}
	switch n.fileType() {
	case statTypeDir:
		blocks, _ := n.direntChunks()
		for _, b := range blocks {
			cfsWriteDirents(buf, b)
			buf.pad(cfsBlockSize)
		}
	case statTypeSymlink:
		buf.writeString(n.symlink)
		buf.pad(cfsBlockSize)
	case statTypeReg:
		buf.write(n.content[:min(len(n.content), n.nBlocks*cfsBlockSize)])
		buf.pad(cfsBlockSize)
	}
}

// direntRuns splits the directory's names into runs that each fit one block.
// There is at least one: a directory always has "." and "..".
func (n *inode) direntRuns() [][]cfsDirent {
	var runs [][]cfsDirent
	used, first := 0, 0
	for i, d := range n.dirents {
		l := sizeDirent + len(d.name)
		if used+l > cfsBlockSize {
			runs = append(runs, n.dirents[first:i])
			used, first = 0, i
		}
		used += l
	}
	return append(runs, n.dirents[first:])
}

// direntChunks returns the runs that fill the directory's whole blocks and
// the run stored after the inode, which is nil when the last run has a block
// of its own.
func (n *inode) direntChunks() (blocks [][]cfsDirent, tail []cfsDirent) {
	runs := n.direntRuns()
	if n.nBlocks == len(runs) {
		return runs, nil
	}
	return runs[:n.nBlocks], runs[n.nBlocks]
}

func cfsWriteDirents(buf *cfsOut, dirents []cfsDirent) {
	nameOff := len(dirents) * sizeDirent
	for _, d := range dirents {
		_ = binary.Write(buf, binary.LittleEndian, &dirent{
			Nid:      d.node.nid,
			NameOff:  uint16(nameOff), // #nosec G115 -- an offset within one block
			FileType: fileType(d.node.mode),
		})
		nameOff += len(d.name)
	}
	for _, d := range dirents {
		buf.writeString(d.name)
	}
}

func fileType(mode uint16) uint8 {
	switch mode & statTypeMask {
	case statTypeReg:
		return fileTypeReg
	case statTypeDir:
		return fileTypeDir
	case statTypeChrdev:
		return fileTypeChrdev
	case statTypeBlkdev:
		return fileTypeBlkdev
	case statTypeFifo:
		return fileTypeFifo
	case statTypeSock:
		return fileTypeSock
	case statTypeSymlink:
		return fileTypeSymlink
	}
	return 0
}

// xattrSplit splits an xattr name into the index of its prefix and the rest
// of the name.
func xattrSplit(key string) (uint8, string) {
	for _, p := range xattrPrefixes {
		if strings.HasPrefix(key, p.prefix) {
			return p.index, key[len(p.prefix):]
		}
	}
	return 0, key
}

// xattrCount encodes the size of an inode's xattr area as i_xattr_icount.
func xattrCount(xattrLen int) uint16 {
	if xattrLen == 0 {
		return 0
	}
	return uint16((xattrLen-sizeXattrBodyHeader)/sizeXattrEntry) + 1 // #nosec G115 -- the xattrs of an inode are limited to cfsMaxXattrsLen and the few the writer adds
}

func cfsXattrEntryLen(key, value string) int {
	_, suffix := xattrSplit(key)
	return roundUp(sizeXattrEntry+len(suffix)+len(value), 4)
}

func cfsWriteXattr(buf *cfsOut, key, value string) {
	index, suffix := xattrSplit(key)
	_ = binary.Write(buf, binary.LittleEndian, &xattrEntry{
		NameLen:   uint8(len(suffix)), // #nosec G115 -- at most cfsMaxXattrNameLen
		NameIndex: index,
		ValueLen:  uint16(len(value)), // #nosec G115 -- at most cfsMaxXattrsLen
	})
	buf.writeString(suffix)
	buf.writeString(value)
	buf.pad(4)
}

func roundUp(v, align int) int { return (v + align - 1) / align * align }

// xxh32 is the 32-bit xxHash, which EROFS uses for the xattr name filter.
func xxh32(b []byte, seed uint32) uint32 {
	const (
		p1 = 2654435761
		p2 = 2246822519
		p3 = 3266489917
		p4 = 668265263
		p5 = 374761393
	)
	round := func(acc, in uint32) uint32 {
		return bits.RotateLeft32(acc+in*p2, 13) * p1
	}
	n := len(b)
	var h uint32
	if n >= 16 {
		v1, v2, v3, v4 := seed+p1+p2, seed+p2, seed, seed-p1
		for ; len(b) >= 16; b = b[16:] {
			v1 = round(v1, binary.LittleEndian.Uint32(b[0:]))
			v2 = round(v2, binary.LittleEndian.Uint32(b[4:]))
			v3 = round(v3, binary.LittleEndian.Uint32(b[8:]))
			v4 = round(v4, binary.LittleEndian.Uint32(b[12:]))
		}
		h = bits.RotateLeft32(v1, 1) + bits.RotateLeft32(v2, 7) + bits.RotateLeft32(v3, 12) + bits.RotateLeft32(v4, 18)
	} else {
		h = seed + p5
	}
	h += uint32(n) // #nosec G115 -- the hash adds the length modulo 2^32
	for ; len(b) >= 4; b = b[4:] {
		h = bits.RotateLeft32(h+binary.LittleEndian.Uint32(b)*p3, 17) * p4
	}
	for _, c := range b {
		h = bits.RotateLeft32(h+uint32(c)*p5, 11) * p1
	}
	h ^= h >> 15
	h *= p2
	h ^= h >> 13
	h *= p3
	h ^= h >> 16
	return h
}
