# libext

libext is a pure-Go, read-only parser for EXT1, EXT2, EXT3, and EXT4 filesystem
images. It is designed for tooling, inspection, extraction, and forensic-style
workloads where you want a small Go API over raw filesystem structures without a
cgo dependency.

The package can open an image from any `io.ReaderAt`, detect the filesystem
kind, read superblock and group metadata, walk directories, open files by inode
or path, stream file contents, inspect journals, and read extended attributes.

## Overview

libext focuses on filesystem parsing rather than mounting. It gives you direct
access to EXT metadata and content through a Go-native API:

- Pure Go, read-only library
- EXT1/2/3/4 detection and parsing
- Works with files, memory-backed images, and custom `io.ReaderAt` sources
- Supports directory traversal, path lookup, file reads, symlink reads, xattrs,
  journal inspection, and integrity helpers
- Tracks parity with the TSK EXT parser in [PARITY_TSK.md](PARITY_TSK.md)

## Why libext

The package uses a `Volume`/`File` style API because that model is practical for
filesystem inspection tools:

- open a volume once
- open files by inode number or path
- use file-like reads for content access
- keep traversal and metadata access close to the opened filesystem handle

That makes it easier to port or design tooling that already expects a
filesystem-object model instead of lower-level block parsing primitives.

## Installation

```bash
go get github.com/aoiflux/libext
```

## Requirements

The toolchain requirement is declared in [go.mod](go.mod); use that Go release
or newer when building or testing the project.

## Quick Start

```go
package main

import (
	"fmt"
	"log"
	"os"

	"github.com/aoiflux/libext"
)

func main() {
	img, err := os.Open("disk.img")
	if err != nil {
		log.Fatal(err)
	}
	defer img.Close()

	vol, err := libext.Open(img)
	if err != nil {
		log.Fatal(err)
	}
	defer vol.Close()

	fmt.Printf("kind=%s block_size=%d\n", vol.Kind(), vol.Superblock().BlockSize)

	root, err := vol.GetRootDirectory()
	if err != nil {
		log.Fatal(err)
	}

	entries, err := root.ReadDir()
	if err != nil {
		log.Fatal(err)
	}

	for _, e := range entries {
		fmt.Println(e.Name)
	}
	}
```

## Feature Support

Current support is strongest in core read paths and ext4-era metadata commonly
needed for inspection tools.

Implemented or available now:

- EXT1/2/3/4 kind detection
- Superblock, group descriptor, and inode parsing
- Direct, indirect, double-indirect, and triple-indirect block mapping
- Extent-based file reads
- Sparse and hole-aware reads
- Inline-data files and directories, through both the whole-file and the
  streaming read paths
- Root, inode-number, and path-based opens
- Directory parsing and recursive traversal
- Symlink target reads
- HTree/indexed directory detection and validation
- ext4 metadata checksum verification for superblocks, group descriptors,
  inodes, block bitmaps, and inode bitmaps; extent tree and directory block
  tails under `Options.Strict`
- Strict verification of well-formed images (`Options.Strict`)
- Exported on-disk constants and pure checksum and timestamp codecs, for
  programs that write ext4 and want to share one definition of the format
- Extended attribute parsing
- Journal status reporting and transaction enumeration
- Journalled block and inode recovery, directly or through a `JournalIndex`
- Fast commit record parsing, including the unlink records that often hold the
  only surviving name of a recently deleted file
- Inline data: files and directories stored inside the inode and its extended
  attribute area
- Corruption and integrity helper APIs

Not fully supported yet:

- Compression
- External journal devices (detected, not read)
- Encryption
- Snapshot support
- Some partially supported optional and recovery-related features

For detailed parity tracking against the TSK EXT parser, see
[PARITY_TSK.md](PARITY_TSK.md).

## API Highlights

Constructors and volume access:

- `Open(r io.ReaderAt) (*FS, error)`
- `OpenWithSize(r io.ReaderAt, imageSize uint64) (*FS, error)`
- `OpenFile(path string) (*FS, error)`
- `(*FS).Close() error`
- `(*FS).Kind() FSKind`
- `(*FS).Superblock() Superblock`
- `(*FS).GroupDescriptors() []GroupDescriptor`
- `(*FS).Capabilities() Capabilities`

`Capabilities` says what this volume can record, which is not the same question
as what it does record: an ext2 volume has no journal and no birth times at all,
so a consumer that cannot see the difference reports every file as having lost a
creation date. Most fields are read from the superblock's feature flags rather
than fixed by the format, so an ext2 volume and an ext4 volume answer
differently — `Journaled`, `Extents`, `CreationTimes` and
`SubSecondTimestamps` among them. Each field's doc comment says whether it is a
fact about ext or state read from the volume in hand.

Opening and traversal:

- `(*FS).GetRootDirectory() (*File, error)`
- `(*FS).Open(inodeNum uint32) (*File, error)`
- `(*FS).OpenPath(path string) (*File, error)`
- `(*FS).ListDir(inodeNum uint32) ([]DirEntry, error)`
- `(*FS).LookupPath(p string) (DirEntry, error)`
- `(*FS).WalkDir(startInode uint32, fn func(p string, entry DirEntry) error) error`
- `(*FS).WalkDirContext(ctx context.Context, startInode uint32, fn func(p string, entry DirEntry) error) error`
- `(*FS).WalkDirWithInode(startInode uint32, fn func(p string, entry DirEntry, inode Inode) error) error`
- `(*FS).WalkDirWithInodeContext(ctx context.Context, startInode uint32, fn func(p string, entry DirEntry, inode Inode) error) error`
- `(*FS).WalkDirWithOptions(ctx context.Context, startInode uint32, opts WalkOptions, fn func(p string, entry DirEntry) error) error`
- `(*FS).WalkDirWithInodeOptions(ctx context.Context, startInode uint32, opts WalkOptions, fn func(p string, entry DirEntry, inode Inode) error) error`
- `type WalkOptions struct { StopOnReadError bool; OnSkip func(path string, entry DirEntry, reason SkipReason, err error) error }`
- `type SkipReason string` with `SkipReadError`, `SkipPartialRead`,
  `SkipDepthLimit`, `SkipRevisit`, `SkipInodeUnreadable`

Entries from a walk carry `Generation` and `ParentInode` alongside the rest of
their inode metadata, because the walk reads each child's inode anyway to decide
whether to descend.

By default a walk never stops for damage. A directory that cannot be listed, or
only in part, an entry whose inode cannot be read, and a directory nested past
the 4096-level cap are each reported with a `WarnDegradedRead` naming the
inode, the path and the error, and the walk goes on with their siblings. Entry
records are still delivered, along with the records a damaged listing read
before the fault.

A walk can promise more than that, in one of two ways:

- **Fail rather than omit.** Set `Options.StopOnReadError` for every walk on
  the volume, or `WalkOptions.StopOnReadError` for one walk. The walk then
  returns an error naming the path and wrapping the cause at the first thing
  it would leave out, so a walk that returns nil delivered every live entry.
  `Options.Strict` does the same.
- **Report every omission.** Set `WalkOptions.OnSkip`. It is called once per
  omission with the path, the entry, a `SkipReason` and the error, and the walk
  carries on. Returning an error stops the walk and is returned unchanged. The
  callback belongs to the one walk, so nothing accumulates on the `FS` and
  concurrent walks do not see each other's skips.

| Reason | Meaning | What is still delivered |
|---|---|---|
| `SkipReadError` | The directory's data could not be read | Nothing inside it |
| `SkipPartialRead` | A record in the directory did not parse | The entries before the fault, after the `OnSkip` call; under `Permissive`, also the entries after it |
| `SkipDepthLimit` | The directory is nested past 4096 levels | Nothing inside it |
| `SkipInodeUnreadable` | The entry's inode could not be read | The entry, with its record's fields only (no `Generation`), and nothing beneath it |
| `SkipRevisit` | A directory already walked was named again | Everything: it was walked the first time. `err` is nil, and no option stops on it |

`(*FS).ReadInodeState(inodeNum uint32) (Inode, InodeState, error)` tells a live
inode (`InodeStateInUse`, with its `Generation`) from a free slot
(`InodeStateFree`) and from one it cannot judge (`InodeStateUnreadable`).
`ReadInode` cannot tell these apart, because a free slot reads without error.
A slot is only reported free once its table entry has been read to confirm it.

The same rule holds outside walks. Whatever a call cannot read and goes on
without — a directory, an inode, an inode or block bitmap, a journal block, an
attribute value stored in its own inode — it names in a `WarnDegradedRead`,
with what it left out because of it. Under `Options.StopOnReadError` (or
`Options.Strict`) the call returns that as an error instead, so a call that
returns nil left nothing out. That covers `ListDir` and the other listing
calls, `ListDirEx` with `WithInodeMetadata`, `File.ReadDir`, `BuildPathIndex`,
`ScanDeleted`, `DeletedEntries`, `ScanDirSlack`, `Report`, `ReportDeep`,
`InodeExtents`, `GetXAttrs`, `GetInlineXAttrs`, the journal calls and
`JournalIndex.BlockCopies`; the `Options.StopOnReadError` documentation lists
what each stops on. `StopOnReadError` also overrides `Permissive` where
`Permissive` would step over a damaged directory record or clip an overlapping
extent. `GetJournalFeatures`, `ScanForOrphanedInodes`, and `Open` when the
reader's `Stat` fails have no error to return, so they only warn.

Naming an inode:

- `(*FS).PathFor(inodeNum uint32) (string, error)`
- `(*FS).PathForContext(ctx context.Context, inodeNum uint32) (string, error)`
- `(*FS).BuildPathIndex() (*PathIndex, error)`
- `(*FS).BuildPathIndexContext(ctx context.Context) (*PathIndex, error)`
- `(*PathIndex).PathFor(inodeNum uint32) (string, error)`
- `(*PathIndex).PathsFor(inodeNum uint32) []string`
- `(*PathIndex).ParentOf(inodeNum uint32) (uint32, bool)`
- `(*PathIndex).Len() int`
- `(*PathIndex).Truncated() bool`

File access:

- `(*File).Name() string`
- `(*File).InodeNumber() uint32`
- `(*File).IsDirectory() bool`
- `(*File).Size() int64`
- `(*File).Read(p []byte) (int, error)`
- `(*File).ReadAt(p []byte, off int64) (int, error)`
- `(*File).ReadAll() ([]byte, error)`
- `(*File).ReadLink() (string, error)`
- `(*File).ReadDir() ([]DirEntry, error)`
- `(*FS).ReadFile(inodeNum uint32) ([]byte, error)`

Feature, xattr, journal, and integrity helpers:

- `(*FS).CheckRequiredFeatures() error`
- `(*FS).CheckOptionalFeatures() []string`
- `(*FS).DescribeFeatures() string`
- `(*FS).Report(name string) (EXTReport, error)`
- `(*FS).ReportDeep(name string) (EXTReport, error)`
- `(*FS).ReportWithOptions(name string, opts ReportOptions) (EXTReport, error)`
- `(*FS).WriteReport(name string, w io.Writer) error`
- `(*FS).WriteReportDeep(name string, w io.Writer) error`
- `(*FS).WriteReportWithOptions(name string, opts ReportOptions, w io.Writer) error`
- `(EXTReport).Summary() EXTReportSummary`
- `(EXTReport).FilterFiles(func(EXTFile) bool) []EXTFile`
- `(EXTReport).FilesByType(t string) []EXTFile`
- `(EXTReport).DeletedFiles() []EXTFile`
- `(EXTReport).FragmentedFiles() []EXTFile`
- `(*FS).GetXAttrs(inodeNum uint32) (XAttrList, error)`
- `(*FS).GetInlineXAttrs(inode *Inode) (XAttrList, error)`
- `(*FS).DescribeJournalStatus() (string, error)`
- `(*FS).GetJournalInode() uint32`
- `(*FS).ListJournalTransactions() ([]JournalTransaction, error)`
- `(*FS).ListJournalTransactionsContext(ctx context.Context) ([]JournalTransaction, error)`
- `(*FS).JournalBlockCopies(fsBlock uint64) ([][]byte, error)`
- `(*FS).JournalInodeVersions(inodeNum uint32) ([]Inode, error)`
- `(*FS).BuildJournalIndex() (*JournalIndex, error)`
- `(*FS).BuildJournalIndexContext(ctx context.Context) (*JournalIndex, error)`
- `(*JournalIndex).BlockCopies(fsBlock uint64) ([][]byte, error)`
- `(*JournalIndex).InodeVersions(inodeNum uint32) ([]Inode, error)`
- `(*JournalIndex).HasBlock(fsBlock uint64) bool`
- `(*JournalIndex).CopyCount(fsBlock uint64) int`
- `(*JournalIndex).Transactions() []JournalTransaction`
- `(*JournalIndex).Len() int`
- `(*FS).ValidateSuperblockIntegrity() []CorruptionReport`
- `(*FS).ValidateInodeIntegrity(inode *Inode) []CorruptionReport`
- `(*FS).ValidateGroupDescriptorIntegrity(groupNum uint32, gd *GroupDescriptor) []CorruptionReport`

Strict verification:

- `Options.Strict bool`
- `type StrictError struct { Check StrictCheck; Inode uint32; Block uint64; Detail string }`
- `type StrictCheck string` with `StrictExtentTail`, `StrictExtentRange`,
  `StrictDirTail`, `StrictDuplicateName`, `StrictHole`, `StrictUnwritten`,
  `StrictShortMap`, `StrictUnlinked`, `StrictDeleted`, `StrictBlockMapped`

`Strict` is for checking an image expected to be well formed, such as one your
own program just wrote. It implies `VerifyChecksums`, and also checks the
checksum tails of extent tree and directory blocks. It refuses:

- holes, unwritten runs, and short block maps in data being read;
- extents that run past the end of the filesystem;
- duplicate names in a directory;
- named inodes that are unlinked or deleted (checked during a walk);
- regular files, directories and slow symlinks that use block pointers on a
  filesystem with the extents feature. An ext3 volume converted to ext4
  legitimately keeps such inodes, so Strict rejects it;
- anything a call would leave out, which otherwise degrades to a warning.

A failed check returns a `*StrictError`. A call that stops because it would
leave something out returns an error naming what it could not read and
wrapping the cause instead, as `Options.StopOnReadError` does.

Leaving `Strict` off changes nothing.

On-disk constants and codecs:

- Superblock: `Magic`, `SuperblockOffset`, `SuperblockSize`, and an `SbOff*`
  offset for every field of `struct ext4_super_block`
- Group descriptors: `GdOff*`, `GroupDescSizeMin`, `GroupDescSize64Bit`
- Inodes: `InodeOff*`, `GoodOldInodeSize`, `RootInode`, `BadBlocksInode`,
  `GoodOldFirstIno`, `NBlocks`, `BlockMapSize`, `InlineSymlinkMax`
- Feature bits as `uint32`: `Compat*`, `Incompat*`, `ROCompat*`
- `InodeFlag*` (`uint32`), `Mode*` (`uint16`), `FileType*` and
  `DirTailFileType` (`uint8`)
- Extents and directories: `ExtentMagic`, `ExtentHeaderSize`,
  `ExtentEntrySize`, `ExtentInitMaxLen`, `ExtentTailSize`,
  `DirEntryHeaderSize`, `MaxNameLen`, `DirTailSize`
- Superblock values: `ChecksumTypeCRC32C`, `Hash*`, `FlagSignedHash`,
  `FlagUnsignedHash`, `DefMountUserXattr`, `DefMountACL`, `UUIDLen`,
  `VolumeNameLen`, `LastMountedLen`
- `CRC32C(seed uint32, b []byte) uint32`
- `MetadataSeed(uuid [16]byte, csumSeed uint32, hasCsumSeed bool) uint32`
- `SuperblockChecksum(raw []byte) uint32`
- `GroupDescChecksum(seed uint32, group uint32, raw []byte, descSize int) uint16`
- `InodeChecksum(seed uint32, ino, gen uint32, raw []byte, inodeSize int) (lo uint16, hi uint16, hasHi bool)`
- `BitmapChecksum(seed uint32, bitmap []byte) uint32`
- `ExtentTailChecksum(seed, ino, gen uint32, block []byte) uint32`
- `DirTailChecksum(seed, ino, gen uint32, block []byte) uint32`
- `EncodeTime(t time.Time) (sec uint32, extra uint32)`
- `DecodeTime(sec, extra uint32) time.Time`
- `MinTime`, `MaxTime`
- `HasSuperBackup(group uint32, sparseSuper, sparseSuper2 bool, backupBGs [2]uint32) bool`
- `DirRecLen(nameLen int) int`

Each codec follows the kernel function named in its doc comment. The tests check
each one against an image written by e2fsprogs. None of them reads an image, so
a program that writes ext4 can use the same code to stamp its structures that
libext uses to verify them. libext itself stays read-only.

`DecodeTime(0, 0)` returns 1970-01-01, as the kernel does. The `Inode` time
fields instead report a zero `time.Time` when both on-disk words are zero,
because an unset field is far more common than a file stamped at exactly the
epoch.

### Naming journal-discovered inodes

The journal reports what changed as block and inode numbers, never as paths.
`BuildPathIndex` walks the tree once so that any number of those numbers can be
named from a map:

```go
ctx := context.Background()

ix, err := vol.BuildPathIndexContext(ctx)
if err != nil {
	// handle error
}

txs, err := vol.ListJournalTransactionsContext(ctx)
if err != nil {
	// handle error
}

for _, tx := range txs {
	for _, tag := range tx.Tags {
		// tag.FSBlock names a filesystem block whose contents were journalled.
		_ = tag.FSBlock
	}
}

// Given an inode number from any source — the journal, the inode table, a
// deleted-entry scan — the index names it without walking again.
path, err := ix.PathFor(inodeNum)
if err != nil {
	// errors.Is(err, libext.ErrPathNotFound) means nothing in the live tree
	// links that inode, which is the ordinary answer for a deleted one.
}
_ = path
```

`(*FS).PathFor` is the single-shot form. It is cheap for a directory, which it
names by following `..` upward, but for anything else it walks the tree on every
call — so naming inodes in bulk should go through the index.

### Recovering what the journal remembers

`JournalBlockCopies` and `JournalInodeVersions` each walk the whole journal, so
they answer one question well and a thousand questions badly. `JournalIndex`
walks once and keeps the tag table; the block contents stay on disk and are read
per query.

```go
jx, err := vol.BuildJournalIndexContext(ctx)
if err != nil {
	// A filesystem with no journal reports that here rather than returning an
	// empty index.
}

// The cheap question first: most blocks were never journalled, and HasBlock
// answers from the map without reading anything.
for _, block := range changedBlocks {
	if !jx.HasBlock(block) {
		continue
	}
	copies, err := jx.BlockCopies(block) // newest first
	if err != nil {
		// handle error
	}
	_ = copies
}

// An unlink zeroes the extent tree in the live inode, but a journalled copy of
// the same inode-table block from before the unlink still carries it.
versions, err := jx.InodeVersions(inodeNum)
if err != nil {
	// handle error
}
for _, prior := range versions {
	_ = prior.Size // the inode as it stood when that transaction was written
}
```

Pair it with `BuildPathIndex` to turn the inode numbers the journal reports into
names: one walk of the tree and one walk of the journal answer every question
about both.

## Error Handling

The package returns ordinary Go errors and uses exported sentinel errors for the
main failure modes:

- `ErrInvalidSuperblock`
- `ErrChecksumMismatch`
- `ErrUnsupportedLayout`
- `ErrInvalidInode`
- `ErrNotDirectory`
- `ErrNotRegularFile`
- `ErrNotSymlink`
- `ErrPathNotFound`
- `ErrStrict`, wrapped by every `*StrictError` that `Options.Strict` returns. A
  failed checksum tail also matches `ErrChecksumMismatch`.

Use `errors.Is` when you want to branch on a known failure:

```go
f, err := vol.OpenPath("/does/not/exist")
if err != nil {
	if errors.Is(err, libext.ErrPathNotFound) {
		log.Printf("missing path")
		return
	}
	log.Fatal(err)
}
_ = f
```

The library also wraps some errors with additional context, such as the inode or
path involved in the failure.

## Report Consumption

Use struct-based report APIs when you want to process data in memory instead of
writing JSON.

```go
report, err := vol.ReportDeep("ext-report")
if err != nil {
	log.Fatal(err)
}

summary := report.Summary()
fmt.Printf("total=%d deleted=%d fragmented=%d\n",
	summary.Total,
	summary.Deleted,
	summary.Fragmented,
)

regular := report.FilesByType("file")
largeDeleted := report.FilterFiles(func(f libext.EXTFile) bool {
	return f.IsDeleted && f.Size > 1<<20
})

_ = regular
_ = largeDeleted
```

Every report carries `schema_version`, `library_version` and `generated` at its
root, plus the volume's `capabilities`. A report is evidence, and evidence
outlives the tool that produced it: a consumer should compare `schema_version`
against `ReportSchemaVersion` and refuse a document it does not understand
rather than read fields whose meaning may have moved. The version is incremented
when a field is removed, renamed, or changes meaning; adding a field does not
increment it, because a consumer that ignores the addition still reads the
document correctly.

All offsets in a report share one origin. `start_offset`, `end_offset`,
`ext_meta.offset` and every fragment offset include `Options.BaseOffset`, so a
report of a partition opened from a whole-disk reader describes that partition
where it actually sits.

## Platform Notes

- The library is pure Go and does not require cgo.
- It is read-only. It does not mount, modify, or repair filesystems.
- Any platform supported by Go can use the library as long as an `io.ReaderAt`
  source is available.
- `OpenFile` is convenient for regular image files. `Open` and `OpenWithSize`
  are better when you already have a file handle, memory mapping, or a custom
  reader implementation.
- The `tsk/` directory is reference and parity material; the library itself is
  implemented in Go.

## Examples

The repository includes runnable examples:

- `go run ./examples/basic <filesystem_image>`
- `go run ./examples/traverse <filesystem_image> <start_path>`
- `go run ./examples/extract <filesystem_image> <file_path> <output_path>`
- `go run ./examples/report <filesystem_image> <output_json> <standard|deep>`
- `go run ./examples/report_struct <filesystem_image> <standard|deep>`
- `go run ./examples/journal <filesystem_image>`
- `go run ./examples/xattr <filesystem_image> [path]`

They cover opening an image, walking directories, extracting file contents,
inspecting the journal, generating filesystem reports, and reading extended
attributes.

For report usage, `examples/report` demonstrates JSON output, while
`examples/report_struct` demonstrates direct struct consumption with summary and
filtering logic.

## Performance Notes

libext is optimized for direct parsing of on-disk structures rather than for a
kernel-style mounted filesystem interface.

- File content is read lazily through block mapping.
- `ReadAt` is a good fit for targeted extraction and random access.
- `ReadAll` is convenient, but it allocates the full file size.
- The parser preserves sparse regions and zero-filled holes during reads.
- For large images and repeated access patterns, reuse a single open volume
  instead of reopening the image.

If you need exact numbers for a workload, benchmark with your image sizes,
directory shapes, and access patterns. The dominant costs are usually image I/O,
directory fanout, and extent or indirect-block traversal depth.

## Development

Common development commands:

```bash
go test ./...
```

```bash
gofmt -w *.go examples/*/*.go
```

The test suite covers core parsing, feature validation, checksums, HTree logic,
journal parsing, xattrs, and corruption helpers. Project-level parity goals are
tracked in [PARITY_TSK.md](PARITY_TSK.md).
