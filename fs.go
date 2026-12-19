package libext

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
)

// FS is a read-only parser for EXT1/2/3/4 filesystem images.
//
// # Concurrency
//
// Read methods on an FS are safe for concurrent use by any number of
// goroutines. Nothing they touch is mutated after Open returns: the superblock,
// the group descriptors and the options are written once during construction
// and only read afterwards, and io.ReaderAt is contractually safe for
// concurrent calls. The three pieces of state that do change during a read —
// the closed flag, the warning list, and the bitmap cache — are each
// synchronised individually and documented at their declaration.
//
// Close is also safe to call concurrently with reads. A read racing a Close
// either completes or returns io.ErrClosedPipe; it cannot observe a torn state.
//
// A *File is deliberately not safe for concurrent use: it carries a seek offset
// and caches its block map, so sharing one across goroutines would be sharing
// mutable state to no benefit. Open the same inode once per goroutine instead,
// which costs one inode read and keeps each block map private.
type FS struct {
	// Immutable after Open. These are the reason read methods need no locking.
	r         io.ReaderAt
	closer    io.Closer
	imageSize uint64
	opts      Options
	sb        Superblock
	kind      FSKind
	groups    []GroupDescriptor

	// groupsLost is why Permissive kept fewer groups than the superblock
	// counts: the read of the first descriptor it could not load. A pass over
	// every group reports it, since the inodes of the groups after it are
	// beyond reach.
	groupsLost error

	// closed is atomic because Close may run while reads are in flight; every
	// read consults it, so a plain bool would be a data race on every image.
	closed atomic.Bool

	// warnMu guards warnings, which read paths append to concurrently.
	warnMu   sync.Mutex
	warnings []Warning

	// bitmapMu guards the allocation bitmap cache. Bitmaps are immutable once
	// read, so readers share them freely under an RWMutex; only the first read
	// of a given group takes the write lock.
	bitmapMu    sync.RWMutex
	blockBitmap map[uint32][]byte
	inodeBitmap map[uint32][]byte

	// journalMu guards the resolved journal block list, on the same reasoning as
	// the bitmap cache: the journal inode's block map cannot change under a
	// read-only FS, so the list is read once and shared. JournalBlockCopies alone
	// would otherwise resolve it three times per call, and the list is one uint64
	// per journal block - 2 MiB for a 1 GiB journal.
	//
	// journalErr is cached alongside it so a filesystem with no journal answers
	// from memory too, rather than re-deriving the same failure.
	journalMu       sync.RWMutex
	journalBlockSet []uint64
	journalErr      error
	journalResolved bool
}

// Close releases the underlying file handle, if this FS owns one.
//
// It is idempotent and safe to call while reads are in flight; those reads fail
// with io.ErrClosedPipe rather than reading from a closed handle.
func (fs *FS) Close() error {
	// Swap rather than test-then-set: two concurrent Close calls must not both
	// reach the closer.
	if fs.closed.Swap(true) {
		return nil
	}
	if fs.closer == nil {
		return nil
	}
	return fs.closer.Close()
}

// IsClosed reports whether Close has been called.
func (fs *FS) IsClosed() bool {
	return fs.closed.Load()
}

func (fs *FS) Kind() FSKind {
	return fs.kind
}

func (fs *FS) Superblock() Superblock {
	return fs.sb
}

// Options returns the effective options this FS was opened with, including any
// image size resolved by probing the reader.
func (fs *FS) Options() Options {
	return fs.opts
}

// maxWarnings bounds the recorded warnings. A deep scan over a damaged image can
// produce one warning per inode, so the list is capped and the overflow reported
// once rather than growing without limit.
const maxWarnings = 256

// Warnings returns the non-fatal conditions recorded so far. A non-empty result
// means some part of the answer may be incomplete or wrong; the codes say which
// part. Warnings accumulate as parsing proceeds, so read them after the calls
// you care about, not only after Open.
func (fs *FS) Warnings() []Warning {
	fs.warnMu.Lock()
	defer fs.warnMu.Unlock()

	out := make([]Warning, len(fs.warnings))
	copy(out, fs.warnings)
	return out
}

func (fs *FS) warn(code WarningCode, feature, detail string) {
	fs.warnMu.Lock()
	defer fs.warnMu.Unlock()

	switch {
	case len(fs.warnings) >= maxWarnings:
		return
	case len(fs.warnings) == maxWarnings-1:
		fs.warnings = append(fs.warnings, Warning{
			Code:   WarnDegradedRead,
			Detail: fmt.Sprintf("warning limit of %d reached; further warnings suppressed", maxWarnings),
		})
	default:
		fs.warnings = append(fs.warnings, Warning{Code: code, Feature: feature, Detail: detail})
	}
}

// stopOnReadError reports whether something a call cannot read must end the
// call with an error, rather than be left out with a WarnDegradedRead while the
// call carries on. Options.StopOnReadError asks for that; Options.Strict
// verifies an image, so it must not pass over what it could not read either.
func (fs *FS) stopOnReadError() bool {
	return fs.opts.StopOnReadError || fs.opts.Strict
}

// readFault handles something a call could not read. Under StopOnReadError it
// is the call's error, naming what was not read. Otherwise a WarnDegradedRead
// records it and what the call leaves out because of it, and the call goes on.
func (fs *FS) readFault(what, consequence string, err error) error {
	if fs.stopOnReadError() {
		return fmt.Errorf("%s: %w", what, err)
	}
	fs.warnUnread(what, consequence, err)
	return nil
}

// warnUnread records something a call could not read, and what it leaves out
// because of it. It is readFault's warning, for a call that has already
// stopped at the first fault under StopOnReadError, or that has no error to
// return.
func (fs *FS) warnUnread(what, consequence string, err error) {
	fs.warn(WarnDegradedRead, "", fmt.Sprintf("%s cannot be read (%v); %s", what, err, consequence))
}

// unreadableInodes tallies the inodes a pass over the inode table could not
// read, so a damaged table block - several inodes at once - costs one warning
// rather than one per inode.
type unreadableInodes struct {
	count int
	first uint32
	err   error // the first inode's
}

func (u *unreadableInodes) add(inodeNum uint32, err error) {
	if u.count == 0 {
		u.first, u.err = inodeNum, err
	}
	u.count++
}

// what names the tally for a warning or an error; scope says where the pass
// looked, as in "in group 3".
func (u *unreadableInodes) what(scope string) string {
	if u.count == 1 {
		return fmt.Sprintf("inode %d", u.first)
	}
	return fmt.Sprintf("%d inodes %s (inode %d first)", u.count, scope, u.first)
}

func (fs *FS) GroupDescriptors() []GroupDescriptor {
	out := make([]GroupDescriptor, len(fs.groups))
	copy(out, fs.groups)
	return out
}

func (fs *FS) blockOffset(block uint64) uint64 {
	return block * uint64(fs.sb.BlockSize)
}

func (fs *FS) readAt(off uint64, buf []byte) error {
	if fs.closed.Load() {
		return io.ErrClosedPipe
	}
	if err := checkBounds(off, uint64(len(buf)), fs.imageSize); err != nil {
		return err
	}
	n, err := fs.r.ReadAt(buf, int64(off))
	if err != nil {
		return err
	}
	if n != len(buf) {
		return io.ErrUnexpectedEOF
	}
	return nil
}

func (fs *FS) readBlock(block uint64) ([]byte, error) {
	if block == 0 {
		return make([]byte, fs.sb.BlockSize), nil
	}
	buf := make([]byte, fs.sb.BlockSize)
	if err := fs.readAt(fs.blockOffset(block), buf); err != nil {
		return nil, fmt.Errorf("read block %d: %w", block, err)
	}
	return buf, nil
}
