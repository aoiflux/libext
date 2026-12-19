# Changelog

## v0.5.0

A walk now makes a promise a caller can build on. With `StopOnReadError` set,
either in `Options` for every walk on the volume or in the new `WalkOptions` for
a single walk, a walk that returns nil has delivered every live entry beneath its
start. Anything it would otherwise leave out ends the walk with an error that
names the path and wraps the cause. That covers a directory it cannot read, a
listing cut short by a malformed record (including one `Permissive` steps over),
an entry whose inode cannot be read, and a directory nested past the 4096-level
cap. Without the option, `WalkOptions.OnSkip` is told of each such omission
exactly once, with the path, the entry, a typed `SkipReason` and the error, and
the walk carries on. A directory reached a second time is reported as
`SkipRevisit` and never stops a walk, because nothing is missing.

The same rule now holds for every call, not only walks. Whatever a call cannot
read and goes on without, it names in a `WarnDegradedRead` together with what
it left out because of it; with `Options.StopOnReadError` or `Options.Strict`
set it returns that as an error instead. The `Options.StopOnReadError`
documentation lists each call and what it stops on. EXT-9 to EXT-21 below are
the places v0.4.2 left something out without a word, or warned where
`StopOnReadError` asked it to stop.

### Fixed

- **EXT-1: an entry whose inode could not be read slipped past
  `StopOnReadError`.** The walk handed the entry to its callback with a zero
  `Inode` and no `Generation`. If the entry was a directory, the walk never
  entered it. It recorded no warning and returned nil, so a walk asked to stop
  on read errors could lose a whole subtree. Such a walk now fails with an
  error naming the path and wrapping the read error (`ErrInvalidInode` for a
  number past the inode table). Without the option, the entry is still
  delivered and a `WarnDegradedRead` now names it.
- **EXT-2: a directory past the depth cap was skipped under
  `StopOnReadError`.** The walk warned and returned nil. It now fails with an
  error wrapping `ErrUnsupportedLayout`. The cap is still 4096 levels.
- **EXT-4: a zero record length silently ended a directory.** Without
  `Permissive`, a record whose length field was zero was taken for the end of
  the directory. Every record after it, in the same block or any later one,
  was lost with no error and no warning. A valid directory never has such a
  record, because record lengths tile every block, and e2fsck and the kernel's
  `ext4_check_dir_entry` both reject it. It is now a malformed record like any
  other: the listing returns the entries before it, plus an error wrapping
  `ErrUnsupportedLayout`. This applies to every listing call (`ListDir`,
  `ListDirEx`, `File.ReadDir`, `LookupPath`, `OpenPath`, an uncached
  `PathFor`, `EnhancedListDir`), and a walk under `StopOnReadError` now stops
  on it. A hole in a directory's block map also reads as zeros, so it is
  reported the same way. The kernel skips over such a hole, but libext cannot
  tell a hole from a lost block, so it reports the hole rather than guess.
- **EXT-6: damage that `Permissive` stepped over was invisible to a walk.**
  `Permissive` resynchronises past a malformed record with only a warning, and
  `ListDir` reports no error for it. A walk with `StopOnReadError` set
  therefore returned nil over whatever the damage covered. A walk now sees the
  first record that was stepped over. Under `StopOnReadError` it fails;
  otherwise it reports `SkipPartialRead`. `ListDir` under `Permissive` still
  returns nil, as `Permissive` promises.
- **EXT-7: record lengths on 64 KiB-block filesystems.** On such a volume, a
  record spanning a whole block cannot store its length in 16 bits, so ext4
  writes 0xFFFF (or 0) instead. libext rejected 0xFFFF as unaligned and read 0
  as the end of the directory. Lengths are now decoded as e2fsprogs'
  `ext2fs_get_rec_len` decodes them, in listings and in `ScanDirSlack`.
  Strict's directory-tail check already decoded the first record this way and
  now shares the same code. `DirEntry.RecLen` remains the raw on-disk field.
- **EXT-8: a record crossing a block boundary hid the records it covered.**
  Only the end of the whole directory was checked, so a record whose length
  ran into the next block was accepted. The parse then resumed partway through
  that block and silently passed over every record before that point. The
  kernel rejects this as a "directory entry overrun". A record must now end
  within its block, or within the inline area for an inline directory;
  otherwise it is a malformed record.
- **EXT-9: `BuildPathIndex` did not count an unreadable inode as missing.**
  An entry whose inode could not be read was indexed without the paths beneath
  it, and the index still said it was complete. It now reports itself
  `Truncated` and warns, naming the inode and the path.
- **EXT-10: `StopOnReadError` reached only walks.** Every other call warned
  and went on past what it could not read, the option set or not. It now ends
  `BuildPathIndex` (a directory, an entry's inode, nesting past the cap),
  `ListDir` and every listing call under `Permissive` (a record it would step
  over), `InodeExtents` and every file read under `Permissive` (an overlapping
  extent it would clip), `GetXAttrs` and `GetInlineXAttrs` (a value stored in
  its own inode), `Report` and `ReportDeep` (a file's block map),
  `ListJournalTransactions` and `FastCommitOps` (a journal block), and the
  orphan chain and orphan file read by `OrphanInodes` and `ScanDeleted`. Under
  `StopOnReadError`, what `Permissive` would step over or clip is an error
  again; `Permissive` alone behaves as before.
- **EXT-11: `ScanDeleted` stepped over what it could not read without a
  word.** A directory whose slack it could not scan, inodes in the table it
  could not read, and an inode or block bitmap it could not read were all
  passed over. The bitmaps left `Allocated` false, a claim that nothing had
  reused the inode, and `Recoverable` at its most cautious, with no reason
  given. Each is now a `WarnDegradedRead` naming the directory, the inodes (a
  run of them counted in one warning) or the group, or an error under
  `StopOnReadError`. A block pointer outside the volume still makes recovery
  `RecoveryPartial`, without a warning: it is a fact about the inode's map,
  not a read that failed.
- **EXT-12: the journal index dropped copies without a word.**
  `JournalIndex.BlockCopies` left out a copy whose block it could not read, so
  fewer copies read the same as a block journalled fewer times, and
  `BuildJournalIndex` dropped a tag naming a journal block past the journal's
  end. Both now warn, naming the filesystem block, or fail under
  `StopOnReadError`.
- **EXT-13: `ReportDeep` left out inodes it could not read.** They are now
  counted in one warning naming the first, or the report fails under
  `StopOnReadError`. A checksum that fails in the part of the inode table its
  group descriptor marks never written is not counted, here or in
  `ScanDeleted` with `IncludeUninit`: nothing ever set that checksum and the
  kernel never reads the slot, so nothing the filesystem holds is left out,
  and a healthy volume opened with `VerifyChecksums` or `Strict` reports
  exactly what it did before.
- **EXT-14: `ListDirEx` with `WithInodeMetadata` and `File.ReadDir` passed an
  unreadable inode off as an empty file.** The entry came back with only its
  record's fields and no warning. It still does, now with a warning naming the
  entry, its inode and its directory, or the listing fails under
  `StopOnReadError`.
- **EXT-15: `ScanDirSlack` checked recovered records against a partial
  listing.** `ShadowsLive` marks a recovered record that copies a live one.
  When the live records did not all parse, a copy of one past the damage read
  as a deletion. A warning now says the check was partial, or the scan fails
  under `StopOnReadError`.
- **EXT-16: an allocation bit past the end of its bitmap read as free.** A
  bitmap is one block, so a superblock that puts more inodes or blocks in a
  group than the block has bits asks about bits no bitmap holds; the kernel
  refuses such a superblock. `InodeAllocated` and `BlockAllocated` now return
  an error wrapping `ErrUnsupportedLayout` for those bits, as `BlockAllocated`
  already did for a block outside the filesystem.
- **EXT-17: `GetJournalFeatures` hid an unreadable journal.** The `journal_*`
  keys were simply missing. A warning now says why. It has no error to return.
- **EXT-18: a size probe that failed turned off bounds checking without a
  word.** When the reader's `Stat` failed, `Open` treated the image as having
  no known size. It still opens, and now warns that reads are not
  bounds-checked.
- **EXT-19: `ScanForOrphanedInodes` dropped `ScanDeleted`'s error.** A scan
  that ended early read as a complete one. It now warns that the list is
  incomplete. Its deprecation note, which said it never returns results, now
  says what it returns.
- **EXT-20: `ScanDeleted` skipped groups `Permissive` could not load.**
  `Permissive` opens an image whose later group descriptors cannot be read,
  keeping the groups before them, and the inode table pass covered only those.
  It now warns, naming the groups it could not examine, or fails under
  `StopOnReadError` with the descriptor's read error.
- **EXT-21: a fast-commit area larger than the journal was quietly shrunk.**
  `FastCommitOps` read the whole journal as fast-commit records, its own
  superblock and descriptors included. It still does by default, now with a
  warning; under `StopOnReadError` it returns an error wrapping
  `ErrUnsupportedLayout`.

EXT-1, EXT-2, EXT-4, EXT-6 and EXT-10 make `StopOnReadError` and `Strict` stop
in more places than before. That is the promise the option always made, so it
is listed here as a fix rather than placed behind a new option. A healthy
volume returns exactly what it did in v0.4.2.

### Changed

- **A walk that stops on an omission names the path.** When `Strict` or
  `StopOnReadError` ended a walk at a directory it could not list, the
  listing's error used to come back bare. It now comes back as
  `<path>: <error>`, wrapping the original, so `errors.Is` and `errors.As`
  still match. A Strict check that fails on a listing, such as a directory
  tail or a duplicate name, is wrapped the same way. The error for a malformed
  directory record, from a walk or from `ListDir`, now begins with the
  record's offset: `directory record at offset <n>: ...`.
- **`BuildPathIndex` keeps the entries read before a malformed record.** It
  used to drop any directory whose listing returned an error. With EXT-4, that
  would have lost the paths that a zero record length used to leave in place.
  For a malformed record, the index now keeps the entries before the fault,
  still reports itself `Truncated`, and warns that the directory was read only
  in part. A directory whose data cannot be read is still dropped.
- **The legacy orphan chain separates a loop from a break.** A link back into
  the chain is warned about as `orphan chain loops back to inode <n>`, since
  every member was already listed; a link past the inode count keeps its
  `orphan chain broken at inode <n>` warning and fails under
  `StopOnReadError`.
- `LibraryVersion`, recorded on every `EXTReport`, is now `v0.5.0`.
- **`testdata/apidiff.sh` fails when it cannot compare.** It printed `OK`
  when the working tree did not compile or `apidiff` could not be installed,
  because it only looked for an "Incompatible changes" heading. It now exits 1
  unless the comparison ran and found nothing incompatible. A change to
  `LibraryVersion`'s value, which every release makes, is the one change it
  lets through. It also passes shellcheck.
- **The `testdata/*.sh` scripts always check out with LF line endings.** A new
  `.gitattributes` sets `*.sh text eol=lf`. Without it, a Windows checkout with
  `core.autocrlf=true` writes them with CRLF, and bash refuses to run them.
- The `traverse` example checks its walk's error and prints the volume's
  warnings, rather than discarding both.

### Added

- **EXT-3: `WalkOptions`, `WalkDirWithOptions` and `WalkDirWithInodeOptions`.**
  These add a per-walk `StopOnReadError` and an `OnSkip(path, entry, reason,
  err) error` callback, in the shape `libfat` and `libxfat` share. `OnSkip`
  runs once per omission, straight after the walk callback has received that
  entry. Returning nil continues the walk; returning an error stops it, and
  that error is returned unchanged. The callback belongs to the one walk, so
  nothing accumulates on the `FS`, and there is no cap, no reset and no
  cross-talk between concurrent walks. `Warnings` is unchanged. The start
  directory, which the walk callback never receives, is reported as path `/`
  with an entry built from its inode. A start directory that cannot be listed
  can therefore now be seen at all; before, the walk returned nil and
  delivered nothing.
- `SkipReason`, with `SkipReadError`, `SkipPartialRead`, `SkipDepthLimit` and
  `SkipRevisit`, whose names and string values are shared with `libfat` and
  `libxfat`, and libext's own `SkipInodeUnreadable`. Each reason's doc comment
  says what is still delivered.
- **EXT-5: `SkipRevisit`.** A directory reached twice now has its own reason,
  separate from damage. Nothing is missing, `err` is nil, and no option stops
  on it. Its `WarnDegradedRead` is unchanged.
- **`ReadInodeState`**, which reports an inode as `InodeStateInUse` (with its
  `Generation`), `InodeStateFree` or `InodeStateUnreadable`. `ReadInode`
  cannot make this distinction, because a free slot reads without error.
  - Free: the inode bitmap marks the slot free and its table entry holds no
    linked, undeleted inode, or the inode has no links. A deletion time is not
    required, because the orphan list stores the next orphan's number in
    `i_dtime`. A slot in the part of the table never written is free without
    a read, and its `Inode` is the zero value.
  - Unreadable: the inode, its table entry or its bitmap cannot be read, or
    the bitmap marks the slot free while the table holds a linked, undeleted
    inode.
- `FuzzWalkSkipContract`. On mutated images it checks that `OnSkip` keeps its
  ordering and error shape, and that a walk under `StopOnReadError` returns
  nil only if a separate record scan finds every directory it entered
  undamaged and fully delivered. `FuzzOpen` now also runs every call that
  honours `StopOnReadError` with it set.

## v0.4.2

### Fixed

- **A forged inline-data size could end the process.** `inlineDataFromRaw`
  reserved `i_size` bytes before reading anything, and `i_size` comes off disk.
  One flipped bit in an inline file's `i_size_high` asked for 192 GiB and ended
  the process with `fatal error: runtime: out of memory`, which no `recover`
  can catch; an inline directory, whose size is the low word alone because
  `i_size_high` is `i_dir_acl` there, could still ask for 4 GiB. The claim is
  now checked against what an inode of that size can hold - the 60 bytes of
  `i_block` plus the inode's own xattr space, the bound
  `ext4_get_max_inline_size` measures - and a larger claim returns an error
  wrapping `ErrUnsupportedLayout` before anything is allocated. The buffer is
  then sized from the bytes actually present rather than from the bytes
  claimed. The allocation was reachable through `ReadFile`, `File.ReadAll`,
  `InlineData`, `ListDir` on an inline directory, and `File.ReadLink` on an
  inline symlink: the inline branch of `readInodeDataMapped` runs before the
  whole-file read limit, not after it.
- **`File.ReadAt` returned zeros for an inline-data file.** An inline inode
  owns no blocks, so the block-mapped read mapped nothing and filled the range
  with zeros, while `ReadFile` on the same inode returned the right bytes - a
  wrong answer rather than an error. `ReadAt`, and `Read` with it, now serve an
  inline inode from the inode, caching its contents on the same terms as the
  block map, and a read past the bytes actually stored returns `io.EOF`.
- **An uninitialised group's bitmap was sized from an unchecked field.**
  `s_blocks_per_group` is only checked non-zero, so a crafted superblock could
  make `BlockBitmap` allocate up to 512 MiB for a group flagged `BLOCK_UNINIT`.
  The allocation is now clamped to one block, which is the clamp the read path
  already applied. `BlockBitmap` and `InodeBitmap` therefore return one block's
  worth of bitmap where the superblock claims more bits than a bitmap block can
  hold.

### Changed

- **One unreadable directory no longer ends a `WalkDir`.** `WalkDir`,
  `WalkDirContext`, `WalkDirWithInode` and `WalkDirWithInodeContext` returned
  the error from the first directory they could not list, discarding every
  entry after it in that directory and in every ancestor, with no way for a
  caller to ask for it to be skipped. Such a directory is now named in a
  `WarnDegradedRead` carrying its inode, its path and the error, and the walk
  continues with its siblings - the choice `BuildPathIndex` already made over
  the same listing call. Where the listing yielded the records read before the
  fault, those are now reported rather than discarded. `Options.Strict` still
  ends the walk, and the new `Options.StopOnReadError` restores the old
  behaviour without Strict's other checks. `Report` and `WriteReport`, which
  walk the tree, now complete with a warning where they used to fail;
  `ReportDeep` already behaved this way.
- `LibraryVersion`, recorded on every `EXTReport`, is now `v0.4.2`.

### Added

- `Options.StopOnReadError`. `libfat` and `libxfat` carry the same field in
  their `WalkOptions`, with the same default: continue.
- `FuzzInlineInode`, over an inode forced onto the inline-data path. No
  existing target reached an inline regular file's 64-bit size: `FuzzOpen`
  calls `InlineData` only for the root, which is a directory.

### Removed

- The unexported `readInodeDataAt`, which had no callers and was the one
  remaining copy of the `ReadAt` bug: it resolved a block map with no
  inline-data branch.

## v0.4.1

### Fixed

- **Superblock times wrapped in 2106.** `MountTime` and `WriteTime` read only
  the 32-bit low word and ignored `s_mtime_hi` and `s_wtime_hi`. They are now
  decoded as the kernel's `ext4_get_tstamp` does: the low word, unsigned, plus
  the high byte shifted above it. For example, `s_wtime` of `0x00000010` with
  `s_wtime_hi` of 1 is 2106-02-07T06:28:32Z, where v0.4.0 returned
  1970-01-01T00:00:16Z. Times with a zero high byte are unchanged.
- **A Strict directory-tail error re-read the directory's block map.** To name
  the physical block in the error, libext resolved the directory's extent map
  a second time. It now uses the map the directory was just read through. The
  error's check, inode, block and detail are unchanged.

### Added

- `Superblock.MkfsTime` and `Superblock.LastCheck`, decoded from
  `s_mkfs_time` and `s_lastcheck` with their high bytes.
- A reference image with one written extent of exactly 32768 blocks, which is
  `ee_len` `0x8000` on disk (`testdata/e2fs_bigextent.img.bz2`, built by
  `testdata/mkbigextent.sh`). The v0.4.0 fix for such extents was tested only
  on synthetic images. mke2fs `-d` stops runs at 32767 blocks, so the script
  inserts the extent with debugfs, and e2fsck passes the result. The image is
  668 bytes; the test reads it without holding the 128 MiB in memory.

### Changed

- `LibraryVersion`, recorded on every `EXTReport`, is now `v0.4.1`.

## v0.4.0

### Fixed

- **Timestamps from 2038 to 2106 were decoded 136 years too late.** When an
  inode carries epoch bits, its 32-bit base was read as unsigned and the epoch
  OR-ed above it. The kernel instead reads the base as signed and adds the
  epoch (`ext4_decode_extra_time`). So 2038-01-19T03:14:08Z, stored as
  `0x80000000` with epoch 1, decoded as 2174. Any timestamp with nonzero epoch
  bits and the base's high bit set was affected: 2038 to 2106, 2174 to 2242
  and 2310 to 2378. Dates from 1901 to 2038 were not.
- **A symlink with a 60-byte target returned its block map as the target.**
  The kernel stores a target inline only when it is 59 bytes or shorter
  (`ext4_symlink`). A 60-byte target lives in a data block, but libext read
  `i_block` instead and returned the extent header (`0x0A 0xF3...`). libext now
  decides the way the kernel's `ext4_inode_is_fast_symlink` does: a link that
  owns no blocks beyond its xattr block is fast, provided its target is shorter
  than 60 bytes.
- **A written extent of exactly 32768 blocks read back as a hole.** `ee_len`
  was split into a flag bit and a 15-bit length, so `0x8000` became "unwritten,
  0 blocks" and was dropped. The kernel writes extents of exactly that length,
  so it can affect any file with a contiguous run of 128 MiB or more on 4 KiB
  blocks. The kernel's rule is now used (`EXT_INIT_MAX_LEN`):
  - `ee_len` of `0x8000` or less is a written extent of that many blocks.
  - `0x8001` to `0xFFFF` is an unwritten extent of `ee_len - 0x8000` blocks.

### Added

- `Options.Strict`, which verifies a well-formed image and implies
  `VerifyChecksums`. It adds:
  - extent tree block and directory block checksum tails;
  - refusal of holes, unwritten runs and short maps in data being read;
  - refusal of extents past the end of the filesystem;
  - refusal of duplicate names;
  - refusal of unlinked or deleted named inodes;
  - refusal of block-mapped inodes on an extents filesystem.

  Failures are `*StrictError` values (`Check`, `Inode`, `Block`, `Detail`)
  that wrap the new `ErrStrict`. A checksum failure also wraps
  `ErrChecksumMismatch`. Behaviour is unchanged when `Strict` is off.
- Pure codecs:
  - `CRC32C`, `MetadataSeed`
  - `SuperblockChecksum`, `GroupDescChecksum`, `InodeChecksum`,
    `BitmapChecksum`, `ExtentTailChecksum`, `DirTailChecksum`
  - `EncodeTime`, `DecodeTime`, `MinTime`, `MaxTime`
  - `HasSuperBackup`, `DirRecLen`

  The checksum codecs are checked against an image written by e2fsprogs
  (`testdata/e2fs_csum.img.gz`, built by `testdata/mkcsumimg.sh`).
- Exported on-disk constants:
  - every feature bit, typed `uint32`;
  - inode flags, mode bits and directory file types;
  - extent and directory layout sizes;
  - superblock field values;
  - an offset for every field of the superblock, group descriptor and inode
    (`SbOff*`, `GdOff*`, `InodeOff*`).

  The superblock table now covers all of `struct ext4_super_block`.
- `InodeFlagEAInode` is honoured when deciding whether a symlink is fast.

### Changed

- With `INCOMPAT_CSUM_SEED` set, a stored `s_checksum_seed` of zero is now used
  as the seed, as the kernel does. Before, libext fell back to the UUID-derived
  seed.
- `LibraryVersion`, recorded on every `EXTReport`, is now `v0.4.0`.
- `Inode` documentation now states that a zero time field means both on-disk
  words were zero. Behaviour is unchanged. `DecodeTime` returns the kernel's
  reading of that case, 1970-01-01.
