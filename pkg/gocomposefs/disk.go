// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package gocomposefs

// EROFS on-disk definitions used by the writer.
// See https://docs.kernel.org/filesystems/erofs.html#on-disk-layout.

const (
	erofsMagic       = 0xe0f5e1e2
	superBlockOffset = 1024

	sizeSuperBlock      = 128
	sizeInodeCompact    = 32
	sizeInodeExtended   = 64
	sizeDirent          = 12
	sizeXattrBodyHeader = 12
	sizeXattrEntry      = 4

	layoutFlatPlain       = 0
	layoutFlatInline      = 2
	layoutChunkBased      = 4
	layoutChunkFormatBits = 0x1f

	featureCompatMtime       = 0x2
	featureCompatXattrFilter = 0x4
	xattrFilterSeed          = 0x25BBE08F

	// st_mode file types.
	statTypeMask    = 0o170000
	statTypeSock    = 0o140000
	statTypeSymlink = 0o120000
	statTypeReg     = 0o100000
	statTypeBlkdev  = 0o060000
	statTypeDir     = 0o040000
	statTypeChrdev  = 0o020000
	statTypeFifo    = 0o010000

	// Directory entry file types.
	fileTypeReg     = 1
	fileTypeDir     = 2
	fileTypeChrdev  = 3
	fileTypeBlkdev  = 4
	fileTypeFifo    = 5
	fileTypeSock    = 6
	fileTypeSymlink = 7
)

type superBlock struct {
	MagicNumber      uint32
	Checksum         uint32
	FeatureCompat    uint32
	BlkSizeBits      uint8
	ExtSlots         uint8
	RootNid          uint16
	Inos             uint64
	BuildTime        uint64
	BuildTimeNs      uint32
	Blocks           uint32
	MetaBlkAddr      uint32
	XattrBlkAddr     uint32
	UUID             [16]uint8
	VolumeName       [16]uint8
	FeatureIncompat  uint32
	ComprAlgs        uint16
	ExtraDevices     uint16
	DevtSlotOff      uint16
	DirBlkBits       uint8
	XattrPrefixCount uint8
	XattrPrefixStart uint32
	PackedNid        uint64
	XattrFilterRes   uint8
	Reserved         [23]uint8
}

type inodeCompact struct {
	Format     uint16
	XattrCount uint16
	Mode       uint16
	Nlink      uint16
	Size       uint32
	Reserved   uint32
	InodeData  uint32 // first data block, rdev or chunk format
	Inode      uint32
	UID        uint16
	GID        uint16
	Reserved2  uint32
}

type inodeExtended struct {
	Format     uint16
	XattrCount uint16
	Mode       uint16
	Reserved   uint16
	Size       uint64
	InodeData  uint32 // first data block, rdev or chunk format
	Inode      uint32
	UID        uint32
	GID        uint32
	Mtime      uint64
	MtimeNs    uint32
	Nlink      uint32
	Reserved2  [16]uint8
}

type dirent struct {
	Nid      uint64
	NameOff  uint16
	FileType uint8
	Reserved uint8
}

type xattrHeader struct {
	NameFilter  uint32 // a set bit means no xattr hashes to it
	SharedCount uint8
	Reserved    [7]uint8
}

type xattrEntry struct {
	NameLen   uint8
	NameIndex uint8
	ValueLen  uint16
}

// xattrPrefixes are the name prefixes an xattr entry stores as an index.
// lustre. is left out: libcomposefs does not shorten it.
var xattrPrefixes = [...]struct {
	index  uint8
	prefix string
}{
	{1, "user."},
	{2, "system.posix_acl_access"},
	{3, "system.posix_acl_default"},
	{4, "trusted."},
	{6, "security."},
}
