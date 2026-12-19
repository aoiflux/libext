package libext

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"
	"time"
)

// Fuzz targets.
//
// These exist to discharge the panic-free obligation rather than to find
// interesting filesystems: every entry point must return an error on malformed
// input instead of panicking, recursing without bound, or allocating without
// bound. Run them with, for example:
//
//	go test -run xxx -fuzz FuzzOpen -fuzztime 60s
//
// The seeds are the fixtures the rest of the suite uses, so the corpus starts
// from structures that are already almost valid; that is where the interesting
// mutations are.

// fuzzOpBudget is how long any single operation may take on a fuzzed image.
// Generous enough that ordinary slowness passes, tight enough that a
// quadratic or unbounded path is caught rather than merely being slow.
const fuzzOpBudget = 5 * time.Second

func FuzzOpen(f *testing.F) {
	f.Add(buildTestImage(f, defaultSBConfig()))
	f.Add(buildDirFixture(f))
	f.Add(buildDeletedFixture(f))
	f.Add(make([]byte, 4096))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, img []byte) {
		fs, err := OpenWithOptions(bytes.NewReader(img), Options{Permissive: true})
		if err != nil {
			return
		}
		defer fs.Close()

		// Exercise the read paths an integrator would reach for. Any of these
		// may fail; none may panic, and none may run unboundedly: a parser fed
		// hostile input has to terminate, not merely avoid crashing.
		timed := func(name string, fn func()) {
			start := time.Now()
			fn()
			if elapsed := time.Since(start); elapsed > fuzzOpBudget {
				t.Fatalf("%s took %v on a %d byte image, over the %v budget",
					name, elapsed, len(img), fuzzOpBudget)
			}
		}

		timed("Superblock", func() { _ = fs.Superblock() })
		timed("GroupDescriptors", func() { _ = fs.GroupDescriptors() })
		timed("ListDir", func() { _, _ = fs.ListDir(RootInode) })
		timed("Extents", func() { _, _ = fs.Extents(RootInode) })
		timed("DataRuns", func() { _, _ = fs.DataRuns(RootInode) })
		timed("MetadataBlocks", func() { _, _ = fs.MetadataBlocks(RootInode) })
		timed("ReadInode", func() { _, _ = fs.ReadInode(RootInode) })
		timed("ScanDirSlack", func() { _, _ = fs.ScanDirSlack(RootInode) })
		timed("OrphanInodes", func() { _, _ = fs.OrphanInodes() })
		timed("InlineData", func() { _, _, _ = fs.InlineData(RootInode) })
		timed("GetXAttrs", func() { _, _ = fs.GetXAttrs(RootInode) })
		timed("DeletedEntries", func() {
			_, _ = fs.DeletedEntriesWithOptions(DeletedScanOptions{MaxResults: 16})
		})

		// The tree walk and the index build are the two recursions in the library
		// that a crafted image can drive: a directory reachable from itself, or a
		// chain deeper than any real filesystem. Both carry a cycle guard and a
		// depth cap, and both belong under the same budget as everything else.
		timed("WalkDir", func() {
			_ = fs.WalkDir(RootInode, func(string, DirEntry) error { return nil })
		})
		timed("WalkDirWithInode", func() {
			_ = fs.WalkDirWithInode(RootInode, func(string, DirEntry, Inode) error { return nil })
		})
		timed("BuildPathIndex", func() { _, _ = fs.BuildPathIndex() })
		timed("BuildJournalIndex", func() {
			// A crafted journal superblock can claim any number of blocks and any
			// tag layout, so the index build is as much an untrusted-input parser
			// as the walk is.
			if jx, err := fs.BuildJournalIndex(); err == nil {
				_, _ = jx.BlockCopies(0)
				_, _ = jx.InodeVersions(RootInode)
			}
		})
		timed("PathFor", func() { _, _ = fs.PathFor(RootInode) })
		timed("FastCommitOps", func() { _, _ = fs.FastCommitOps() })
		timed("GetJournalFeatures", func() { _ = fs.GetJournalFeatures() })

		// StopOnReadError turns each place a call would leave something out
		// into an early return, so every call that honours it is run again
		// with it set: those returns must neither panic nor leave a call
		// unbounded.
		stop, err := OpenWithOptions(bytes.NewReader(img), Options{Permissive: true, StopOnReadError: true})
		if err != nil {
			return
		}
		defer stop.Close()
		timed("StopOnReadError ListDirEx", func() {
			_, _ = stop.ListDirEx(RootInode, DirOptions{WithInodeMetadata: true})
		})
		timed("StopOnReadError BuildPathIndex", func() { _, _ = stop.BuildPathIndex() })
		timed("StopOnReadError DeletedEntries", func() {
			_, _ = stop.DeletedEntriesWithOptions(DeletedScanOptions{MaxResults: 16})
		})
		timed("StopOnReadError ScanForOrphanedInodes", func() { _ = stop.ScanForOrphanedInodes(16) })
		timed("StopOnReadError ScanDirSlack", func() { _, _ = stop.ScanDirSlack(RootInode) })
		timed("StopOnReadError GetXAttrs", func() { _, _ = stop.GetXAttrs(RootInode) })
		timed("StopOnReadError Extents", func() { _, _ = stop.Extents(RootInode) })
		timed("StopOnReadError journal", func() {
			_, _ = stop.FastCommitOps()
			if jx, err := stop.BuildJournalIndex(); err == nil {
				_, _ = jx.BlockCopies(0)
			}
		})
		timed("StopOnReadError ReportDeep", func() { _, _ = stop.ReportDeep("fuzz") })

		// Strict adds its own reads - tree block tails, directory tails, every
		// named inode - and must hold to the same budget.
		sfs, err := OpenWithOptions(bytes.NewReader(img), Options{Strict: true, Permissive: true})
		if err != nil {
			return
		}
		defer sfs.Close()
		timed("Strict WalkDirWithInode", func() {
			_ = sfs.WalkDirWithInode(RootInode, func(_ string, _ DirEntry, inode Inode) error {
				if inode.IsRegular {
					_, _ = sfs.ReadFile(inode.Number)
				}
				return nil
			})
		})
	})
}

// FuzzWalkSkipContract holds the walk to its promise on damaged images: a walk
// that stops on omissions returns nil only when it delivered every live entry,
// and a walk that does not stop reports through OnSkip whatever it left out.
// The seeds are the fixtures for each kind of omission, so a plain go test run
// checks the contract on every one of them.
//
// The fuzzer is handed only the parts of an image a walk reads past the
// superblock - the inode table and the directory blocks - laid over a fixed
// base image. Go's fuzzing engine makes no progress on a whole 1 MiB fixture,
// and mutating the superblock mostly exercises Open, which FuzzOpen covers.
// Even at 32 KiB the engine stalls while minimising each new input, so run it
// with minimisation off:
//
//	go test -run xxx -fuzz FuzzWalkSkipContract -fuzzminimizetime 1x -parallel 8

func FuzzWalkSkipContract(f *testing.F) {
	base := buildTestImage(f, defaultSBConfig())
	for _, img := range [][]byte{
		buildNestedDirFixture(f),
		buildDamagedSubdirFixture(f),
		buildMixedSkipFixture(f),
		buildZeroRecLenFixture(f, false),
		buildZeroRecLenFixture(f, true),
		buildResyncFixture(f),
		buildCrossBlockFixture(f),
		buildUnreadableInodeFixture(f),
	} {
		seed := fuzzWalkWindowsOf(img)
		if !bytes.Equal(fuzzWalkImage(base, seed), img) {
			f.Fatal("a seed fixture writes outside the fuzzed windows, so its seed would not reproduce it")
		}
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, windows []byte) {
		img := fuzzWalkImage(base, windows)
		for _, permissive := range []bool{false, true} {
			fs, err := OpenWithOptions(bytes.NewReader(img), Options{Permissive: permissive})
			if err != nil {
				return
			}
			checkWalkSkipContract(t, fs)
			fs.Close()
		}
	})
}

// fuzzWalkWindows are the block ranges of a default fixture image that
// FuzzWalkSkipContract mutates: the inode table, and the directory blocks the
// walk fixtures use.
var fuzzWalkWindows = [][2]int{
	{testInodeTableBlock, testInodeTableBlock + int(defaultSBConfig().inodesCount)*testInodeSize/testBlockSize},
	{nestedRootBlock, skipDirBlockC + 1},
}

func fuzzWalkWindowsOf(img []byte) []byte {
	var out []byte
	for _, w := range fuzzWalkWindows {
		out = append(out, img[w[0]*testBlockSize:w[1]*testBlockSize]...)
	}
	return out
}

// fuzzWalkImage lays windows over a copy of base, in order. A short input
// leaves the rest of base as it was; a long one is cut at the last window.
func fuzzWalkImage(base, windows []byte) []byte {
	img := bytes.Clone(base)
	for _, w := range fuzzWalkWindows {
		n := copy(img[w[0]*testBlockSize:w[1]*testBlockSize], windows)
		windows = windows[n:]
	}
	return img
}

// fuzzWalk is what one walk delivered and skipped.
type fuzzWalk struct {
	paths   []string
	entries []DirEntry
	skips   []skipRecord
	err     error
}

func runFuzzWalk(t *testing.T, fs *FS, stop bool) fuzzWalk {
	t.Helper()
	var w fuzzWalk
	start := time.Now()
	w.err = fs.WalkDirWithOptions(context.Background(), RootInode, WalkOptions{
		StopOnReadError: stop,
		OnSkip: func(p string, e DirEntry, reason SkipReason, err error) error {
			followsFn := len(w.paths) > 0 && w.paths[len(w.paths)-1] == p
			isStart := len(w.paths) == 0 && p == "/"
			if !followsFn && !isStart {
				t.Fatalf("OnSkip(%q, %s) did not follow the walk callback for the same path", p, reason)
			}
			switch reason {
			case SkipReadError, SkipPartialRead, SkipDepthLimit, SkipRevisit, SkipInodeUnreadable:
			default:
				t.Fatalf("OnSkip(%q) got unknown reason %q", p, reason)
			}
			if (err == nil) != (reason == SkipRevisit) {
				t.Fatalf("OnSkip(%q, %s) err = %v; err is nil for a revisit and only for a revisit", p, reason, err)
			}
			if stop && reason != SkipRevisit {
				t.Fatalf("OnSkip(%q, %s) in a walk that should have stopped there", p, reason)
			}
			w.skips = append(w.skips, skipRecord{path: p, entry: e, reason: reason, err: err, after: len(w.paths)})
			return nil
		},
	}, func(p string, e DirEntry) error {
		w.paths = append(w.paths, p)
		w.entries = append(w.entries, e)
		return nil
	})
	if elapsed := time.Since(start); elapsed > fuzzOpBudget {
		t.Fatalf("walk (stop=%v) took %v, over the %v budget", stop, elapsed, fuzzOpBudget)
	}
	return w
}

func checkWalkSkipContract(t *testing.T, fs *FS) {
	t.Helper()
	lax := runFuzzWalk(t, fs, false)
	strict := runFuzzWalk(t, fs, true)

	omissions := 0
	for _, s := range lax.skips {
		if s.reason != SkipRevisit {
			omissions++
		}
	}

	// The two walks are one traversal until the first omission, where the
	// stopping one ends.
	if len(strict.paths) > len(lax.paths) || !slices.Equal(strict.paths, lax.paths[:len(strict.paths)]) {
		t.Fatalf("stopping walk delivered %d paths that are not a prefix of the default walk's %d",
			len(strict.paths), len(lax.paths))
	}
	switch {
	case strict.err == nil && (lax.err != nil || omissions > 0 || len(strict.paths) != len(lax.paths)):
		t.Fatalf("stopping walk returned nil after %d entries; the default walk delivered %d, skipped %d and returned %v",
			len(strict.paths), len(lax.paths), omissions, lax.err)
	case strict.err != nil && lax.err == nil && omissions == 0:
		t.Fatalf("stopping walk failed (%v) where the default walk omitted nothing", strict.err)
	}
	if strict.err == nil {
		checkAgainstRecordScan(t, fs, strict)
	}
}

// checkAgainstRecordScan is the check that does not trust the listing code: a
// walk that returned nil while stopping on omissions must have delivered, for
// every directory it entered, exactly the live records a scan of that
// directory's blocks finds, and the scan must find no damage. Comparing two
// walks cannot catch a listing both walks cut short in silence; this can.
func checkAgainstRecordScan(t *testing.T, fs *FS, w fuzzWalk) {
	t.Helper()
	revisit := map[int]bool{}
	for _, s := range w.skips {
		revisit[s.after-1] = true
	}
	delivered := map[uint32]int{}
	entered := map[uint32]bool{RootInode: true}
	for i, e := range w.entries {
		delivered[e.ParentInode]++
		if e.IsDirectory && !revisit[i] {
			entered[e.Inode] = true
		}
	}
	for dir := range entered {
		live, damage := scanDirRecords(fs, dir)
		if damage != "" {
			t.Fatalf("stopping walk returned nil, but directory inode %d is damaged: %s", dir, damage)
		}
		if live != delivered[dir] {
			t.Fatalf("stopping walk returned nil, but delivered %d entries from directory inode %d, which holds %d live records",
				delivered[dir], dir, live)
		}
	}
}

// scanDirRecords counts a directory's live records, other than "." and "..",
// block by block, and describes the first damage it meets. It shares only the
// data read with the library, not the record parsing.
func scanDirRecords(fs *FS, dir uint32) (live int, damage string) {
	inode, err := fs.ReadInode(dir)
	if err != nil {
		return 0, err.Error()
	}
	data, _, err := fs.readInodeDataMapped(inode)
	if err != nil {
		return 0, err.Error()
	}
	bs := int(fs.sb.BlockSize)
	unit := bs
	if inode.HasInline {
		// Four bytes of parent inode, then records in one unit.
		if len(data) < 4 {
			return 0, ""
		}
		data = data[4:]
		unit = len(data)
	}
	if unit <= 0 {
		return 0, ""
	}
	hasFileType := fs.sb.FeatureIncompat&IncompatFiletype != 0

	for start := 0; start < len(data); start += unit {
		block := data[start:min(start+unit, len(data))]
		last := start+unit >= len(data)
		for off := 0; off < len(block); {
			if len(block)-off < DirEntryHeaderSize {
				// Too short for a record: harmless at the very end of the data,
				// damage anywhere else, where records must tile the block.
				if last {
					break
				}
				return live, fmt.Sprintf("offset %d: %d bytes left in the block", start+off, len(block)-off)
			}
			raw := binary.LittleEndian.Uint16(block[off+4:])
			n := int(raw)
			if bs >= 1<<16 {
				if raw == 0 || raw == 0xFFFF {
					n = bs
				} else {
					n = int(raw&^3) | int(raw&3)<<16
				}
			}
			nameLen := int(block[off+6])
			if !hasFileType {
				nameLen = int(binary.LittleEndian.Uint16(block[off+6:]))
			}
			if n < DirEntryHeaderSize || n%4 != 0 || off+n > len(block) || nameLen > 255 || nameLen > n-DirEntryHeaderSize {
				return live, fmt.Sprintf("offset %d: record length %d, name length %d", start+off, n, nameLen)
			}
			name := string(block[off+8 : off+8+nameLen])
			if binary.LittleEndian.Uint32(block[off:]) != 0 && name != "." && name != ".." {
				live++
			}
			off += n
		}
	}
	return live, ""
}

func FuzzParseExtentTree(f *testing.F) {
	f.Add(inodeRoot(extentHeader(1, 4, 0), extentLeafEntry(0, 2, 100)))
	f.Add(inodeRoot(extentHeader(1, 4, 1), extentIndexEntry(0, 5)))
	f.Add(inodeRoot(extentHeader(340, 340, 0)))
	f.Add(make([]byte, 60))

	f.Fuzz(func(t *testing.T, root []byte) {
		fs := newExtentFS(map[uint64][]byte{
			5: append(extentHeader(1, 84, 0), extentLeafEntry(0, 1, 20)...),
			9: bytes.Repeat([]byte{0xFF}, 1024),
		})
		// A self-referencing tree must terminate rather than exhaust the stack.
		_, _ = fs.parseExtentTree(root)

		// So must the strict walk, which also checks each block's tail.
		fs.opts.Strict = true
		fs.sb.FeatureROCompat = ROCompatMetadataCsum
		inode := Inode{Number: 12, Generation: 7}
		copy(inode.BlockRaw[:], root)
		_, _, _ = fs.parseInodeExtentTree(inode)
	})
}

// FuzzTimeCodec checks that every timestamp an inode can hold survives a
// decode and re-encode unchanged, so a writer using EncodeTime reproduces what
// a reader saw.
func FuzzTimeCodec(f *testing.F) {
	f.Add(uint32(0x80000000), uint32(1))
	f.Add(uint32(0x7FFFFFFF), uint32(3|999999999<<2))
	f.Add(uint32(0), uint32(0))

	f.Fuzz(func(t *testing.T, sec, extra uint32) {
		if extra>>2 >= 1e9 {
			return // not a nanosecond count the kernel writes
		}
		at := DecodeTime(sec, extra)
		gs, ge := EncodeTime(at)
		if gs != sec || ge != extra {
			t.Fatalf("(0x%08x, 0x%08x) decodes as %s, re-encodes as (0x%08x, 0x%08x)",
				sec, extra, at, gs, ge)
		}
	})
}

func FuzzParseDirEntries(f *testing.F) {
	f.Add(dirent(2, 12, FileTypeDir, "."))
	f.Add(damagedDirData())
	f.Add(make([]byte, 64))

	f.Fuzz(func(t *testing.T, data []byte) {
		for _, permissive := range []bool{false, true} {
			fs := &FS{
				sb:   Superblock{FeatureIncompat: IncompatFiletype, BlockSize: 1024},
				opts: Options{Permissive: permissive},
			}
			entries, _ := fs.parseDirEntries(data)
			// Whatever comes back must be self-consistent.
			for _, e := range entries {
				if int(e.NameLen) != len(e.Name) {
					t.Fatalf("NameLen %d does not match name %q", e.NameLen, e.Name)
				}
			}
			_ = fs.scanDirBlockSlack(2, data, 0)
		}
	})
}

func FuzzParseXAttrBlock(f *testing.F) {
	valid := make([]byte, 256)
	binary.LittleEndian.PutUint32(valid[0:], xattrInodeMagic)
	valid[xattrBlockHeaderSize] = 4
	valid[xattrBlockHeaderSize+1] = xattrNamespaceUser
	binary.LittleEndian.PutUint16(valid[xattrBlockHeaderSize+2:], 100)
	binary.LittleEndian.PutUint32(valid[xattrBlockHeaderSize+8:], 5)
	copy(valid[xattrBlockHeaderSize+16:], "test")
	copy(valid[100:], "value")

	f.Add(valid)
	f.Add(make([]byte, 32))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		_, _ = parseXAttrBlock(data)
		_, _ = parseXAttrEntries(data, 0, 0, len(data))
	})
}

func FuzzParseInode(f *testing.F) {
	f.Add(rawInode(256, func(raw []byte) {
		binary.LittleEndian.PutUint16(raw[InodeOffMode:], ModeRegular|0o644)
		binary.LittleEndian.PutUint16(raw[InodeOffExtraISize:], 32)
	}))
	f.Add(make([]byte, 128))

	f.Fuzz(func(t *testing.T, raw []byte) {
		// parseInode indexes fixed offsets; anything shorter than the base inode
		// is the caller's responsibility, so mirror that guard here.
		if len(raw) < GoodOldInodeSize {
			return
		}
		inode := parseInode(raw, 12)
		_ = inode.Timestamps()
		_ = inode.Deleted()
		_, _ = parseInodeXAttrs(raw, inode.ExtraISize)
	})
}

// FuzzInlineInode drives the inline-data assembler over a patched inode.
//
// FuzzOpen reaches InlineData only through the root, which is a directory, so
// its size is the low word alone and the 64-bit claim behind PAR-35 was out of
// reach. This target forces the inline flag on, so a regular file's
// i_size_high is in scope.
func FuzzInlineInode(f *testing.F) {
	f.Add(buildInodeWithXAttrs(f, ModeRegular|0o644, 19, InodeFlagInlineData,
		[]byte("tiny inline content"), nil))
	f.Add(buildInodeWithXAttrs(f, ModeRegular|0o644, 128, InodeFlagInlineData,
		bytes.Repeat([]byte("H"), inlineDataInBlock), []inodeXAttr{
			{index: xattrIndexSystem, name: inlineDataAttrName,
				value: bytes.Repeat([]byte("T"), 68)},
		}))
	f.Add(forgedInlineInode(f))
	f.Add(make([]byte, 256))

	f.Fuzz(func(t *testing.T, raw []byte) {
		// parseInode indexes fixed offsets, so anything shorter than the base
		// inode is the caller's responsibility, as in FuzzParseInode.
		if len(raw) < GoodOldInodeSize {
			return
		}
		// The flag is what puts an inode on this path at all, so it is forced
		// rather than left to the mutation: an input that cleared it would
		// exercise nothing.
		raw = append([]byte(nil), raw...)
		binary.LittleEndian.PutUint32(raw[InodeOffFlags:],
			le32(raw, InodeOffFlags)|InodeFlagInlineData)

		inode := parseInode(raw, 12)

		start := time.Now()
		data, err := (&FS{}).inlineDataFromRaw(inode, raw)
		if elapsed := time.Since(start); elapsed > fuzzOpBudget {
			t.Fatalf("inlineDataFromRaw took %v on a %d byte inode, over the %v budget",
				elapsed, len(raw), fuzzOpBudget)
		}

		// Whatever comes back has to fit the inode it came from. More than
		// that would mean the length was taken from the claimed size rather
		// than from the inode.
		if max := maxInlineDataSize(len(raw), inode.ExtraISize); len(data) > max {
			t.Fatalf("returned %d bytes from a %d byte inode holding at most %d (err=%v)",
				len(data), len(raw), max, err)
		}
	})
}

func FuzzParseJournal(f *testing.F) {
	f.Add(jbd2Superblock(4, 2, 0))
	f.Add(jbd2Descriptor(2, []uint64{100, 200}))
	f.Add(jbd2Commit(2, 0x69e58838, 1))
	f.Add(make([]byte, 256))

	f.Fuzz(func(t *testing.T, block []byte) {
		if jsb, err := ParseJournalSuperblock(block); err == nil {
			_ = parseJournalTags(block, jsb, 0)
		}
		_ = parseJournalTags(block, &JournalSuperblock{}, 0)
		_ = parseJournalTags(block, &JournalSuperblock{IncompatFeatures: journalIncompatCSumV3}, 0)
		_ = parseCommitTime(block)
		_ = parseFastCommitBlock(block, 0)
		_, _ = parseOrphanBlock(block)
	})
}

// ---------------------------------------------------------------------------
// resource ceilings
// ---------------------------------------------------------------------------

// TestCraftedGeometryDoesNotAllocate guards B1 from the other direction: the
// superblock is refused before any per-group allocation, so a claimed group
// count in the billions costs nothing.
func TestCraftedGeometryDoesNotAllocate(t *testing.T) {
	cfg := defaultSBConfig()
	cfg.blocksCount = 1 << 42
	cfg.blocksPerGroup = 1
	img := buildTestImage(t, cfg)

	done := make(chan error, 1)
	go func() {
		_, err := Open(bytes.NewReader(img))
		done <- err
	}()

	if err := <-done; err == nil {
		t.Fatal("Open accepted a superblock describing 2^42 groups")
	}
}

// TestUninitBitmapAllocationIsBounded is PAR-35's mistake in another place: a
// group's bitmap was sized from s_blocks_per_group, which the superblock only
// checks non-zero. A bitmap occupies at most one block, which is the clamp the
// read path already applied; the uninitialised path did not, so a crafted
// superblock could ask for up to 512 MiB per group before reading anything.
func TestUninitBitmapAllocationIsBounded(t *testing.T) {
	cfg := defaultSBConfig()
	cfg.blocksPerGroup = 1 << 20 // 128 KiB of bitmap; the field permits 512 MiB
	img := buildTestImage(t, cfg)

	// BLOCK_UNINIT is the path that allocates without reading a block first.
	binary.LittleEndian.PutUint16(img[testGroupDescOffset+GdOffFlags:], GroupBlockUninit)

	fs := openFixture(t, img, Options{})

	bitmap, err := fs.BlockBitmap(0)
	if err != nil {
		t.Fatalf("BlockBitmap: %v", err)
	}
	if max := int(fs.Superblock().BlockSize); len(bitmap) > max {
		t.Errorf("uninitialised block bitmap is %d bytes; one bitmap occupies at most %d",
			len(bitmap), max)
	}
}

// TestExtentDepthIsBounded is the stack-exhaustion guard from the other side:
// a cycle among index blocks must be refused rather than recursed.
func TestExtentDepthIsBounded(t *testing.T) {
	blocks := map[uint64][]byte{}
	// A chain of index blocks each pointing at the next, ending in a loop.
	for i := uint64(5); i < 12; i++ {
		next := i + 1
		if next == 12 {
			next = 5 // close the loop
		}
		blocks[i] = append(extentHeader(1, 84, 1), extentIndexEntry(0, next)...)
	}
	fs := newExtentFS(blocks)

	root := inodeRoot(extentHeader(1, 4, 2), extentIndexEntry(0, 5))
	if _, err := fs.parseExtentTree(root); err == nil {
		t.Fatal("a cyclic extent tree was accepted")
	}
}
