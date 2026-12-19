package libext

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
)

// A walk must either deliver every live entry beneath its start or say what it
// left out: under StopOnReadError by failing, otherwise through
// WalkOptions.OnSkip. Each section below is one way v0.4.2 stepped over part of
// a tree and still returned nil.

// ---------------------------------------------------------------------------
// fixtures
// ---------------------------------------------------------------------------

const (
	skipRootBlock = 220
	skipDirBlockA = 221
	skipDirBlockB = 222
	skipDirBlockC = 223

	skipA      = 55 // a.txt: read before the fault
	skipZ      = 56 // z.txt: the entry a fault hides
	skipDir    = 57 // the directory under test
	skipHidden = 58 // a record the fault itself sits in
	// skipAfter is the record after the damage in buildResyncFixture. Its
	// number matters: resynchronisation tries every 4-byte step through the
	// damage, and the step that lands on this record's inode field reads that
	// number's low half as a record length. 59 is not 4-byte aligned, so that
	// step fails and the next one lands on the record itself.
	skipAfter = 59

	// unreadableInode is past the end of every fixture's inode table, so a
	// record naming it is valid while the inode behind it cannot be read.
	unreadableInode = 60000
)

// buildSubdirFixture lays out root(2) -> name, a directory at inode skipDir
// mapped to blocks, whose contents fill writes. The regular files the records
// may name are created up front, so a fixture states only its records.
func buildSubdirFixture(t testing.TB, name string, blocks []uint32, fill func(img []byte)) []byte {
	t.Helper()
	img := buildTestImage(t, defaultSBConfig())

	var root []byte
	root = append(root, dirent(RootInode, 12, FileTypeDir, ".")...)
	root = append(root, dirent(RootInode, 12, FileTypeDir, "..")...)
	root = append(root, dirent(skipDir, uint16(testBlockSize-24), FileTypeDir, name)...)
	writeTestBlock(img, skipRootBlock, root)

	writeTestInode(img, RootInode, ModeDir|0o755, testBlockSize, 0,
		classicRoot([]uint32{skipRootBlock}, 0, 0, 0))
	writeTestInode(img, skipDir, ModeDir|0o755, uint32(len(blocks)*testBlockSize), 0,
		classicRoot(blocks, 0, 0, 0))
	for _, ino := range []uint32{skipA, skipZ, skipHidden, skipAfter} {
		writeTestInode(img, ino, ModeRegular|0o644, 0, 0, nil)
	}
	fill(img)
	return img
}

// dirHead is the "." and ".." pair every block directory opens with.
func dirHead(self, parent uint32) []byte {
	return append(dirent(self, 12, FileTypeDir, "."), dirent(parent, 12, FileTypeDir, "..")...)
}

// zeroLengthRecord is a record header whose length field is zero, followed by
// its name. Nothing after it is reachable by following record lengths.
func zeroLengthRecord(inode uint32, name string) []byte {
	b := make([]byte, 8+len(name))
	binary.LittleEndian.PutUint32(b[0:], inode)
	b[6] = uint8(len(name))
	b[7] = FileTypeRegular
	copy(b[8:], name)
	return b
}

// buildZeroRecLenFixture is /zdir with a.txt read before a zero record length
// and z.txt in a later block. With hole set, the zero comes from an unmapped
// block between them rather than from a record in the first one, which is how
// a short map presents to the parser.
func buildZeroRecLenFixture(t testing.TB, hole bool) []byte {
	t.Helper()
	blocks := []uint32{skipDirBlockA, skipDirBlockB}
	if hole {
		blocks = []uint32{skipDirBlockA, 0, skipDirBlockB}
	}
	return buildSubdirFixture(t, "zdir", blocks, func(img []byte) {
		first := dirHead(skipDir, RootInode)
		if hole {
			first = append(first, dirent(skipA, uint16(testBlockSize-24), FileTypeRegular, "a.txt")...)
		} else {
			first = append(first, dirent(skipA, 16, FileTypeRegular, "a.txt")...)
			first = append(first, zeroLengthRecord(skipHidden, "y.txt")...)
		}
		writeTestBlock(img, skipDirBlockA, first)
		writeTestBlock(img, skipDirBlockB, dirent(skipZ, testBlockSize, FileTypeRegular, "z.txt"))
	})
}

// buildResyncFixture is /rdir holding a, eight bytes of damage, then c.
// Options.Permissive resynchronises past the damage and recovers c.
func buildResyncFixture(t testing.TB) []byte {
	t.Helper()
	return buildSubdirFixture(t, "rdir", []uint32{skipDirBlockC}, func(img []byte) {
		block := dirHead(skipDir, RootInode)
		block = append(block, dirent(skipA, 12, FileTypeRegular, "a")...)
		block = append(block, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF)
		block = append(block, dirent(skipAfter, uint16(testBlockSize-len(block)), FileTypeRegular, "c")...)
		writeTestBlock(img, skipDirBlockC, block)
	})
}

// crossBlockDirData is two 1 KiB directory blocks where a.txt's record length
// runs 12 bytes past the end of the first block. The second block opens with
// h, the record that overrun covers, and then z.txt.
func crossBlockDirData() []byte {
	data := make([]byte, 2*testBlockSize)
	copy(data, dirHead(skipDir, RootInode))
	const overrun = 12
	aLen := testBlockSize - 24 + overrun
	copy(data[24:], dirent(skipA, uint16(aLen), FileTypeRegular, "a.txt")[:8+len("a.txt")])
	copy(data[testBlockSize:], dirent(skipHidden, overrun, FileTypeRegular, "h"))
	copy(data[testBlockSize+overrun:], dirent(skipZ, testBlockSize-overrun, FileTypeRegular, "z.txt"))
	return data
}

func buildCrossBlockFixture(t testing.TB) []byte {
	t.Helper()
	return buildSubdirFixture(t, "xdir", []uint32{skipDirBlockA, skipDirBlockB}, func(img []byte) {
		data := crossBlockDirData()
		writeTestBlock(img, skipDirBlockA, data[:testBlockSize])
		writeTestBlock(img, skipDirBlockB, data[testBlockSize:])
	})
}

// buildUnreadableInodeFixture lays out root(2) -> a.txt, lostdir, z.txt, where
// lostdir's record is valid but names an inode that cannot be read.
func buildUnreadableInodeFixture(t testing.TB) []byte {
	t.Helper()
	img := buildTestImage(t, defaultSBConfig())

	root := dirHead(RootInode, RootInode)
	root = append(root, dirent(skipA, 16, FileTypeRegular, "a.txt")...)
	root = append(root, dirent(unreadableInode, 16, FileTypeDir, "lostdir")...)
	root = append(root, dirent(skipZ, uint16(testBlockSize-len(root)), FileTypeRegular, "z.txt")...)
	writeTestBlock(img, skipRootBlock, root)

	writeTestInode(img, RootInode, ModeDir|0o755, testBlockSize, 0,
		classicRoot([]uint32{skipRootBlock}, 0, 0, 0))
	writeTestInode(img, skipA, ModeRegular|0o644, 0, 0, nil)
	writeTestInode(img, skipZ, ModeRegular|0o644, 0, 0, nil)
	return img
}

// deepFirstDir is the first inode buildDeepDirFixture hands out, past the
// reserved ones.
const deepFirstDir = 12

// buildDeepDirFixture lays out a chain of levels directories, each named "d",
// beneath the root, with leaf.txt in the deepest.
//
// The default geometry holds 64 inodes in 1 MiB, nowhere near the depth the
// walk's cap sits at, so this fixture sizes its own: one inode and one
// directory block per level, in an image grown to the block count its
// superblock claims.
func buildDeepDirFixture(t testing.TB, levels int) []byte {
	t.Helper()
	leaf := uint32(deepFirstDir + levels)
	inodes := (leaf + bitsPerByte) &^ (bitsPerByte - 1)
	tableBlocks := (int(inodes)*testInodeSize + testBlockSize - 1) / testBlockSize
	rootBlock := testInodeTableBlock + tableBlocks

	cfg := defaultSBConfig()
	cfg.inodesCount, cfg.inodesPerGroup = inodes, inodes
	cfg.blocksCount = uint64(rootBlock + levels + 1)
	img := buildTestImage(t, cfg)
	if size := int(cfg.blocksCount) * testBlockSize; size > len(img) {
		img = append(img, make([]byte, size-len(img))...)
	}

	writeDir := func(self, parent uint32, block int, child uint32, name string, fileType uint8) {
		b := dirHead(self, parent)
		b = append(b, dirent(child, uint16(testBlockSize-len(b)), fileType, name)...)
		writeTestBlock(img, uint64(block), b)
		writeTestInode(img, self, ModeDir|0o755, testBlockSize, 0,
			classicRoot([]uint32{uint32(block)}, 0, 0, 0))
	}

	writeDir(RootInode, RootInode, rootBlock, deepFirstDir, "d", FileTypeDir)
	for level := 1; level <= levels; level++ {
		self := uint32(deepFirstDir + level - 1)
		parent := self - 1
		if level == 1 {
			parent = RootInode
		}
		if level == levels {
			writeDir(self, parent, rootBlock+level, leaf, "leaf.txt", FileTypeRegular)
		} else {
			writeDir(self, parent, rootBlock+level, self+1, "d", FileTypeDir)
		}
	}
	writeTestInode(img, leaf, ModeRegular|0o644, 0, 0, nil)
	return img
}

func walkAllPaths(fs *FS) ([]string, error) {
	var seen []string
	err := fs.WalkDir(RootInode, func(p string, _ DirEntry) error {
		seen = append(seen, p)
		return nil
	})
	return seen, err
}

func entryNames(entries []DirEntry) []string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name)
	}
	return names
}

// ---------------------------------------------------------------------------
// EXT-1: an entry whose inode cannot be read
// ---------------------------------------------------------------------------

func TestWalkDirStopOnReadErrorFailsOnUnreadableInode(t *testing.T) {
	// v0.4.2 handed /lostdir to the callback with a zero Inode, never entered
	// it, recorded no warning and returned nil: a walk asked to stop on read
	// errors lost a whole subtree without a word.
	fs := openFixture(t, buildUnreadableInodeFixture(t), Options{StopOnReadError: true})

	seen, err := walkAllPaths(fs)
	if err == nil {
		t.Fatalf("WalkDir with StopOnReadError returned nil after stepping over /lostdir, "+
			"whose inode cannot be read; it reported %v", seen)
	}
	if !errors.Is(err, ErrInvalidInode) {
		t.Errorf("error = %v, want the inode read failure (ErrInvalidInode)", err)
	}
	if !strings.Contains(err.Error(), "/lostdir") {
		t.Errorf("error %q does not name the path it could not read", err)
	}
	if slices.Contains(seen, "/z.txt") {
		t.Errorf("the walk carried on past the failure: %v", seen)
	}
}

// ---------------------------------------------------------------------------
// EXT-2: a directory past the depth cap
// ---------------------------------------------------------------------------

func TestWalkDirStopOnReadErrorFailsAtDepthLimit(t *testing.T) {
	// v0.4.2 warned and returned nil: leaf.txt and everything else beneath the
	// cap was missing from a walk asked to stop rather than skip.
	fs := openFixture(t, buildDeepDirFixture(t, maxWalkDepth+1), Options{StopOnReadError: true})

	leafSeen := false
	err := fs.WalkDir(RootInode, func(_ string, e DirEntry) error {
		leafSeen = leafSeen || e.Name == "leaf.txt"
		return nil
	})
	if err == nil {
		t.Fatal("WalkDir with StopOnReadError returned nil without entering the directory past the depth cap")
	}
	if !errors.Is(err, ErrUnsupportedLayout) {
		t.Errorf("error = %v, want one wrapping ErrUnsupportedLayout", err)
	}
	if leafSeen {
		t.Error("leaf.txt was delivered from beyond the depth cap")
	}
}

// TestWalkDirDepthLimitBoundary is the control for the test above: a chain
// exactly as deep as the cap is walked whole, so the cap is not one level too
// tight.
func TestWalkDirDepthLimitBoundary(t *testing.T) {
	fs := openFixture(t, buildDeepDirFixture(t, maxWalkDepth), Options{StopOnReadError: true})

	leafSeen := false
	err := fs.WalkDir(RootInode, func(_ string, e DirEntry) error {
		leafSeen = leafSeen || e.Name == "leaf.txt"
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir over a chain exactly %d deep: %v", maxWalkDepth, err)
	}
	if !leafSeen {
		t.Error("leaf.txt was not delivered from a chain exactly as deep as the cap")
	}
	if n := len(degradedWarnings(fs)); n != 0 {
		t.Errorf("got %d degraded-read warnings for a chain within the cap", n)
	}
}

// ---------------------------------------------------------------------------
// EXT-4: a zero record length
// ---------------------------------------------------------------------------

func TestWalkDirStopOnReadErrorFailsOnZeroRecordLength(t *testing.T) {
	// v0.4.2 took a zero record length for the end of the directory: z.txt
	// vanished and the walk returned nil.
	for _, tc := range []struct {
		name string
		hole bool
	}{{"zero record mid-block", false}, {"hole between blocks", true}} {
		t.Run(tc.name, func(t *testing.T) {
			fs := openFixture(t, buildZeroRecLenFixture(t, tc.hole), Options{StopOnReadError: true})

			seen, err := walkAllPaths(fs)
			if err == nil {
				t.Fatalf("WalkDir with StopOnReadError returned nil; it reported %v and never /zdir/z.txt", seen)
			}
			if !errors.Is(err, ErrUnsupportedLayout) {
				t.Errorf("error = %v, want one wrapping ErrUnsupportedLayout", err)
			}
			if !strings.Contains(err.Error(), "/zdir") {
				t.Errorf("error %q does not name /zdir", err)
			}
		})
	}
}

func TestListDirReportsZeroRecordLength(t *testing.T) {
	// A zero record length is a malformed record, so ListDir reports it the way
	// it reports any other: the records before it, and an error.
	fs := openFixture(t, buildZeroRecLenFixture(t, false), Options{})

	entries, err := fs.ListDir(skipDir)
	if err == nil {
		t.Fatalf("ListDir returned %v and no error for a listing cut short by a zero record length",
			entryNames(entries))
	}
	if !errors.Is(err, ErrUnsupportedLayout) {
		t.Errorf("error = %v, want one wrapping ErrUnsupportedLayout", err)
	}
	if got, want := entryNames(entries), []string{".", "..", "a.txt"}; !slices.Equal(got, want) {
		t.Errorf("entries = %v, want the records before the fault %v", got, want)
	}
}

func TestBuildPathIndexKeepsEntriesBeforeFault(t *testing.T) {
	// The index must say it is incomplete, and must still name what it read:
	// dropping the records before the fault would lose paths v0.4.2 indexed.
	fs := openFixture(t, buildZeroRecLenFixture(t, false), Options{})

	ix, err := fs.BuildPathIndex()
	if err != nil {
		t.Fatalf("BuildPathIndex: %v", err)
	}
	if !ix.Truncated() {
		t.Error("the index does not report that /zdir was read only in part")
	}
	if p, err := ix.PathFor(skipA); err != nil || p != "/zdir/a.txt" {
		t.Errorf("PathFor(a.txt) = %q, %v; want /zdir/a.txt", p, err)
	}
}

// ---------------------------------------------------------------------------
// EXT-6: damage Options.Permissive steps over
// ---------------------------------------------------------------------------

func TestWalkDirStopOnReadErrorFailsOnPermissiveResync(t *testing.T) {
	// Permissive resynchronises past a damaged record with only a warning, and
	// ListDir reports no error, so v0.4.2's walk returned nil even with
	// StopOnReadError set: whatever the damage covered was gone.
	fs := openFixture(t, buildResyncFixture(t), Options{Permissive: true, StopOnReadError: true})

	seen, err := walkAllPaths(fs)
	if err == nil {
		t.Fatalf("WalkDir with StopOnReadError returned nil over a record Permissive stepped past; it reported %v", seen)
	}
	if !errors.Is(err, ErrUnsupportedLayout) {
		t.Errorf("error = %v, want one wrapping ErrUnsupportedLayout", err)
	}
	if !strings.Contains(err.Error(), "/rdir") {
		t.Errorf("error %q does not name /rdir", err)
	}
}

// TestListDirPermissiveStillReturnsNil pins what Permissive promises ListDir:
// a partial answer rather than none. Only a walk, which can say what it
// skipped, reports the damage.
func TestListDirPermissiveStillReturnsNil(t *testing.T) {
	fs := openFixture(t, buildResyncFixture(t), Options{Permissive: true})

	entries, err := fs.ListDir(skipDir)
	if err != nil {
		t.Fatalf("Permissive ListDir returned %v", err)
	}
	if got, want := entryNames(entries), []string{".", "..", "a", "c"}; !slices.Equal(got, want) {
		t.Errorf("entries = %v, want %v", got, want)
	}
}

// ---------------------------------------------------------------------------
// EXT-7: record lengths on a 64 KiB-block filesystem
// ---------------------------------------------------------------------------

// largeBlockSize is the one block size whose record lengths need decoding: a
// whole block does not fit in the 16-bit field.
const largeBlockSize = 65536

// largeBlockRecord writes a record header at off whose length field holds raw.
func largeBlockRecord(data []byte, off int, inode uint32, raw uint16, name string) {
	binary.LittleEndian.PutUint32(data[off:], inode)
	binary.LittleEndian.PutUint16(data[off+4:], raw)
	data[off+6] = uint8(len(name))
	data[off+7] = FileTypeRegular
	copy(data[off+8:], name)
}

func TestParseDirEntriesDecodesLargeBlockRecLen(t *testing.T) {
	// e2fsprogs (ext2fs_get_rec_len) and the kernel read 0xFFFF, and 0, as
	// "the whole block" once blocks are 64 KiB. v0.4.2 rejected 0xFFFF as
	// unaligned and took 0 for the end of the directory.
	fs := &FS{sb: Superblock{FeatureIncompat: IncompatFiletype, BlockSize: largeBlockSize}}

	data := make([]byte, 2*largeBlockSize)
	largeBlockRecord(data, 0, 11, 0xFFFF, "a")
	largeBlockRecord(data, largeBlockSize, 12, 0, "b")

	entries, err := fs.parseDirEntries(data)
	if err != nil {
		t.Fatalf("parseDirEntries: %v (entries %v)", err, entryNames(entries))
	}
	if got, want := entryNames(entries), []string{"a", "b"}; !slices.Equal(got, want) {
		t.Errorf("entries = %v, want %v", got, want)
	}
	// RecLen stays the on-disk field: a whole 64 KiB block does not fit in it.
	if len(entries) == 2 && (entries[0].RecLen != 0xFFFF || entries[1].RecLen != 0) {
		t.Errorf("RecLen = %#x, %#x; want the on-disk 0xffff and 0", entries[0].RecLen, entries[1].RecLen)
	}

	// Below 64 KiB the field is literal, so a zero there is still damage.
	small := &FS{sb: Superblock{FeatureIncompat: IncompatFiletype, BlockSize: 4096}}
	block := make([]byte, 4096)
	largeBlockRecord(block, 0, 11, 0, "a")
	if _, err := small.parseDirEntries(block); err == nil {
		t.Error("a zero record length on a 4 KiB-block filesystem was accepted")
	}
}

func TestScanDirBlockSlackDecodesLargeBlockRecLen(t *testing.T) {
	// A live record spanning a whole 64 KiB block holds 0xFFFF on disk. v0.4.2
	// stopped there as if the block were damaged, so the stale record in its
	// slack was never found.
	fs := &FS{sb: Superblock{FeatureIncompat: IncompatFiletype, BlockSize: largeBlockSize, InodesCount: 64}}

	block := make([]byte, largeBlockSize)
	largeBlockRecord(block, 0, 11, 0xFFFF, "a")
	largeBlockRecord(block, DirRecLen(1), 13, 20, "gone")

	found := fs.scanDirBlockSlack(2, block, 0)
	if len(found) != 1 || found[0].Name != "gone" {
		t.Errorf("slack scan found %+v, want the stale record \"gone\"", found)
	}
}

// ---------------------------------------------------------------------------
// EXT-8: a record running past the end of its block
// ---------------------------------------------------------------------------

func TestParseDirEntriesRejectsRecordCrossingBlock(t *testing.T) {
	// A record never spans two blocks; the kernel calls one that does a
	// "directory entry overrun". v0.4.2 checked only the end of the whole
	// stream, so it followed a.txt's length into the second block, landed on
	// z.txt and silently lost h.
	fs := &FS{sb: Superblock{FeatureIncompat: IncompatFiletype, BlockSize: testBlockSize}}

	entries, err := fs.parseDirEntries(crossBlockDirData())
	if err == nil {
		t.Fatalf("a record crossing a block boundary was accepted; parsed %v", entryNames(entries))
	}
	if !errors.Is(err, ErrUnsupportedLayout) {
		t.Errorf("error = %v, want one wrapping ErrUnsupportedLayout", err)
	}
	if got, want := entryNames(entries), []string{".", ".."}; !slices.Equal(got, want) {
		t.Errorf("entries = %v, want the records before the fault %v", got, want)
	}
}

func TestWalkDirStopOnReadErrorFailsOnRecordCrossingBlock(t *testing.T) {
	fs := openFixture(t, buildCrossBlockFixture(t), Options{StopOnReadError: true})

	seen, err := walkAllPaths(fs)
	if err == nil {
		t.Fatalf("WalkDir with StopOnReadError returned nil; it reported %v and never /xdir/h", seen)
	}
	if !errors.Is(err, ErrUnsupportedLayout) {
		t.Errorf("error = %v, want one wrapping ErrUnsupportedLayout", err)
	}
}

// ---------------------------------------------------------------------------
// EXT-3: WalkOptions and OnSkip
// ---------------------------------------------------------------------------

// skipRecord is one OnSkip call. after is how many entries fn had received when
// it was made, which pins where in the walk it came.
type skipRecord struct {
	path   string
	entry  DirEntry
	reason SkipReason
	err    error
	after  int
}

func skipSummary(skips []skipRecord) []string {
	out := make([]string, 0, len(skips))
	for _, s := range skips {
		out = append(out, fmt.Sprintf("%s %s inode=%d after=%d", s.path, s.reason, s.entry.Inode, s.after))
	}
	return out
}

// collectWalk runs WalkDirWithOptions from start with an OnSkip that records
// every call. It also checks the ordering and error shape OnSkip promises: a
// skip names the entry fn received immediately before it, or the start
// directory, which fn never receives and which is listed before anything is
// delivered; and err is nil for a revisit and only for a revisit.
func collectWalk(t *testing.T, fs *FS, start uint32, opts WalkOptions) ([]string, []skipRecord, error) {
	t.Helper()
	var paths []string
	var skips []skipRecord
	opts.OnSkip = func(p string, e DirEntry, reason SkipReason, err error) error {
		followsFn := len(paths) > 0 && paths[len(paths)-1] == p
		isStart := len(paths) == 0 && p == "/"
		if !followsFn && !isStart {
			t.Errorf("OnSkip(%q) did not follow the walk callback for the same path; delivered so far %v", p, paths)
		}
		if (err == nil) != (reason == SkipRevisit) {
			t.Errorf("OnSkip(%q, %s) err = %v; err is nil for a revisit and only for a revisit", p, reason, err)
		}
		skips = append(skips, skipRecord{path: p, entry: e, reason: reason, err: err, after: len(paths)})
		return nil
	}
	err := fs.WalkDirWithOptions(context.Background(), start, opts, func(p string, _ DirEntry) error {
		paths = append(paths, p)
		return nil
	})
	return paths, skips, err
}

// buildMixedSkipFixture puts three kinds of skip in one tree, in record order:
// root(2) -> a.txt, baddir (cannot be listed), lostfile (inode cannot be read),
// sub (holding loop, a second name for the root), z.txt.
func buildMixedSkipFixture(t testing.TB) []byte {
	t.Helper()
	img := buildTestImage(t, defaultSBConfig())

	root := dirHead(RootInode, RootInode)
	root = append(root, dirent(skipA, 16, FileTypeRegular, "a.txt")...)
	root = append(root, dirent(damagedBad, 16, FileTypeDir, "baddir")...)
	root = append(root, dirent(unreadableInode, 16, FileTypeRegular, "lostfile")...)
	root = append(root, dirent(skipDir, 12, FileTypeDir, "sub")...)
	root = append(root, dirent(skipZ, uint16(testBlockSize-len(root)), FileTypeRegular, "z.txt")...)
	writeTestBlock(img, skipRootBlock, root)

	sub := dirHead(skipDir, RootInode)
	sub = append(sub, dirent(RootInode, uint16(testBlockSize-len(sub)), FileTypeDir, "loop")...)
	writeTestBlock(img, skipDirBlockA, sub)

	writeTestInode(img, RootInode, ModeDir|0o755, testBlockSize, 0,
		classicRoot([]uint32{skipRootBlock}, 0, 0, 0))
	writeTestInode(img, skipDir, ModeDir|0o755, testBlockSize, 0,
		classicRoot([]uint32{skipDirBlockA}, 0, 0, 0))
	// The same unparseable extent tree buildDamagedSubdirFixture uses.
	writeTestInode(img, damagedBad, ModeDir|0o755, testBlockSize,
		InodeFlagExtents, bytes.Repeat([]byte{0xAB}, 60))
	writeTestInode(img, skipA, ModeRegular|0o644, 0, 0, nil)
	writeTestInode(img, skipZ, ModeRegular|0o644, 0, 0, nil)
	return img
}

func TestWalkOptionsZeroValueMatchesWalkDirContext(t *testing.T) {
	// The options form is additive: with nothing set it is the walk existing
	// callers have - entries, order and error alike, for both callback shapes.
	for _, tc := range []struct {
		name string
		img  []byte
	}{
		{"nested", buildNestedDirFixture(t)},
		{"damaged subdir", buildDamagedSubdirFixture(t)},
		{"unreadable inode", buildUnreadableInodeFixture(t)},
		{"mixed", buildMixedSkipFixture(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := openFixture(t, tc.img, Options{})
			ctx := context.Background()

			var plain, withOpts, plainInode, withOptsInode []string
			record := func(dst *[]string) func(string, DirEntry) error {
				return func(p string, e DirEntry) error {
					*dst = append(*dst, fmt.Sprintf("%s ino=%d gen=%d", p, e.Inode, e.Generation))
					return nil
				}
			}
			recordInode := func(dst *[]string) func(string, DirEntry, Inode) error {
				return func(p string, e DirEntry, in Inode) error {
					*dst = append(*dst, fmt.Sprintf("%s ino=%d n=%d", p, e.Inode, in.Number))
					return nil
				}
			}
			errPlain := fs.WalkDirContext(ctx, RootInode, record(&plain))
			errOpts := fs.WalkDirWithOptions(ctx, RootInode, WalkOptions{}, record(&withOpts))
			errPlainInode := fs.WalkDirWithInodeContext(ctx, RootInode, recordInode(&plainInode))
			errOptsInode := fs.WalkDirWithInodeOptions(ctx, RootInode, WalkOptions{}, recordInode(&withOptsInode))

			if fmt.Sprint(errPlain) != fmt.Sprint(errOpts) || !slices.Equal(plain, withOpts) {
				t.Errorf("WalkDirContext gave %v, %v; WalkDirWithOptions gave %v, %v",
					plain, errPlain, withOpts, errOpts)
			}
			if fmt.Sprint(errPlainInode) != fmt.Sprint(errOptsInode) || !slices.Equal(plainInode, withOptsInode) {
				t.Errorf("WalkDirWithInodeContext gave %v, %v; WalkDirWithInodeOptions gave %v, %v",
					plainInode, errPlainInode, withOptsInode, errOptsInode)
			}
		})
	}
}

func TestWalkOnSkipReportsUnreadableDirectory(t *testing.T) {
	// v0.4.2 named /baddir only inside a warning's text. OnSkip hands over the
	// entry and the error themselves.
	fs := openFixture(t, buildDamagedSubdirFixture(t), Options{})

	paths, skips, err := collectWalk(t, fs, RootInode, WalkOptions{})
	if err != nil {
		t.Fatalf("WalkDirWithOptions: %v", err)
	}
	if want := []string{"/a.txt", "/baddir", "/z.txt"}; !slices.Equal(paths, want) {
		t.Errorf("walk reported %v, want %v", paths, want)
	}
	if len(skips) != 1 {
		t.Fatalf("OnSkip ran %d times, want once: %v", len(skips), skipSummary(skips))
	}
	s := skips[0]
	if s.path != "/baddir" || s.entry.Inode != damagedBad || s.reason != SkipReadError {
		t.Errorf("skip = %s, want /baddir %s inode=%d", skipSummary(skips)[0], SkipReadError, damagedBad)
	}
	if s.err == nil || !strings.Contains(s.err.Error(), "extent tree") {
		t.Errorf("skip error = %v, want the extent tree failure", s.err)
	}
}

func TestWalkOnSkipReportsUnreadableStartDirectory(t *testing.T) {
	// v0.4.2 walked a start directory it could not list as if it were empty:
	// nothing delivered, nil returned. The start has no record of its own, so
	// OnSkip receives one built from its inode.
	fs := openFixture(t, buildDamagedSubdirFixture(t), Options{})

	paths, skips, err := collectWalk(t, fs, damagedBad, WalkOptions{})
	if err != nil {
		t.Fatalf("WalkDirWithOptions: %v", err)
	}
	if len(paths) != 0 {
		t.Errorf("walk delivered %v from a directory it could not list", paths)
	}
	if len(skips) != 1 {
		t.Fatalf("OnSkip ran %d times, want once: %v", len(skips), skipSummary(skips))
	}
	s := skips[0]
	if s.path != "/" || s.reason != SkipReadError {
		t.Errorf("skip = %s, want / %s", skipSummary(skips)[0], SkipReadError)
	}
	if s.entry.Inode != damagedBad || s.entry.Name != "/" || s.entry.ParentInode != 0 || !s.entry.IsDirectory {
		t.Errorf("start entry = %+v, want Inode %d, Name \"/\", ParentInode 0, a directory", s.entry, damagedBad)
	}

	if _, skips, err := collectWalk(t, fs, damagedBad, WalkOptions{StopOnReadError: true}); err == nil || len(skips) != 0 {
		t.Errorf("StopOnReadError from an unlistable start: err = %v, skips %v; want an error and no skip",
			err, skipSummary(skips))
	}
}

func TestWalkOnSkipErrorStopsTheWalk(t *testing.T) {
	// The shape of a caller refusing a partial volume: the first skip ends it.
	fs := openFixture(t, buildDamagedSubdirFixture(t), Options{})

	refuse := errors.New("refusing a partial volume")
	calls := 0
	var paths []string
	err := fs.WalkDirWithOptions(context.Background(), RootInode, WalkOptions{
		OnSkip: func(string, DirEntry, SkipReason, error) error {
			calls++
			return refuse
		},
	}, func(p string, _ DirEntry) error {
		paths = append(paths, p)
		return nil
	})
	// Compared by identity rather than errors.Is: the contract is that OnSkip's
	// error comes back unchanged, not merely wrapped.
	if err != refuse {
		t.Fatalf("WalkDirWithOptions = %v, want OnSkip's own error unchanged", err)
	}
	if calls != 1 {
		t.Errorf("OnSkip ran %d times, want once", calls)
	}
	if want := []string{"/a.txt", "/baddir"}; !slices.Equal(paths, want) {
		t.Errorf("walk reported %v; it must stop at the skip, before /z.txt", paths)
	}
}

func TestWalkOptionsStopOnReadErrorFailsOnEveryOmission(t *testing.T) {
	// Per walk, the option asks of one walk what Options.StopOnReadError asks
	// of every walk on the volume. Each case is one SkipReason. OnSkip must not
	// hear of the omission that stopped the walk: nothing was skipped.
	for _, tc := range []struct {
		name string
		img  []byte
		opts Options
		path string // the path the error must name
		want error  // what the error must wrap
	}{
		{"read error", buildDamagedSubdirFixture(t), Options{}, "/baddir", ErrUnsupportedLayout},
		{"partial read: zero record length", buildZeroRecLenFixture(t, false), Options{}, "/zdir", ErrUnsupportedLayout},
		{"partial read: record crossing a block", buildCrossBlockFixture(t), Options{}, "/xdir", ErrUnsupportedLayout},
		{"partial read: permissive resync", buildResyncFixture(t), Options{Permissive: true}, "/rdir", ErrUnsupportedLayout},
		{"inode unreadable", buildUnreadableInodeFixture(t), Options{}, "/lostdir", ErrInvalidInode},
		{"depth limit", buildDeepDirFixture(t, maxWalkDepth+1), Options{}, "/d/d/d", ErrUnsupportedLayout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := openFixture(t, tc.img, tc.opts)

			_, skips, err := collectWalk(t, fs, RootInode, WalkOptions{StopOnReadError: true})
			if err == nil {
				t.Fatal("WalkDirWithOptions with StopOnReadError returned nil")
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want one wrapping %v", err, tc.want)
			}
			if !strings.Contains(err.Error(), tc.path) {
				t.Errorf("error %q does not name %s", err, tc.path)
			}
			if len(skips) != 0 {
				t.Errorf("OnSkip heard of the omission that stopped the walk: %v", skipSummary(skips))
			}
		})
	}
}

func TestWalkOptionsHealthyVolumeHasNoSkips(t *testing.T) {
	// A healthy volume has nothing to skip, so stopping on an omission changes
	// nothing about what is delivered.
	for _, tc := range []struct {
		name string
		fs   *FS
	}{
		{"nested fixture", openFixture(t, buildNestedDirFixture(t), Options{})},
		{"e2fsprogs image", openCsumImage(t, loadCsumImage(t), Options{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lax, skips, err := collectWalk(t, tc.fs, RootInode, WalkOptions{})
			if err != nil || len(skips) != 0 {
				t.Fatalf("default walk: err = %v, skips %v", err, skipSummary(skips))
			}
			strict, skips, err := collectWalk(t, tc.fs, RootInode, WalkOptions{StopOnReadError: true})
			if err != nil || len(skips) != 0 {
				t.Fatalf("stopping walk: err = %v, skips %v", err, skipSummary(skips))
			}
			if len(lax) == 0 || !slices.Equal(lax, strict) {
				t.Errorf("default walk reported %v, stopping walk %v", lax, strict)
			}
			if n := len(degradedWarnings(tc.fs)); n != 0 {
				t.Errorf("a healthy walk recorded %d degraded-read warnings", n)
			}
		})
	}
}

func TestConcurrentWalksKeepSkipsApart(t *testing.T) {
	// OnSkip is per walk and nothing about a skip is stored on the FS, so
	// walks sharing one volume each hear exactly their own skips, and one walk
	// stopping does not stop another. Meant for go test -race.
	fs := openFixture(t, buildMixedSkipFixture(t), Options{})

	_, ref, err := collectWalk(t, fs, RootInode, WalkOptions{})
	if err != nil {
		t.Fatalf("reference walk: %v", err)
	}
	want := skipSummary(ref)
	if len(want) != 3 {
		t.Fatalf("the fixture is meant to produce three skips, got %v", want)
	}

	const walkers, rounds = 8, 25
	var wg sync.WaitGroup
	for w := range walkers {
		stopping := w%2 == 1
		wg.Go(func() {
			for range rounds {
				_, skips, err := collectWalk(t, fs, RootInode, WalkOptions{StopOnReadError: stopping})
				switch {
				case stopping && (err == nil || len(skips) != 0):
					t.Errorf("stopping walk: err = %v, skips %v", err, skipSummary(skips))
				case !stopping && (err != nil || !slices.Equal(skipSummary(skips), want)):
					t.Errorf("default walk: err = %v, skips %v, want %v", err, skipSummary(skips), want)
				}
			}
		})
	}
	wg.Wait()
}

// ---------------------------------------------------------------------------
// OnSkip, reason by reason
// ---------------------------------------------------------------------------

func TestWalkOnSkipReportsUnreadableInode(t *testing.T) {
	// EXT-1. The entry is still delivered - its record is evidence - and then
	// reported, because its identity is incomplete and anything beneath it is
	// missing.
	fs := openFixture(t, buildUnreadableInodeFixture(t), Options{})

	paths, skips, err := collectWalk(t, fs, RootInode, WalkOptions{})
	if err != nil {
		t.Fatalf("WalkDirWithOptions: %v", err)
	}
	if want := []string{"/a.txt", "/lostdir", "/z.txt"}; !slices.Equal(paths, want) {
		t.Errorf("walk reported %v, want %v", paths, want)
	}
	if len(skips) != 1 {
		t.Fatalf("OnSkip ran %d times, want once: %v", len(skips), skipSummary(skips))
	}
	s := skips[0]
	if s.path != "/lostdir" || s.reason != SkipInodeUnreadable || !errors.Is(s.err, ErrInvalidInode) {
		t.Errorf("skip = %s (%v), want /lostdir %s wrapping ErrInvalidInode", skipSummary(skips)[0], s.err, SkipInodeUnreadable)
	}
	e := s.entry
	if e.Inode != unreadableInode || e.Name != "lostdir" || e.FileType != FileTypeDir || e.ParentInode != RootInode {
		t.Errorf("entry = %+v, want the record's own Inode, Name, FileType and ParentInode", e)
	}
	named := false
	for _, w := range degradedWarnings(fs) {
		named = named || strings.Contains(w.Detail, "/lostdir")
	}
	if !named {
		t.Errorf("no degraded-read warning names /lostdir: %v", fs.Warnings())
	}
}

func TestWalkOnSkipReportsDepthLimit(t *testing.T) {
	// EXT-2. Built inline rather than through collectWalk, which would keep
	// four thousand ever-longer paths.
	fs := openFixture(t, buildDeepDirFixture(t, maxWalkDepth+1), Options{})

	var last string
	delivered := 0
	leafSeen := false
	var skips []skipRecord
	err := fs.WalkDirWithOptions(context.Background(), RootInode, WalkOptions{
		OnSkip: func(p string, e DirEntry, reason SkipReason, err error) error {
			if p != last {
				t.Errorf("OnSkip(%q) did not follow the walk callback for the same path", p)
			}
			skips = append(skips, skipRecord{path: p, entry: e, reason: reason, err: err, after: delivered})
			return nil
		},
	}, func(p string, e DirEntry) error {
		last = p
		delivered++
		leafSeen = leafSeen || e.Name == "leaf.txt"
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDirWithOptions: %v", err)
	}
	if leafSeen {
		t.Error("leaf.txt was delivered from beyond the depth cap")
	}
	if delivered != maxWalkDepth+1 {
		t.Errorf("delivered %d entries, want every directory record (%d) and nothing beneath the cap",
			delivered, maxWalkDepth+1)
	}
	if len(skips) != 1 {
		t.Fatalf("OnSkip ran %d times, want once", len(skips))
	}
	s := skips[0]
	if s.reason != SkipDepthLimit || s.path != strings.Repeat("/d", maxWalkDepth+1) ||
		s.entry.Inode != deepFirstDir+maxWalkDepth || !errors.Is(s.err, ErrUnsupportedLayout) {
		t.Errorf("skip = %s at depth %d (%v), want %s for the deepest directory, inode %d",
			s.reason, strings.Count(s.path, "/"), s.err, SkipDepthLimit, deepFirstDir+maxWalkDepth)
	}
}

func TestWalkOnSkipReportsPartialListings(t *testing.T) {
	// EXT-4, EXT-6 and EXT-8. One SkipPartialRead per directory, before any of
	// its entries, and then the entries that did parse.
	for _, tc := range []struct {
		name  string
		img   []byte
		opts  Options
		dir   string
		paths []string
	}{
		{"zero record mid-block", buildZeroRecLenFixture(t, false), Options{},
			"/zdir", []string{"/zdir", "/zdir/a.txt"}},
		{"hole between blocks", buildZeroRecLenFixture(t, true), Options{},
			"/zdir", []string{"/zdir", "/zdir/a.txt"}},
		{"record crossing a block", buildCrossBlockFixture(t), Options{},
			"/xdir", []string{"/xdir"}},
		{"permissive resync", buildResyncFixture(t), Options{Permissive: true},
			"/rdir", []string{"/rdir", "/rdir/a", "/rdir/c"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := openFixture(t, tc.img, tc.opts)

			paths, skips, err := collectWalk(t, fs, RootInode, WalkOptions{})
			if err != nil {
				t.Fatalf("WalkDirWithOptions: %v", err)
			}
			if !slices.Equal(paths, tc.paths) {
				t.Errorf("walk reported %v, want %v", paths, tc.paths)
			}
			if len(skips) != 1 {
				t.Fatalf("OnSkip ran %d times, want once: %v", len(skips), skipSummary(skips))
			}
			s := skips[0]
			if s.path != tc.dir || s.reason != SkipPartialRead || s.entry.Inode != skipDir {
				t.Errorf("skip = %s, want %s %s inode=%d", skipSummary(skips)[0], tc.dir, SkipPartialRead, skipDir)
			}
			if s.after != 1 {
				t.Errorf("OnSkip came after %d entries; it must precede the directory's own", s.after)
			}
			if !errors.Is(s.err, ErrUnsupportedLayout) {
				t.Errorf("skip error = %v, want one wrapping ErrUnsupportedLayout", s.err)
			}
		})
	}
}

func TestWalkOnSkipReportsRevisit(t *testing.T) {
	// EXT-5. A second name for a directory already walked is reported apart
	// from damage, because nothing is missing: a caller may tolerate it, and a
	// walk asked to stop on omissions does not stop on it.
	img := buildNestedDirFixture(t)
	sub := dirHead(nestedSub, RootInode)
	sub = append(sub, dirent(nestedDeep, 20, FileTypeRegular, "deep.txt")...)
	sub = append(sub, dirent(RootInode, uint16(testBlockSize-len(sub)), FileTypeDir, "loop")...)
	writeTestBlock(img, nestedSubBlock, sub)
	fs := openFixture(t, img, Options{})

	paths, skips, err := collectWalk(t, fs, RootInode, WalkOptions{})
	if err != nil {
		t.Fatalf("WalkDirWithOptions: %v", err)
	}
	if len(skips) != 1 {
		t.Fatalf("OnSkip ran %d times, want once: %v", len(skips), skipSummary(skips))
	}
	if s := skips[0]; s.path != "/sub/loop" || s.reason != SkipRevisit || s.err != nil || s.entry.Inode != RootInode {
		t.Errorf("skip = %s (%v), want /sub/loop %s inode=%d with no error", skipSummary(skips)[0], s.err, SkipRevisit, RootInode)
	}

	strict, strictSkips, err := collectWalk(t, fs, RootInode, WalkOptions{StopOnReadError: true})
	if err != nil {
		t.Fatalf("StopOnReadError stopped on a revisit: %v", err)
	}
	if !slices.Equal(paths, strict) || !slices.Equal(skipSummary(skips), skipSummary(strictSkips)) {
		t.Errorf("stopping walk gave %v %v, default %v %v", strict, skipSummary(strictSkips), paths, skipSummary(skips))
	}
	if !hasWarning(fs.Warnings(), WarnDegradedRead) {
		t.Error("the revisit is no longer recorded as a warning")
	}
}
