package libext

import (
	"fmt"
	"io"
	iofs "io/fs"
)

// Options configures how an image is opened and parsed.
//
// The zero value is valid and is what Open uses. It differs from the historical
// behaviour of this package in two ways: the image size is probed from the
// reader when ImageSize is 0, and features that would make libext report
// incorrect offsets are refused rather than parsed optimistically. Set
// Permissive to restore best-effort parsing of those images.
type Options struct {
	// ImageSize bounds every read. When 0, OpenWithOptions probes the reader for
	// a Size() int64 or Stat() method; if neither is available the image is
	// treated as unbounded and no bounds checks are performed.
	ImageSize uint64

	// BaseOffset is added to every absolute disk offset the library reports. Set
	// it to the partition start when the reader is volume-relative so reported
	// offsets are image-absolute.
	BaseOffset int64

	// Permissive downgrades unsupported- and unknown-feature errors to warnings,
	// and makes directory parsing resynchronise past damaged records instead of
	// stopping at the first one. Use it for damaged or exotic images where a
	// partial answer beats no answer. Offsets reported for an image opened
	// permissively may be wrong; check Warnings.
	//
	// What Permissive steps over is left out, so with StopOnReadError set it no
	// longer steps over a damaged directory record or clips an overlapping
	// extent: those become errors again.
	Permissive bool

	// VerifyChecksums promotes a metadata checksum mismatch from a diagnostic
	// warning to a hard error.
	VerifyChecksums bool

	// Strict rejects an image that is readable but not well formed, the way a
	// writer that wants its output checked needs it rejected. It implies
	// VerifyChecksums, and adds the checks the kernel makes that libext
	// otherwise tolerates:
	//
	//   - the checksum tail of every extent tree block and directory leaf block,
	//     on a metadata_csum filesystem
	//   - a hole, an unwritten run, or fewer mapped blocks than the size needs,
	//     in a regular file, directory or slow symlink being read
	//   - a leaf extent running past the end of the filesystem
	//   - two entries with the same name in one directory
	//   - a named entry whose inode has no links or a deletion time, and an
	//     entry whose inode cannot be read, during WalkDir and its variants
	//   - a regular file, directory or slow symlink mapped by block pointers
	//     rather than extents or inline data on a filesystem with the extents
	//     feature. A filesystem converted from ext3 legitimately keeps such
	//     inodes, so Strict rejects it
	//   - anything a call would otherwise leave out, which outside Strict and
	//     StopOnReadError is a warning the call carries on past; StopOnReadError
	//     lists them
	//
	// A failed check returns a *StrictError, which wraps ErrStrict, and
	// ErrChecksumMismatch as well when the check is a checksum. A call that
	// stops on an omission instead returns an error naming what it could not
	// read and wrapping the cause, as StopOnReadError describes; it is a
	// *StrictError only when the cause is. Strict changes nothing for a caller
	// that does not set it. It is meant for verifying images, not for
	// recovering data from damaged ones: leave it off for that.
	Strict bool

	// StopOnReadError makes a call fail rather than leave out something it
	// could not read. Without it, each call below records a WarnDegradedRead
	// naming what it left out and why, and goes on: what survives is still
	// evidence. With it, the call returns an error naming that and wrapping the
	// cause instead. A call that returns nil with it set left nothing out.
	//
	// Every walk on the volume - WalkDir and its variants - stops on:
	//
	//   - a directory that cannot be listed, or only in part: a malformed
	//     record, including one Permissive steps over
	//   - an entry whose inode cannot be read
	//   - a directory nested past the walk's cap of 4096 levels
	//
	// A directory reached a second time is not among them: its contents were
	// walked the first time, so nothing is missing. WalkOptions.OnSkip hands
	// each omission to a callback as well, and WalkOptions.StopOnReadError asks
	// the same of a single walk.
	//
	// The other calls that stop, and on what:
	//
	//   - ListDir and every call that lists a directory: a damaged record
	//     Permissive would step over
	//   - ListDirEx with WithInodeMetadata, and File.ReadDir: an entry's inode
	//   - BuildPathIndex: a directory, an entry's inode, or nesting past the cap
	//   - ScanDeleted and DeletedEntries: a directory's slack, inodes in the
	//     table, the orphan chain or orphan file, an inode or block bitmap, and
	//     groups whose descriptors Permissive could not load at Open
	//   - ScanDirSlack: a live record needed to check recovered ones
	//   - Report and ReportDeep: an inode, or a file's block map
	//   - InodeExtents and every read of a file: an overlapping extent
	//     Permissive would clip
	//   - GetXAttrs and GetInlineXAttrs: a value stored in its own inode
	//   - ListJournalTransactions, FastCommitOps, BuildJournalIndex and
	//     JournalIndex.BlockCopies: a journal block, a journalled copy, or a
	//     fast-commit area that does not fit the journal
	//
	// GetJournalFeatures, ScanForOrphanedInodes, and Open when the reader's
	// Stat fails have no error to return for it, so they only warn.
	//
	// Options.Strict stops either way: a call verifying an image must not pass
	// over what it could not read. libfat and libxfat carry the same field, in
	// their WalkOptions, with the same default.
	StopOnReadError bool

	// MaxExtents caps the number of extent records parsed for a single inode.
	// 0 selects the library default.
	MaxExtents int

	// Parallelism bounds the worker goroutines used by whole-image scans, which
	// are the only operations here with enough independent work to be worth
	// overlapping. Every other call is single-threaded regardless.
	//
	//	0 or 1           run inline; no goroutines are created at all
	//	ParallelismAuto  size the pool from the machine, capped modestly
	//	n > 1            use exactly n workers
	//
	// The zero value is sequential, so parallelism is something a caller opts
	// into rather than something that arrives with an upgrade. That matters
	// beyond taste: io.ReaderAt is specified as safe for concurrent use, but a
	// caller's implementation may not honour it, and this package should not be
	// the one to discover that on their behalf.
	//
	// Results do not depend on the setting. Work is reassembled in input order,
	// so parallelism changes timing and nothing else. Raising it past a handful
	// rarely helps: these scans are bound by the reader, not by CPU.
	Parallelism int
}

// ParallelismAuto asks the library to size its worker pool from the machine,
// capped modestly because whole-image scans are I/O bound. Pass it in
// Options.Parallelism; the zero value stays sequential.
const ParallelismAuto = -1

// WarningCode classifies a non-fatal condition observed while parsing.
type WarningCode uint8

const (
	// WarnUnknownFeature reports a feature bit libext does not describe.
	WarnUnknownFeature WarningCode = iota + 1
	// WarnUnsupportedFeature reports a known feature libext cannot honour.
	WarnUnsupportedFeature
	// WarnChecksumMismatch reports metadata whose stored checksum did not verify.
	WarnChecksumMismatch
	// WarnTruncatedImage reports that the reader is smaller than the filesystem
	// the superblock describes.
	WarnTruncatedImage
	// WarnDegradedRead reports a structure parsed only partially.
	WarnDegradedRead
)

func (c WarningCode) String() string {
	switch c {
	case WarnUnknownFeature:
		return "unknown_feature"
	case WarnUnsupportedFeature:
		return "unsupported_feature"
	case WarnChecksumMismatch:
		return "checksum_mismatch"
	case WarnTruncatedImage:
		return "truncated_image"
	case WarnDegradedRead:
		return "degraded_read"
	default:
		return "unknown"
	}
}

// Warning is a non-fatal condition recorded during parsing. Warnings never stop
// a read; they record where the answer may be incomplete or wrong.
type Warning struct {
	Code    WarningCode
	Feature string // feature name when the warning concerns one, else empty
	Detail  string
}

func (w Warning) String() string {
	if w.Feature == "" {
		return fmt.Sprintf("%s: %s", w.Code, w.Detail)
	}
	return fmt.Sprintf("%s: %s: %s", w.Code, w.Feature, w.Detail)
}

// probeReaderSize determines the readable extent of r, or 0 when r does not
// say. The error is a Stat that failed, as opposed to one r does not offer:
// both leave the size unknown, but only the first is worth telling anyone.
//
// Size is checked before Stat deliberately: io.SectionReader is the shape used
// when a volume is presented as a slice of a larger image, and it exposes Size
// but not Stat. Probing Stat alone left every SectionReader-backed volume with
// an image size of 0, which disabled bounds checking entirely.
func probeReaderSize(r io.ReaderAt) (uint64, error) {
	if sr, ok := r.(interface{ Size() int64 }); ok {
		if n := sr.Size(); n > 0 {
			return uint64(n), nil
		}
	}
	if st, ok := r.(interface {
		Stat() (iofs.FileInfo, error)
	}); ok {
		info, err := st.Stat()
		if err != nil {
			return 0, err
		}
		if !info.IsDir() && info.Size() > 0 {
			return uint64(info.Size()), nil
		}
	}
	return 0, nil
}
