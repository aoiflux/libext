// Package libext provides a pure-Go, read-only parser for EXT1/2/3/4 images.
//
// Basic usage:
//
//	img, err := os.Open("disk.img")
//	if err != nil {
//		// handle error
//	}
//	defer img.Close()
//
//	vol, err := libext.Open(img)
//	if err != nil {
//		// handle error
//	}
//	defer vol.Close()
//
//	sb := vol.Superblock()
//	_ = sb.BlockSize
//
//	root, err := vol.GetRootDirectory()
//	if err != nil {
//		// handle error
//	}
//
//	entries, err := root.ReadDir()
//	if err != nil {
//		// handle error
//	}
//	_ = entries
//
// # Layering
//
// The package is arranged in three layers, and code stays within its own:
//
//	binary decoding    util.go, layout.go, constants.go, checksum.go,
//	                   timestamp.go         — offsets, values, codecs, bounds
//	structure decoding superblock.go, group.go, inode.go, dir.go, blockmap.go,
//	                   xattr.go, journal.go — on-disk structures to Go types
//	analysis           extent.go, deleted.go, dirslack.go, orphan.go, path.go,
//	                   journalindex.go, capabilities.go, report.go
//	                                        — questions asked of those types
//
// Entry points live in ext.go. On-disk structures are plain data: they carry no
// behaviour beyond small accessors over their own fields, so decoding can be
// tested without a filesystem and analysis can be tested without an image.
//
// # Concurrency
//
// An *FS is safe for concurrent use by any number of goroutines. Everything a
// read touches is either immutable after Open — the superblock, the group
// descriptors, the options — or individually synchronised: the closed flag is
// atomic, the warning list is mutex-guarded, and both caches — the allocation
// bitmaps and the resolved journal block list — use an RWMutex over entries that
// never change once read. Close may be called while reads are in flight; those
// reads return io.ErrClosedPipe rather than reading through a closed handle.
//
// A *PathIndex and a *JournalIndex are each safe for concurrent use once built,
// because nothing writes to them afterwards. Both are deliberately owned by the
// caller rather than cached on the FS: an index over a multi-million-inode
// volume or a gigabyte journal is large, and the FS holds no unbounded state of
// its own. A JournalIndex reads through the FS it was built from when queried,
// so that FS must still be open; a query after Close fails as any other read
// does.
//
// A *File is not safe for concurrent use. It carries a seek offset and caches
// its block map, so sharing one would be sharing mutable state for no gain.
// Open the inode once per goroutine instead.
//
// The library creates no goroutines unless asked. Setting Options.Parallelism
// above 1, or to ParallelismAuto, lets whole-image scans overlap their reads:
//
//	vol, err := libext.OpenFileWithOptions("disk.img", libext.Options{
//		Parallelism: libext.ParallelismAuto,
//	})
//
// Only scans with genuinely independent units parallelise — presently the
// inode-table sweep behind DeletedEntries and ScanDeleted, which divides across
// block groups. Everything else is sequential regardless of the setting.
//
// Three properties hold whatever the worker count, and each is covered by a
// test rather than only asserted here:
//
//   - Results are identical. Work is reassembled in input order, so parallelism
//     changes timing and nothing else.
//   - Callbacks stay single-threaded. ScanDeleted invokes its callback only from
//     the calling goroutine, so callers need no locking of their own.
//   - Goroutines are bounded and joined. The pool size is fixed at the
//     configured count regardless of how many items there are, and every worker
//     is joined before the call returns.
//
// # Cancellation
//
// Every whole-image operation has a ...Context variant that accepts
// cancellation. A full inode-table scan, a tree walk, or a pass over a 1 GiB
// journal is slow enough to want interrupting:
//
//	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
//	defer cancel()
//	err := vol.ScanDeletedContext(ctx, libext.DeletedScanOptions{}, handle)
//
// The set is WalkDirContext, WalkDirWithInodeContext, WalkDirWithOptions,
// WalkDirWithInodeOptions, BuildPathIndexContext, PathForContext,
// ScanDeletedContext, DeletedEntriesContext,
// DeletedEntriesWithOptionsContext, ScanDirSlackContext, OrphanInodesContext,
// ListJournalTransactionsContext, BuildJournalIndexContext,
// JournalBlockCopiesContext, JournalInodeVersionsContext,
// ReportWithOptionsContext and WriteReportWithOptionsContext. The plain form of
// each is a one-line delegate passing context.Background().
//
// Three rules hold across all of them. A nil context is an error rather than a
// panic or a silent default. A cancelled context yields ctx.Err() unchanged, so
// errors.Is(err, context.Canceled) works. And the check itself is paced — every
// cancellationCheckInterval iterations, over a counter that spans the whole
// operation rather than resetting per directory or per group, and tested before
// that counter advances so an already-cancelled context is caught on the first
// iteration rather than the thousandth.
//
// Operations that are bounded by construction have no Context form, because
// there is nothing in them worth interrupting: FastCommitOps, the O(1) journal
// accessors, the one-line Report/WriteReport wrappers, and every query on a
// built PathIndex or JournalIndex — the traversal those were worth cancelling
// during happened when the index was built.
//
// # Reading damaged images
//
// The parser refuses features it would otherwise answer wrongly about, such as
// BIGALLOC and META_BG, where the block addressing it assumes does not hold.
// Options.Permissive downgrades those refusals to warnings for cases where a
// partial answer beats none. Whatever the setting, Warnings reports where the
// answer may be incomplete.
//
// Whole-tree operations degrade rather than stop. A directory that cannot be
// listed, or only in part, is named in a WarnDegradedRead and the walk or index
// build carries on with its siblings: one damaged directory must not cost a
// caller every entry after it. That is WalkDir and its variants,
// BuildPathIndex, ScanDeleted and the reports built on them. A walk treats an
// entry whose inode cannot be read, and a directory past its depth cap, the
// same way.
//
// Nothing is left out without a word. Whatever a call cannot read and goes on
// without - a directory, an inode, a bitmap, a journal block, a value stored
// in its own inode - it names in a WarnDegradedRead, with what it left out
// because of it.
//
// A call can be held to more than a warning. Options.StopOnReadError makes
// every call fail at the first thing it would leave out, so a call that
// returns nil left nothing out; the Options documentation lists the calls and
// what each stops on. WalkOptions.StopOnReadError asks the same of a single
// walk. Options.Strict does so as well, since a call verifying an image must
// not pass over what it could not read. WalkOptions.OnSkip instead hands each
// omission a walk makes to a callback - path, entry, SkipReason and error -
// and carries on, for a caller that wants the readable part and an exact list
// of the rest. A directory reached twice is reported as SkipRevisit and never
// stops a walk: nothing is missing.
//
// # Verifying well-formed images
//
// The default is tolerant: a parser for evidence has to read what it is given.
// Options.Strict is the opposite stance, for a caller checking an image it
// expects to be well formed - typically one a program of its own just wrote.
// It implies VerifyChecksums, and adds the checksum tails of extent tree and
// directory blocks, and refuses holes, unwritten runs and short maps in data
// being read, extents past the end of the filesystem, duplicate names, named
// inodes that are unlinked or deleted, and block-mapped inodes on an extents
// filesystem. A call under Strict also stops at anything it would leave out,
// returning an error that names what it could not read and wraps the cause,
// as StopOnReadError does. Every other
// refusal is a *StrictError wrapping ErrStrict:
//
//	vol, err := libext.OpenWithOptions(r, libext.Options{Strict: true})
//	...
//	err = vol.WalkDirWithInode(libext.RootInode, visit)
//	var se *libext.StrictError
//	if errors.As(err, &se) {
//		log.Printf("inode %d fails %s: %s", se.Inode, se.Check, se.Detail)
//	}
//
// # Constants and codecs
//
// The on-disk values this package reads by - feature bits, mode bits, inode
// flags, and the byte offset of every superblock, group descriptor and inode
// field - are exported, together with pure codecs that turn one value or one
// structure into bytes or a checksum: CRC32C, MetadataSeed,
// SuperblockChecksum, GroupDescChecksum, InodeChecksum, BitmapChecksum,
// ExtentTailChecksum, DirTailChecksum, EncodeTime, DecodeTime, HasSuperBackup
// and DirRecLen. Each follows the kernel function its comment names, and none
// touches an image, so a program writing ext4 can stamp its structures with
// the same code this package verifies them with. The package itself still
// writes nothing.
package libext
