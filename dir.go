package libext

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
)

func (fs *FS) ListDir(inodeNum uint32) ([]DirEntry, error) {
	entries, err, _ := fs.listDir(inodeNum)
	return entries, err
}

// listDir is ListDir that also returns stepped: the first malformed record
// Options.Permissive resynchronised past. ListDir keeps quiet about it, because
// Permissive promises a listing rather than an error; a walk reports it,
// because a walk has to say what it left out.
//
// A malformed record comes back as a *dirRecordError, with the entries parsed
// before it: those were read from this directory whether or not its tail
// decoded. Any other error means the directory's data could not be read at all.
func (fs *FS) listDir(inodeNum uint32) (entries []DirEntry, err error, stepped error) {
	inode, err := fs.ReadInode(inodeNum)
	if err != nil {
		return nil, err, nil
	}
	if !inode.IsDirectory {
		return nil, ErrNotDirectory, nil
	}
	data, exts, err := fs.readInodeDataMapped(inode)
	if err != nil {
		return nil, err, nil
	}
	var fault error
	if inode.HasInline {
		// An inline directory uses a different layout: no "." or ".." records,
		// and the first four bytes are the parent inode rather than a record
		// header.
		entries, fault = fs.inlineDirEntries(inode, data)
	} else {
		if err := fs.strictCheckDirBlocks(inode, data, exts); err != nil {
			return nil, err, nil
		}
		entries, fault = fs.parseDirStream(data, int(fs.sb.BlockSize))
	}
	if fs.opts.Permissive && !fs.stopOnReadError() {
		stepped, fault = fault, nil
	}
	if fault == nil {
		fault = fs.strictCheckNames(inodeNum, entries)
	}
	return stampParent(entries, inodeNum), fault, stepped
}

// stampParent records the directory each record was read from.
//
// It is applied at the listing call rather than inside parseDirEntries because
// the parser sees only bytes: the containing inode number is knowledge the
// caller has and the record does not.
func stampParent(entries []DirEntry, parent uint32) []DirEntry {
	for i := range entries {
		entries[i].ParentInode = parent
	}
	return entries
}

// DirRecLen is the record length a directory entry with a name of nameLen
// bytes needs: the 8-byte header plus the name, rounded up to the 4-byte
// alignment every record keeps (EXT4_DIR_REC_LEN). The last record in a block
// is then stretched to reach the end of the block, or the tail record.
func DirRecLen(nameLen int) int {
	return (DirEntryHeaderSize + nameLen + dirEntryAlign - 1) &^ (dirEntryAlign - 1)
}

// dirEntryAlign is the on-disk alignment of a directory record. It is the step
// used to resynchronise after a damaged record.
const dirEntryAlign = 4

// dirRecordError is a directory record that did not parse. It marks a listing
// whose data was read but not wholly understood, which is a different thing for
// a walk to report from a directory whose data could not be read at all.
type dirRecordError struct {
	off int // byte offset of the record within the directory's data
	err error
}

func (e *dirRecordError) Error() string {
	return fmt.Sprintf("directory record at offset %d: %v", e.off, e.err)
}

func (e *dirRecordError) Unwrap() error { return e.err }

// parseDirEntries parses a block directory's data, returning the entries and
// the malformed record that ended the parse - unless Options.Permissive
// stepped over it, which it does only while StopOnReadError is off.
func (fs *FS) parseDirEntries(data []byte) ([]DirEntry, error) {
	entries, fault := fs.parseDirStream(data, int(fs.sb.BlockSize))
	if fs.opts.Permissive && !fs.stopOnReadError() {
		return entries, nil
	}
	return entries, fault
}

// parseDirStream decodes the records in a directory's data, which comes in
// units no record may cross: a block for a block directory, or the whole buffer
// when unit is zero, as for an inline directory.
//
// It returns the entries decoded and the first malformed record, as a
// *dirRecordError. Without Options.Permissive that record ends the parse, so
// the entries are those before it. With Permissive the parser warns,
// resynchronises to the next 4-byte boundary and goes on, which recovers the
// records after damage in the middle of a block; the error still names the
// first record it stepped over. StopOnReadError overrides Permissive here:
// what resynchronisation steps over is left out, and that option asks for
// nothing to be left out without an error.
func (fs *FS) parseDirStream(data []byte, unit int) ([]DirEntry, error) {
	if unit <= 0 {
		unit = len(data)
	}
	entries := make([]DirEntry, 0, 32)
	hasFileType := (fs.sb.FeatureIncompat & IncompatFiletype) != 0
	var first error

	for off := 0; off+DirEntryHeaderSize <= len(data); {
		end := min((off/unit+1)*unit, len(data))
		entry, recLen, err := fs.parseDirEntryAt(data, off, end, hasFileType)
		if err != nil {
			fault := &dirRecordError{off: off, err: err}
			if first == nil {
				first = fault
			}
			if !fs.opts.Permissive || fs.stopOnReadError() {
				return entries, fault
			}
			fs.warn(WarnDegradedRead, "", fmt.Sprintf(
				"directory record at offset %d is malformed (%v); resynchronising", off, err))
			off += dirEntryAlign
			continue
		}

		if entry.Inode != 0 {
			entries = append(entries, entry)
		}
		off += recLen
	}
	return entries, first
}

const (
	// dirRecLenMax is EXT4_MAX_REC_LEN, the length field's value for a record
	// spanning a whole 64 KiB block.
	dirRecLenMax = 0xFFFF
	// dirRecLenWideBlock is the block size from which a whole-block record
	// length no longer fits the 16-bit field, so the field needs decoding.
	dirRecLenWideBlock = 1 << 16
	// dirRecLenHighBits is where an encoded length keeps its bits 16 and 17:
	// the low two bits, which an aligned length never uses.
	dirRecLenHighBits = dirEntryAlign - 1
)

// recLenFromDisk decodes a record length field as e2fsprogs'
// ext2fs_get_rec_len does. Below 64 KiB blocks the field is the length.
// From there on 0 and 0xFFFF mean the whole block, and the low two bits carry
// the length's bits 16 and 17.
func recLenFromDisk(raw uint16, blockSize int) int {
	if blockSize < dirRecLenWideBlock {
		return int(raw)
	}
	if raw == 0 || raw == dirRecLenMax {
		return blockSize
	}
	return int(raw&^dirRecLenHighBits) | int(raw&dirRecLenHighBits)<<16
}

// parseDirEntryAt decodes the record at off, which must end by end, the close
// of its block or of the data, and returns its length in the stream.
//
// A record never spans two blocks: the kernel rejects one that does as a
// "directory entry overrun". Following its length across the boundary would
// land mid-way through the next block and silently pass over the records there.
func (fs *FS) parseDirEntryAt(data []byte, off, end int, hasFileType bool) (DirEntry, int, error) {
	if off+DirEntryHeaderSize > end {
		return DirEntry{}, 0, fmt.Errorf("%w: record header at %d crosses the block boundary at %d", ErrUnsupportedLayout, off, end)
	}
	inode := le32(data, off)
	rawLen := le16(data, off+4)
	recLen := recLenFromDisk(rawLen, int(fs.sb.BlockSize))
	if recLen < DirEntryHeaderSize {
		return DirEntry{}, 0, fmt.Errorf("%w: record length %d below minimum", ErrUnsupportedLayout, recLen)
	}
	if recLen%dirEntryAlign != 0 {
		return DirEntry{}, 0, fmt.Errorf("%w: record length %d is not %d-byte aligned", ErrUnsupportedLayout, recLen, dirEntryAlign)
	}
	if off+recLen > end {
		if end < len(data) {
			return DirEntry{}, 0, fmt.Errorf("%w: record at %d of length %d crosses the block boundary at %d", ErrUnsupportedLayout, off, recLen, end)
		}
		return DirEntry{}, 0, fmt.Errorf("%w: record at %d overruns %d bytes of directory data", ErrUnsupportedLayout, off, len(data))
	}

	nameLen := uint8(data[off+6])
	fileType := uint8(data[off+7])
	if !hasFileType {
		nameLen16 := le16(data, off+6)
		if nameLen16 > 255 {
			return DirEntry{}, 0, fmt.Errorf("%w: name length %d exceeds 255", ErrUnsupportedLayout, nameLen16)
		}
		nameLen = uint8(nameLen16)
		fileType = 0
	}
	if int(nameLen) > recLen-8 {
		return DirEntry{}, 0, fmt.Errorf("%w: name length %d does not fit record length %d", ErrUnsupportedLayout, nameLen, recLen)
	}

	return DirEntry{
		Inode:       inode,
		RecLen:      rawLen,
		NameLen:     nameLen,
		FileType:    fileType,
		Name:        string(data[off+8 : off+8+int(nameLen)]),
		IsDirectory: hasFileType && fileType == FileTypeDir,
	}, recLen, nil
}

// DirOptions controls how much per-entry detail a directory listing gathers.
// The zero value matches ListDir: names and types only, one read for the whole
// directory.
type DirOptions struct {
	// WithInodeMetadata fills Times, Mode, UID, GID, Size, Generation,
	// IsDirectory and Deleted by reading each entry's inode. Costs one inode read
	// per entry.
	WithInodeMetadata bool

	// IncludeDotEntries keeps "." and ".." in the result.
	IncludeDotEntries bool
}

// ListDirEx lists a directory with per-entry detail controlled by opts.
func (fs *FS) ListDirEx(inodeNum uint32, opts DirOptions) ([]DirEntry, error) {
	entries, err := fs.ListDir(inodeNum)
	if err != nil {
		return entries, err
	}
	return fs.decorateEntries(inodeNum, entries, opts)
}

// ReadDirEx reads the directory with per-entry detail controlled by opts.
func (f *File) ReadDirEx(opts DirOptions) ([]DirEntry, error) {
	if !f.inode.IsDirectory {
		return nil, ErrNotDirectory
	}
	return f.volume.ListDirEx(f.inode.Number, opts)
}

// decorateEntries applies DirOptions to a raw listing of directory dir.
func (fs *FS) decorateEntries(dir uint32, entries []DirEntry, opts DirOptions) ([]DirEntry, error) {
	out := entries[:0]
	for _, e := range entries {
		if !opts.IncludeDotEntries && (e.Name == "." || e.Name == "..") {
			continue
		}
		if opts.WithInodeMetadata {
			if err := fs.fillEntryFromInode(dir, &e); err != nil {
				return nil, err
			}
		}
		out = append(out, e)
	}
	return out, nil
}

// applyInode copies inode-level detail onto a directory entry.
//
// It is the single statement of which fields an inode contributes, so the
// listing calls and the walk cannot drift about it. Note that IsDirectory is
// taken from the inode's mode rather than from the record's file type: the two
// agree on a modern filesystem, but a filesystem without the FILETYPE feature
// records no type in the directory at all, and the mode is then the only
// truthful source.
func applyInode(e *DirEntry, inode Inode) {
	e.IsDirectory = inode.IsDirectory
	e.Size = inode.Size
	e.Times = inode.Timestamps()
	e.Mode = inode.Mode
	e.UID = inode.UID
	e.GID = inode.GID
	e.Generation = inode.Generation
	e.Deleted = inode.Deleted()
}

// fillEntryFromInode copies inode-level detail onto an entry listed from
// directory dir.
//
// An entry whose inode cannot be read is still a real name that was present in
// the directory, and dropping it would lose evidence, so by default it is kept
// with only its record's fields. Without its inode's fields it reads as an
// empty file, though, so a WarnDegradedRead says which entry it is, and under
// StopOnReadError the listing fails instead.
func (fs *FS) fillEntryFromInode(dir uint32, e *DirEntry) error {
	inode, err := fs.ReadInode(e.Inode)
	if err != nil {
		if fs.stopOnReadError() {
			return fmt.Errorf("%q (inode %d) in directory inode %d: %w", e.Name, e.Inode, dir, err)
		}
		fs.warn(WarnDegradedRead, "", fmt.Sprintf(
			"inode %d (%q in directory inode %d) cannot be read (%v); the entry is listed without its inode's metadata",
			e.Inode, e.Name, dir, err))
		return nil
	}
	applyInode(e, inode)
	return nil
}

func (fs *FS) LookupPath(p string) (DirEntry, error) {
	clean := path.Clean("/" + strings.TrimSpace(p))
	if clean == "/" {
		// The root is its own parent: its ".." record points back at itself.
		//
		// IsDirectory is stated alongside FileType because the root is a directory
		// by definition. Leaving it false while FileType said 2 made this the one
		// entry in the package where a caller reading the two fields got opposite
		// answers to the same question.
		return DirEntry{
			Inode:       RootInode,
			Name:        "/",
			FileType:    2,
			IsDirectory: true,
			ParentInode: RootInode,
		}, nil
	}
	parts := strings.Split(strings.TrimPrefix(clean, "/"), "/")
	cur := uint32(2)
	var found DirEntry

	for _, part := range parts {
		entries, err := fs.ListDir(cur)
		if err != nil {
			return DirEntry{}, err
		}
		matched := false
		for _, e := range entries {
			if e.Name == part {
				cur = e.Inode
				found = e
				matched = true
				break
			}
		}
		if !matched {
			return DirEntry{}, fmt.Errorf("%w: %s", ErrPathNotFound, p)
		}
	}
	return found, nil
}

// WalkDir visits every entry beneath startInode, depth first.
//
// Paths are built relative to startInode and presented with a leading "/", so
// walking a subdirectory yields subtree-relative paths rather than absolute
// ones. Use DirEntry.ParentInode with PathFor when the absolute path is wanted.
//
// The entries handed to the callback carry their inode metadata - Times, Mode,
// UID, GID, Size, Generation and Deleted - because the walk reads each child's
// inode anyway to decide whether to descend. The callback pays nothing for it.
// A callback needing more of the inode than that should use WalkDirWithInode,
// which hands over the whole parsed inode rather than a second read of it.
//
// The "." and ".." records are never reported. A directory reachable more than
// once is walked once and warned about rather than followed again; nothing is
// missing, since its contents were walked the first time.
//
// A directory that cannot be listed, or only in part, does not end the walk.
// Its own record has already been reported - it is real evidence whether or
// not what it points at survives - a WarnDegradedRead names its inode, its path
// and the error, and the walk continues with its siblings; where the listing
// yielded the records read before the fault, those are reported too. So it
// goes for an entry whose inode cannot be read, which is reported from its
// record alone and not entered, and for a directory nested past the walk's cap
// of 4096 levels, which is reported but not entered. WalkDirWithOptions hands
// each of these omissions to a callback as well.
//
// Options.Strict and Options.StopOnReadError end the walk at the first of them
// instead, with an error naming the path and wrapping the cause, because a walk
// verifying an image, or one whose output is compared against another, must
// not pass over what it could not read. Neither stops on a directory reached
// twice.
//
// A non-nil error from the callback ends the walk and is returned unchanged.
func (fs *FS) WalkDir(startInode uint32, fn func(p string, entry DirEntry) error) error {
	return fs.WalkDirContext(context.Background(), startInode, fn)
}

// WalkDirContext is WalkDir with cancellation.
//
// A walk of a large tree is slow enough to want interrupting; cancelling the
// context stops it at the next checkpoint and returns the context's error.
// Entries already handed to the callback are not retracted.
func (fs *FS) WalkDirContext(ctx context.Context, startInode uint32, fn func(p string, entry DirEntry) error) error {
	return fs.WalkDirWithOptions(ctx, startInode, WalkOptions{}, fn)
}

// WalkDirWithInode is WalkDir with each child's parsed inode handed to the
// callback alongside the entry.
//
// The walk reads that inode either way - it needs IsDirectory to decide whether
// to descend - so a caller wanting more of it than DirEntry carries (the link
// count, the extent tree, the flags, the raw block map) gets it without a
// second read. Building a report over a large tree halves its inode reads this
// way; that is what this shape exists for.
//
// When an entry's inode cannot be read the callback still runs, receiving the
// zero Inode - recognisable by Number == 0, since inode numbering starts at 1 -
// and an entry carrying only what the directory record itself said. A record
// naming an unreadable inode is evidence in its own right, and dropping it
// would lose that.
//
// Everything else is WalkDir's: the same relative paths, the same skipped "."
// and ".." records, the same cycle guard and depth cap, the same handling of a
// callback error.
func (fs *FS) WalkDirWithInode(startInode uint32, fn func(p string, entry DirEntry, inode Inode) error) error {
	return fs.WalkDirWithInodeContext(context.Background(), startInode, fn)
}

// WalkDirWithInodeContext is WalkDirWithInode with cancellation, on the same
// terms as WalkDirContext.
func (fs *FS) WalkDirWithInodeContext(ctx context.Context, startInode uint32, fn func(p string, entry DirEntry, inode Inode) error) error {
	return fs.WalkDirWithInodeOptions(ctx, startInode, WalkOptions{}, fn)
}

// SkipReason says why a walk omitted part of the tree, or read part of it only
// in part. It is passed to WalkOptions.OnSkip.
//
// The names and values are those of the sibling libfat and libxfat wherever the
// meaning is shared, so a consumer walking all three maps them to its own
// findings once. SkipInodeUnreadable is libext's own: neither FAT format keeps
// an entry's metadata anywhere but in the record itself.
type SkipReason string

const (
	// SkipReadError: a directory's data could not be read - its block map,
	// extent tree, blocks or inline data failed. Nothing inside it is
	// delivered. err is the read error.
	SkipReadError SkipReason = "read-error"

	// SkipPartialRead: a directory's data was read but a record in it did not
	// parse - a zero or undersized length, a record crossing a block boundary,
	// a name overrunning its record. OnSkip runs before any of the directory's
	// entries; the entries before the fault are then delivered, and under
	// Options.Permissive so are those resynchronisation recovered after it.
	// err names the first fault's offset and wraps ErrUnsupportedLayout.
	SkipPartialRead SkipReason = "partial-read"

	// SkipDepthLimit: a directory deeper than the walk's cap of 4096 levels
	// was delivered but not entered. Nothing inside it is delivered. err wraps
	// ErrUnsupportedLayout.
	SkipDepthLimit SkipReason = "depth-limit"

	// SkipRevisit: a directory already entered was named again. A valid ext
	// volume cannot produce this - a directory has exactly one parent - but
	// nothing is missing: its contents were delivered under the path that
	// reached it first. err is nil, and StopOnReadError does not stop on it.
	SkipRevisit SkipReason = "revisit"

	// SkipInodeUnreadable: an entry's inode could not be read. The entry was
	// delivered with only its record's fields - Name, Inode, FileType,
	// ParentInode - and, from WalkDirWithInodeOptions, the zero Inode, so its
	// Generation is missing. If it names a directory, nothing beneath it is
	// delivered. err is the read error.
	SkipInodeUnreadable SkipReason = "inode-unreadable"
)

// WalkOptions configures one walk. The zero value walks exactly as
// WalkDirContext does.
type WalkOptions struct {
	// StopOnReadError makes the walk fail rather than omit anything: every
	// SkipReason except SkipRevisit ends it with an error that names the path
	// and wraps the cause, and OnSkip is not called for that omission, since
	// nothing was skipped. A walk that returns nil with this set delivered
	// every live entry beneath its start.
	//
	// It adds to Options.StopOnReadError and Options.Strict, which apply to
	// every walk on the volume: any one of the three stops the walk.
	StopOnReadError bool

	// OnSkip is called once for each omission, with the path, the entry the
	// omission concerns, the reason, and the error behind it, which is nil
	// only for SkipRevisit. Without it an omission is visible only as a
	// WarnDegradedRead, whose path and error are text.
	//
	// For a child entry it runs straight after fn has received that same
	// entry. For the start directory, which fn never receives, path is "/"
	// and entry is built from the start inode: Name "/", ParentInode 0, and
	// the inode's metadata.
	//
	// Returning nil continues the walk; returning an error stops it, and that
	// error is returned unchanged, exactly as fn's own is. OnSkip belongs to
	// this walk alone: nothing is recorded on the FS for it, so concurrent
	// walks never see each other's skips. FS.Warnings still records a
	// WarnDegradedRead for each skip, as it always has.
	OnSkip func(path string, entry DirEntry, reason SkipReason, err error) error
}

// WalkDirWithOptions is WalkDirContext with per-walk options: set
// WalkOptions.StopOnReadError to have this walk fail rather than omit anything,
// or WalkOptions.OnSkip to hear about each omission and carry on.
func (fs *FS) WalkDirWithOptions(ctx context.Context, startInode uint32, opts WalkOptions, fn func(p string, entry DirEntry) error) error {
	if ctx == nil {
		return errors.New("context is nil")
	}
	if fn == nil {
		return errors.New("walk callback is nil")
	}
	return fs.WalkDirWithInodeOptions(ctx, startInode, opts, func(p string, e DirEntry, _ Inode) error {
		return fn(p, e)
	})
}

// WalkDirWithInodeOptions is WalkDirWithInodeContext with per-walk options, on
// the same terms as WalkDirWithOptions.
func (fs *FS) WalkDirWithInodeOptions(ctx context.Context, startInode uint32, opts WalkOptions, fn func(p string, entry DirEntry, inode Inode) error) error {
	if ctx == nil {
		return errors.New("context is nil")
	}
	if fn == nil {
		return errors.New("walk callback is nil")
	}
	return fs.walkDir(ctx, startInode, opts, fn)
}

// walkDir is the one traversal. Every exported walk goes through it, so the
// cycle guard, the depth cap, the pacing of cancellation checks, the order
// entries are reported in and what counts as an omission cannot drift apart
// between them.
func (fs *FS) walkDir(ctx context.Context, startInode uint32, opts WalkOptions, fn func(p string, entry DirEntry, inode Inode) error) error {
	root, err := fs.ReadInode(startInode)
	if err != nil {
		return err
	}
	if !root.IsDirectory {
		return ErrNotDirectory
	}
	w := &dirWalk{
		fs:     fs,
		ctx:    ctx,
		fn:     fn,
		stop:   fs.stopOnReadError() || opts.StopOnReadError,
		onSkip: opts.OnSkip,
		// The start is already entered, so a record pointing back at it is a
		// cycle rather than a first arrival.
		seen: map[uint32]bool{startInode: true},
	}
	// The start has no record of its own - its name lives in its parent - so
	// OnSkip is handed one built from its inode.
	start := DirEntry{Inode: startInode, Name: "/", FileType: FileTypeDir}
	applyInode(&start, root)
	return w.descend(start, "/", 0)
}

// dirWalk carries the state one walk needs: the cancellation pacing counter,
// the set of directories already entered, and what to do about an omission.
//
// The first two are walk-wide rather than per-directory. A per-directory
// counter would almost never reach cancellationCheckInterval - most directories
// hold a handful of entries - so a walk over a million small directories would
// never observe a cancellation at all.
type dirWalk struct {
	fs      *FS
	ctx     context.Context
	fn      func(p string, entry DirEntry, inode Inode) error
	visited int
	seen    map[uint32]bool

	// stop makes every omission but a revisit end the walk with an error.
	stop   bool
	onSkip func(path string, entry DirEntry, reason SkipReason, err error) error
}

// skip hands an omission to OnSkip, when the caller gave one.
func (w *dirWalk) skip(p string, e DirEntry, reason SkipReason, err error) error {
	if w.onSkip == nil {
		return nil
	}
	return w.onSkip(p, e, reason, err)
}

// listingFault deals with a directory the walk could list only in part, or not
// at all: err is the listing's error, stepped a record Options.Permissive
// resynchronised past, which the listing does not count as one.
//
// One damaged directory must not discard every entry after it, in it and in
// every ancestor, so unless the walk stops on omissions it is reported and the
// walk goes on. buildPathIndex makes the same choice over the same listing.
func (w *dirWalk) listingFault(self DirEntry, p string, err, stepped error) error {
	fault := err
	if fault == nil {
		fault = stepped
	}
	if w.stop {
		return fmt.Errorf("%s: %w", p, fault)
	}
	// Permissive has already warned about each record it stepped past.
	if err != nil {
		w.fs.warn(WarnDegradedRead, "", fmt.Sprintf(
			"directory inode %d (at %s) is unreadable (%v); entries it could not read are not reported",
			self.Inode, p, err))
	}
	reason := SkipReadError
	var partial *dirRecordError
	if errors.As(fault, &partial) {
		reason = SkipPartialRead
	}
	return w.skip(p, self, reason, fault)
}

func (w *dirWalk) descend(self DirEntry, curPath string, depth int) error {
	entries, err, stepped := w.fs.listDir(self.Inode)
	if err != nil || stepped != nil {
		if err := w.listingFault(self, curPath, err, stepped); err != nil {
			return err
		}
		// entries may still hold the records read before the fault, which
		// were read from this directory whichever way its tail decoded.
		// Falling through reports them.
	}
	for _, e := range entries {
		if e.Name == "." || e.Name == ".." {
			continue
		}

		// Cancellation is checked per batch of entries rather than per entry: the
		// check is cheap but not free. The count runs across the whole walk
		// rather than resetting at each directory, so a tree of small
		// directories stays interruptible, and it is tested before being
		// incremented so a context already cancelled is caught on the first
		// entry rather than the thousandth.
		if w.visited%cancellationCheckInterval == 0 {
			if err := w.ctx.Err(); err != nil {
				return err
			}
		}
		w.visited++

		nextPath := path.Join(curPath, e.Name)

		// The child's inode is read before the callback rather than after,
		// because the walk reads it either way: it needs IsDirectory to decide
		// whether to descend. Reading it first lets the entry the callback
		// receives carry the metadata that read already produced, at no extra
		// cost. A read that fails still yields the callback the record's name,
		// which is real evidence whether or not the inode behind it survives.
		child, cerr := w.fs.ReadInode(e.Inode)
		if cerr != nil && w.stop {
			// Without its inode the entry has no generation and, if it is a
			// directory, no contents: delivering it would hand over an
			// incomplete identity and silently drop whatever lies beneath.
			return fmt.Errorf("%s: %w", nextPath, cerr)
		}
		if w.fs.opts.Strict {
			// Strict is for verifying an image, so a name whose inode is not
			// live fails the walk rather than being reported.
			if err := w.fs.strictCheckNamed(nextPath, child); err != nil {
				return err
			}
		}
		if cerr != nil {
			// Zeroed explicitly rather than trusted to be zero, because the
			// callback contract is that Number == 0 marks an unread inode and a
			// half-populated one would break it.
			child = Inode{}
		} else {
			applyInode(&e, child)
		}

		if err := w.fn(nextPath, e, child); err != nil {
			return err
		}
		if cerr != nil {
			w.fs.warn(WarnDegradedRead, "", fmt.Sprintf(
				"inode %d (at %s) cannot be read (%v); its entry is reported from the directory record alone and nothing beneath it is",
				e.Inode, nextPath, cerr))
			if err := w.skip(nextPath, e, SkipInodeUnreadable, cerr); err != nil {
				return err
			}
			continue
		}
		if !child.IsDirectory {
			continue
		}

		// A directory has exactly one parent in a valid ext filesystem, so a
		// second arrival means a crafted or damaged tree. Without this the walk
		// recurses until the stack is gone. Checked before the depth cap: a
		// directory already walked is missing nothing, however deep the second
		// name for it sits.
		if w.seen[e.Inode] {
			w.fs.warn(WarnDegradedRead, "", fmt.Sprintf(
				"directory inode %d is reachable more than once (at %s); not descending again",
				e.Inode, nextPath))
			if err := w.skip(nextPath, e, SkipRevisit, nil); err != nil {
				return err
			}
			continue
		}
		// The cap bounds the recursion, so a crafted chain cannot exhaust the
		// stack. Past it the contents are missing, which is an omission like any
		// other.
		if depth+1 > maxWalkDepth {
			derr := fmt.Errorf("%w: directory nesting at %s exceeds %d levels", ErrUnsupportedLayout, nextPath, maxWalkDepth)
			if w.stop {
				return derr
			}
			w.fs.warn(WarnDegradedRead, "", fmt.Sprintf(
				"directory nesting at %s exceeds %d levels; not descending further", nextPath, maxWalkDepth))
			if err := w.skip(nextPath, e, SkipDepthLimit, derr); err != nil {
				return err
			}
			continue
		}
		w.seen[e.Inode] = true
		if err := w.descend(e, nextPath, depth+1); err != nil {
			return err
		}
	}
	return nil
}
