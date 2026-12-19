package libext

import (
	"fmt"
)

// InodeState says whether an inode slot holds a live file.
type InodeState uint8

const (
	// InodeStateUnreadable: the state could not be established. The error
	// says why: the number is out of range (ErrInvalidInode), the inode or
	// its group's bitmap could not be read, or the two disagree. It is the
	// zero value, so a state read without checking the error is never taken
	// for an answer.
	InodeStateUnreadable InodeState = iota

	// InodeStateInUse: the bitmap marks the slot allocated and the inode has
	// at least one link. The returned Inode carries its Generation.
	InodeStateInUse

	// InodeStateFree: the bitmap marks the slot free and the table agrees, or
	// the inode has no links left. The returned Inode is whatever the table
	// holds - a previous occupant's metadata, or nothing - and must not be read
	// as a live file. For a slot past the part of its group's table that was
	// ever written it is the zero Inode: nothing of this filesystem's lived
	// there.
	InodeStateFree
)

func (s InodeState) String() string {
	switch s {
	case InodeStateInUse:
		return "in-use"
	case InodeStateFree:
		return "free"
	default:
		return "unreadable"
	}
}

// ReadInodeState reads an inode and says whether it is in use, free, or
// cannot be told.
//
// It exists for a caller comparing two states of a volume, who must tell a
// file that is gone from one whose directory could not be read. ReadInode
// cannot answer that: a free slot reads without error.
//
// Free is decided by links rather than by deletion time. The orphan list keeps
// the next orphan's number in i_dtime, so its last member has neither links nor
// a deletion time, and the kernel (ext4_iget) and e2fsck both treat an inode
// without links as not live.
//
// A slot the bitmap marks free is only reported free once its table entry
// agrees, because a bitmap alone can be wrong: a table entry that cannot be
// read leaves the state unreadable rather than taking the bitmap's word for it.
func (fs *FS) ReadInodeState(inodeNum uint32) (Inode, InodeState, error) {
	allocated, err := fs.InodeAllocated(inodeNum)
	if err != nil {
		return Inode{}, InodeStateUnreadable, err
	}
	if !allocated {
		return fs.freeSlotState(inodeNum)
	}
	inode, err := fs.ReadInode(inodeNum)
	if err != nil {
		return Inode{}, InodeStateUnreadable, err
	}
	if inode.LinksCount == 0 {
		return inode, InodeStateFree, nil
	}
	return inode, InodeStateInUse, nil
}

// freeSlotState settles a slot its group's bitmap marks free.
func (fs *FS) freeSlotState(inodeNum uint32) (Inode, InodeState, error) {
	gd, err := fs.group((inodeNum - 1) / fs.sb.InodesPerGroup)
	if err != nil {
		return Inode{}, InodeStateUnreadable, err
	}
	// Past the part of the table ever written, the slot holds whatever the disk
	// held before, which says nothing about this filesystem: the bitmap settles
	// it, and those bytes are not worth handing back.
	if (inodeNum-1)%fs.sb.InodesPerGroup >= fs.usableInodesInGroup(gd) {
		return Inode{}, InodeStateFree, nil
	}
	inode, err := fs.ReadInode(inodeNum)
	if err != nil {
		return Inode{}, InodeStateUnreadable, fmt.Errorf(
			"inode %d is free in the bitmap, but its table entry cannot be read to confirm it: %w",
			inodeNum, err)
	}
	// Still linked and never deleted, in a slot that was written: the bitmap
	// and the table disagree, and nothing here says which is wrong.
	if inode.LinksCount > 0 && inode.DtimeRaw == 0 {
		return inode, InodeStateUnreadable, fmt.Errorf(
			"%w: inode %d is free in the bitmap but linked and not deleted in the table",
			ErrUnsupportedLayout, inodeNum)
	}
	return inode, InodeStateFree, nil
}

func (fs *FS) ReadInode(inodeNum uint32) (Inode, error) {
	raw, err := fs.readInodeRaw(inodeNum)
	if err != nil {
		return Inode{}, err
	}
	return parseInode(raw, inodeNum), nil
}

// readInodeRaw returns an inode's on-disk bytes. The trailing area beyond the
// fixed fields holds extended attributes and inline data, so callers that need
// those work from the raw form rather than the parsed one.
func (fs *FS) readInodeRaw(inodeNum uint32) ([]byte, error) {
	block, offInBlock, err := fs.inodeTableLocation(inodeNum)
	if err != nil {
		return nil, err
	}
	off := fs.blockOffset(block) + offInBlock

	raw := make([]byte, fs.sb.InodeSize)
	if err := fs.readAt(off, raw); err != nil {
		return nil, fmt.Errorf("read inode %d: %w", inodeNum, err)
	}
	// Checksum validation is diagnostic unless Options.VerifyChecksums is set:
	// stale checksums are common in images written by tools that do not
	// maintain them, and refusing to read those would be worse than reporting.
	if err := fs.verifyInodeChecksum(inodeNum, raw); err != nil {
		if fs.opts.VerifyChecksums {
			return nil, err
		}
	}
	return raw, nil
}

func parseInode(raw []byte, inodeNum uint32) Inode {
	mode := le16(raw, InodeOffMode)
	flags := le32(raw, InodeOffFlags)
	sizeLo := le32(raw, InodeOffSizeLo)
	sizeHi := le32(raw, InodeOffSizeHi)

	uid := uint32(le16(raw, InodeOffUIDLo))
	gid := uint32(le16(raw, InodeOffGIDLo))
	blocks := uint64(le32(raw, InodeOffBlocksLo))
	fileACL := uint64(le32(raw, InodeOffFileACLLo))

	if len(raw) >= GoodOldInodeSize {
		uid |= uint32(le16(raw, InodeOffUIDHi)) << 16
		gid |= uint32(le16(raw, InodeOffGIDHi)) << 16
		// The high halves live in osd2 and were previously dropped, which put
		// large-volume xattr blocks out of reach and truncated block counts.
		blocks |= uint64(le16(raw, InodeOffBlocksHi)) << 32
		fileACL |= uint64(le16(raw, InodeOffFileACLHi)) << 32
	}

	isDir := (mode & ModeTypeMask) == ModeDir
	isRegular := (mode & ModeTypeMask) == ModeRegular

	// i_size_high is i_dir_acl for directories on ext2/ext3. Only widen the size
	// where the field really is the high word.
	size := uint64(sizeLo)
	if !isDir {
		size |= uint64(sizeHi) << 32
	}

	inode := Inode{
		Number:      inodeNum,
		Mode:        mode,
		UID:         uid,
		GID:         gid,
		Size:        size,
		LinksCount:  le16(raw, InodeOffLinksCount),
		Blocks512:   blocks,
		Flags:       flags,
		Generation:  le32(raw, InodeOffGeneration),
		FileACL:     fileACL,
		HasExtents:  (flags & InodeFlagExtents) != 0,
		HasInline:   (flags & InodeFlagInlineData) != 0,
		HugeFile:    (flags & InodeFlagHugeFile) != 0,
		IsDirectory: isDir,
		IsRegular:   isRegular,
		IsSymlink:   (mode & ModeTypeMask) == ModeSymlink,
	}
	copy(inode.BlockRaw[:], raw[InodeOffBlockRaw:InodeOffBlockRaw+60])

	// The v1 timestamps are 32-bit seconds. ext4 widens them with a companion
	// "extra" word whose low two bits extend the epoch and whose upper 30 bits
	// carry nanoseconds. Without it every timestamp past 2038-01-19 decodes as a
	// pre-1970 date.
	extraEnd := 0
	if len(raw) > InodeOffExtraISize+2 {
		inode.ExtraISize = le16(raw, InodeOffExtraISize)
		extraEnd = GoodOldInodeSize + int(inode.ExtraISize)
		if extraEnd > len(raw) {
			extraEnd = len(raw)
		}
	}

	hasExtra := func(off int) bool { return off+4 <= extraEnd }

	inode.Atime = decodeTime(le32(raw, InodeOffAtime), extraAt(raw, InodeOffAtimeExtra, hasExtra))
	inode.Ctime = decodeTime(le32(raw, InodeOffCtime), extraAt(raw, InodeOffCtimeExtra, hasExtra))
	inode.Mtime = decodeTime(le32(raw, InodeOffMtime), extraAt(raw, InodeOffMtimeExtra, hasExtra))

	// Deletion time has no extra word: it is always 32-bit seconds.
	inode.DtimeRaw = le32(raw, InodeOffDtime)
	inode.Dtime = unixTime(inode.DtimeRaw)

	if hasExtra(InodeOffCrtime) {
		inode.Crtime = decodeTime(le32(raw, InodeOffCrtime), extraAt(raw, InodeOffCrtimeExtra, hasExtra))
		inode.HasCrtime = true
	}
	if hasExtra(InodeOffProjectID) {
		inode.ProjectID = le32(raw, InodeOffProjectID)
	}

	return inode
}

// extraAt returns the extra timestamp word at off, or 0 when the inode is too
// small to carry it.
func extraAt(raw []byte, off int, hasExtra func(int) bool) uint32 {
	if !hasExtra(off) {
		return 0
	}
	return le32(raw, off)
}
