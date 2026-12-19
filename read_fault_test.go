package libext

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	iofs "io/fs"
	"slices"
	"strings"
	"testing"
)

// Nothing libext cannot read may go missing without a word. A call that cannot
// read part of what it was asked for either records a WarnDegradedRead saying
// what is missing and why or, under Options.StopOnReadError or Options.Strict,
// returns an error naming it. Each section below is a place v0.4.2 did
// neither, or warned where StopOnReadError asked it to stop.

// ---------------------------------------------------------------------------
// fixtures
// ---------------------------------------------------------------------------

// errInjectedRead is the failure failingReader returns, so a test can tell the
// read it broke from any other error.
var errInjectedRead = errors.New("injected read failure")

// failingReader serves a fixture image but fails every read that touches one
// of its bad blocks, the way a bad sector or a short image fails the read of a
// structure the superblock says is there. A test may change bad between calls
// to let one call through and break the next, never while a call is running.
type failingReader struct {
	img []byte
	bad map[uint64]bool
}

func (r *failingReader) ReadAt(p []byte, off int64) (int, error) {
	if len(p) > 0 {
		for b := off / testBlockSize; b <= (off+int64(len(p))-1)/testBlockSize; b++ {
			if r.bad[uint64(b)] {
				return 0, errInjectedRead
			}
		}
	}
	return bytes.NewReader(r.img).ReadAt(p, off)
}

func (r *failingReader) Size() int64 { return int64(len(r.img)) }

// openFailing opens img through a failingReader with the given blocks bad.
func openFailing(t testing.TB, img []byte, opts Options, bad ...uint64) (*FS, *failingReader) {
	t.Helper()
	r := &failingReader{img: img, bad: make(map[uint64]bool)}
	for _, b := range bad {
		r.bad[b] = true
	}
	fs, err := OpenWithOptions(r, opts)
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	return fs, r
}

// fixtureTableBlock is the fixture block holding an inode's table entry.
func fixtureTableBlock(num uint32) uint64 {
	return testInodeTableBlock + uint64(num-1)*testInodeSize/testBlockSize
}

// degradedWith reports whether one WarnDegradedRead mentions every part.
func degradedWith(fs *FS, parts ...string) bool {
	for _, w := range degradedWarnings(fs) {
		found := true
		for _, p := range parts {
			if !strings.Contains(w.Detail, p) {
				found = false
				break
			}
		}
		if found {
			return true
		}
	}
	return false
}

// errorNames fails the test unless err is non-nil and mentions every part.
func errorNames(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want one naming %q", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Errorf("error %q does not name %q", err, p)
		}
	}
}

const (
	// faultFirstInode opens inode table block faultTableBlock, which no live
	// entry in buildScanFaultFixture names: whatever fails there is a scan's
	// own read of the table, not one a directory listing made first.
	faultFirstInode = 49
	faultInodes     = testBlockSize / testInodeSize
	faultTableBlock = testInodeTableBlock + (faultFirstInode-1)*testInodeSize/testBlockSize
)

// buildScanFaultFixture is buildDeletedFixture with the inode table counted as
// written through faultTableBlock, so a scan of the table reaches it.
func buildScanFaultFixture(t testing.TB) []byte {
	t.Helper()
	img := buildDeletedFixture(t)
	setItableUnused(img, uint16(defaultSBConfig().inodesPerGroup-(faultFirstInode+faultInodes-1)))
	return img
}

// ---------------------------------------------------------------------------
// EXT-9: BuildPathIndex and an entry whose inode cannot be read
// ---------------------------------------------------------------------------

func TestBuildPathIndexMarksUnreadableInodeTruncated(t *testing.T) {
	// v0.4.2 took an entry whose inode it could not read for a file: nothing
	// beneath /lostdir was indexed, yet Truncated stayed false, so a miss read
	// as proof that an inode was linked nowhere.
	fs := openFixture(t, buildUnreadableInodeFixture(t), Options{})
	ix, err := fs.BuildPathIndex()
	if err != nil {
		t.Fatalf("BuildPathIndex: %v", err)
	}
	if !ix.Truncated() {
		t.Error("Truncated() = false, want true: whatever lies beneath /lostdir was not indexed")
	}
	if !degradedWith(fs, "/lostdir") {
		t.Errorf("no warning names /lostdir: %v", fs.Warnings())
	}
	// The record itself was read, so its own path stays indexed.
	if p, err := ix.PathFor(unreadableInode); err != nil || p != "/lostdir" {
		t.Errorf("PathFor(%d) = %q, %v; want /lostdir", unreadableInode, p, err)
	}
}

// ---------------------------------------------------------------------------
// EXT-10: StopOnReadError reaches every call, not only walks
// ---------------------------------------------------------------------------

func TestBuildPathIndexStopOnReadError(t *testing.T) {
	// v0.4.2 indexed past each of these with a warning even with
	// StopOnReadError set: only walks honoured it.
	for _, tc := range []struct {
		name string
		img  func(testing.TB) []byte
		path string
		want error
	}{
		{"unreadable inode", buildUnreadableInodeFixture, "/lostdir", ErrInvalidInode},
		{"unreadable directory", buildDamagedSubdirFixture, "/baddir", nil},
		{"directory read only in part", func(t testing.TB) []byte { return buildZeroRecLenFixture(t, false) },
			"/zdir", ErrUnsupportedLayout},
		{"nesting past the depth cap", func(t testing.TB) []byte { return buildDeepDirFixture(t, maxWalkDepth+1) },
			"/d/d/d", ErrUnsupportedLayout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := openFixture(t, tc.img(t), Options{StopOnReadError: true})
			_, err := fs.BuildPathIndex()
			errorNames(t, err, tc.path)
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("error = %v, want one wrapping %v", err, tc.want)
			}
		})
	}
}

func TestListDirPermissiveStopOnReadError(t *testing.T) {
	// Permissive steps over a malformed record; StopOnReadError asks that
	// anything stepped over be the call's error, and wins. v0.4.2 let
	// Permissive win, so ListDir returned nil over the damage.
	fs := openFixture(t, buildResyncFixture(t), Options{Permissive: true, StopOnReadError: true})
	if _, err := fs.ListDir(skipDir); !errors.Is(err, ErrUnsupportedLayout) {
		t.Errorf("ListDir = %v, want an error wrapping ErrUnsupportedLayout", err)
	}
	if _, err := fs.parseDirEntries(nil); err != nil {
		t.Errorf("parseDirEntries(nil) = %v, want nil: no data is no damage", err)
	}
}

func TestExtentClippingStopOnReadError(t *testing.T) {
	// Permissive clips an extent that overlaps the run before it, dropping the
	// overlap with a warning. That drops part of a file, and v0.4.2 did it
	// under StopOnReadError too.
	img := buildTestImage(t, defaultSBConfig())
	const file = 12
	tree := append(extentHeader(2, 4, 0), extentLeafEntry(0, 4, 100)...)
	tree = append(tree, extentLeafEntry(2, 4, 200)...)
	writeTestInode(img, file, ModeRegular|0o644, 6*testBlockSize, InodeFlagExtents, tree)

	fs := openFixture(t, img, Options{Permissive: true})
	inode, err := fs.ReadInode(file)
	if err != nil {
		t.Fatalf("ReadInode: %v", err)
	}
	if _, err := fs.InodeExtents(inode, ExtentOptions{}); err != nil {
		t.Fatalf("Permissive alone: %v, want the overlap clipped", err)
	}

	fs = openFixture(t, img, Options{Permissive: true, StopOnReadError: true})
	if _, err := fs.InodeExtents(inode, ExtentOptions{}); !errors.Is(err, ErrUnsupportedLayout) {
		t.Errorf("Permissive and StopOnReadError: %v, want an error wrapping ErrUnsupportedLayout", err)
	}
}

func TestXAttrValueInodeStopOnReadError(t *testing.T) {
	// An attribute whose value lives in an inode that cannot be read came back
	// empty with a warning, StopOnReadError or not.
	cfg := defaultSBConfig()
	cfg.inodeSize = 256
	cfg.compat = CompatExtAttr
	img := buildTestImage(t, cfg)
	const holder = 12
	writeRawInode(img, int(cfg.inodeSize), holder, buildInodeWithXAttrs(t, ModeRegular|0o644, 0, 0, nil,
		[]inodeXAttr{{index: xattrNamespaceUser, name: "big", inum: unreadableInode}}))

	fs := openFixture(t, img, Options{StopOnReadError: true})
	inode, err := fs.ReadInode(holder)
	if err != nil {
		t.Fatalf("ReadInode: %v", err)
	}
	_, err = fs.GetInlineXAttrs(&inode)
	errorNames(t, err, fmt.Sprint(unreadableInode))
	if !errors.Is(err, ErrInvalidInode) {
		t.Errorf("error = %v, want one wrapping ErrInvalidInode", err)
	}
}

func TestReportStopOnReadErrorFailsOnUnreadableBlockMap(t *testing.T) {
	// A file reported without its fragments is reported in part; v0.4.2 warned
	// and went on under StopOnReadError.
	img := buildDeletedFixture(t)
	// keep.txt claims an extent tree its i_block does not hold.
	writeTestInode(img, 40, ModeRegular|0o644, 100, InodeFlagExtents, bytes.Repeat([]byte{0xAB}, 60))
	for _, deep := range []bool{false, true} {
		fs := openFixture(t, img, Options{StopOnReadError: true})
		if _, err := fs.ReportWithOptions("t", ReportOptions{DeepScan: deep}); err == nil {
			t.Errorf("DeepScan %v: nil error, want the unreadable block map to end the report", deep)
		}
	}
}

func TestJournalStopOnReadError(t *testing.T) {
	// The journal walk and its fast-commit area warned and went on past a
	// block they could not read, StopOnReadError or not.
	t.Run("transaction walk", func(t *testing.T) {
		fs, _ := openFailing(t, buildJournalFixture(t, nil, 100), Options{StopOnReadError: true},
			testJournalFirstBlock+2)
		if _, err := fs.ListJournalTransactions(); !errors.Is(err, errInjectedRead) {
			t.Errorf("ListJournalTransactions = %v, want the injected read failure", err)
		}
	})
	t.Run("fast commit area", func(t *testing.T) {
		img := buildJournalFixture(t, nil, 100)
		writeTestBlock(img, testJournalFirstBlock, jbd2Superblock(4, 2, journalIncompatFastCommit))
		// s_num_fc_blks: the journal's last block is its fast-commit area.
		binary.BigEndian.PutUint32(img[testJournalFirstBlock*testBlockSize+84:], 1)
		fs, _ := openFailing(t, img, Options{StopOnReadError: true}, testJournalFirstBlock+3)
		if _, err := fs.FastCommitOps(); !errors.Is(err, errInjectedRead) {
			t.Errorf("FastCommitOps = %v, want the injected read failure", err)
		}
	})
}

func TestScanDeletedStopOnReadErrorOrphans(t *testing.T) {
	// v0.4.2 warned about an orphan chain or orphan file it could not follow and
	// went on, StopOnReadError or not.
	opts := DeletedScanOptions{SkipDirSlack: true, SkipInodeTable: true}
	t.Run("unreadable chain", func(t *testing.T) {
		img := buildScanFaultFixture(t)
		setLastOrphan(img, faultFirstInode)
		fs, _ := openFailing(t, img, Options{StopOnReadError: true}, faultTableBlock)
		_, err := fs.DeletedEntriesWithOptions(opts)
		errorNames(t, err, fmt.Sprint(faultFirstInode))
		if !errors.Is(err, errInjectedRead) {
			t.Errorf("error = %v, want the injected read failure", err)
		}
	})
	t.Run("broken chain", func(t *testing.T) {
		img := buildScanFaultFixture(t)
		setLastOrphan(img, defaultSBConfig().inodesCount+1)
		fs := openFixture(t, img, Options{StopOnReadError: true})
		_, err := fs.DeletedEntriesWithOptions(opts)
		errorNames(t, err, fmt.Sprint(defaultSBConfig().inodesCount+1))
	})
	t.Run("unreadable orphan file", func(t *testing.T) {
		img := buildScanFaultFixture(t)
		binary.LittleEndian.PutUint32(img[SuperblockOffset+0x5C:], CompatOrphanFile)
		binary.LittleEndian.PutUint32(img[SuperblockOffset+SbOffOrphanFileInode:], faultFirstInode)
		fs, _ := openFailing(t, img, Options{StopOnReadError: true}, faultTableBlock)
		if _, err := fs.DeletedEntriesWithOptions(opts); !errors.Is(err, errInjectedRead) {
			t.Errorf("error = %v, want the injected read failure", err)
		}
	})
}

// ---------------------------------------------------------------------------
// EXT-11: ScanDeleted and what it cannot read
// ---------------------------------------------------------------------------

func TestScanDeletedReportsWhatItCannotRead(t *testing.T) {
	// v0.4.2 stepped over each of these without a word: a directory whose slack
	// it could not scan, inodes it could not read, and bitmaps it could not
	// read. The bitmaps left Allocated false - a claim that nothing had reused
	// the inode - and Recoverable at its most cautious, with no reason given.
	for _, tc := range []struct {
		name     string
		img      func(testing.TB) []byte
		bad      []uint64
		opts     DeletedScanOptions
		warn     []string // what the warning must name
		stop     []string // what the error under StopOnReadError must name
		injected bool     // whether that error must wrap the injected failure
	}{
		{"directory slack", buildDamagedSubdirFixture, nil, DeletedScanOptions{},
			[]string{"/baddir", "slack"}, []string{"/baddir"}, false},
		{"inode table", buildScanFaultFixture, []uint64{faultTableBlock}, DeletedScanOptions{},
			[]string{fmt.Sprintf("%d inodes", faultInodes), fmt.Sprintf("inode %d", faultFirstInode)},
			[]string{fmt.Sprintf("inode %d", faultFirstInode)}, true},
		{"inode bitmap, inode table pass", buildDeletedFixture, []uint64{testInodeBitmapBlock}, DeletedScanOptions{},
			[]string{"inode bitmap of group 0"}, []string{"inode bitmap of group 0"}, true},
		{"inode bitmap, slack names", buildDeletedFixture, []uint64{testInodeBitmapBlock},
			DeletedScanOptions{SkipInodeTable: true, SkipOrphanList: true},
			[]string{"inode bitmap of group 0"}, []string{"inode bitmap of group 0"}, true},
		{"block bitmap", buildDeletedFixture, []uint64{testBlockBitmapBlock}, DeletedScanOptions{},
			[]string{"block bitmap of group 0"}, []string{"block bitmap of group 0"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs, _ := openFailing(t, tc.img(t), Options{}, tc.bad...)
			if _, err := fs.DeletedEntriesWithOptions(tc.opts); err != nil {
				t.Fatalf("scan: %v, want it to carry on past what it cannot read", err)
			}
			if !degradedWith(fs, tc.warn...) {
				t.Errorf("no warning names %q: %v", tc.warn, fs.Warnings())
			}

			fs, _ = openFailing(t, tc.img(t), Options{StopOnReadError: true}, tc.bad...)
			_, err := fs.DeletedEntriesWithOptions(tc.opts)
			errorNames(t, err, tc.stop...)
			if tc.injected && !errors.Is(err, errInjectedRead) {
				t.Errorf("error = %v, want the injected read failure", err)
			}
		})
	}
}

func TestStrictStopsOnScanReadFaults(t *testing.T) {
	// Strict verifies an image, so it must not pass over what it could not read
	// any more than StopOnReadError does.
	fs, _ := openFailing(t, buildScanFaultFixture(t), Options{Strict: true}, faultTableBlock)
	if _, err := fs.DeletedEntries(); !errors.Is(err, errInjectedRead) {
		t.Errorf("DeletedEntries under Strict = %v, want the injected read failure", err)
	}
}

// ---------------------------------------------------------------------------
// EXT-19: ScanForOrphanedInodes and a scan that ended early
// ---------------------------------------------------------------------------

func TestScanForOrphanedInodesReportsAnIncompleteScan(t *testing.T) {
	// It has no error to return, and v0.4.2 dropped ScanDeleted's, so a scan
	// that StopOnReadError ended early read as a complete one.
	fs, _ := openFailing(t, buildScanFaultFixture(t), Options{StopOnReadError: true}, faultTableBlock)
	fs.ScanForOrphanedInodes(100)
	if !degradedWith(fs, "incomplete") {
		t.Errorf("no warning says the list is incomplete: %v", fs.Warnings())
	}
}

// ---------------------------------------------------------------------------
// EXT-20: groups whose descriptors Permissive could not load at Open
// ---------------------------------------------------------------------------

// lostGroupReader serves an image but fails every read of group 1's
// descriptor, so a Permissive open keeps group 0 and drops group 1.
type lostGroupReader struct{ img []byte }

func (r lostGroupReader) ReadAt(p []byte, off int64) (int, error) {
	// With 1 KiB blocks the descriptor table starts at block 2.
	const group1 = 2*testBlockSize + GroupDescSizeMin
	if off < group1+GroupDescSizeMin && off+int64(len(p)) > group1 {
		return 0, errInjectedRead
	}
	return bytes.NewReader(r.img).ReadAt(p, off)
}

func (r lostGroupReader) Size() int64 { return int64(len(r.img)) }

func TestScanDeletedReportsGroupsDroppedAtOpen(t *testing.T) {
	// Permissive opens an image whose later group descriptors cannot be read,
	// keeping the groups before them. v0.4.2's inode table pass then scanned
	// only the groups it had and said nothing of the inodes in the rest.
	img := buildScanFaultFixture(t)
	// Two groups of 512 blocks, the second holding inodes 65 to 128.
	binary.LittleEndian.PutUint32(img[SuperblockOffset+0x20:], 512)
	binary.LittleEndian.PutUint32(img[SuperblockOffset+0x00:], 128)
	opts := DeletedScanOptions{SkipDirSlack: true, SkipOrphanList: true}

	open := func(o Options) *FS {
		t.Helper()
		fs, err := OpenWithOptions(lostGroupReader{img}, o)
		if err != nil {
			t.Fatalf("OpenWithOptions: %v", err)
		}
		if n := len(fs.GroupDescriptors()); n != 1 {
			t.Fatalf("open kept %d groups; the fixture means to drop group 1 of 2", n)
		}
		return fs
	}

	fs := open(Options{Permissive: true})
	if _, err := fs.DeletedEntriesWithOptions(opts); err != nil {
		t.Fatalf("DeletedEntriesWithOptions: %v", err)
	}
	if !degradedWith(fs, "group 1", "not examine") {
		t.Errorf("no warning names the group the scan left out: %v", fs.Warnings())
	}

	fs = open(Options{Permissive: true, StopOnReadError: true})
	_, err := fs.DeletedEntriesWithOptions(opts)
	errorNames(t, err, "group 1")
	if !errors.Is(err, errInjectedRead) {
		t.Errorf("error = %v, want the descriptor's read failure", err)
	}
}

// ---------------------------------------------------------------------------
// EXT-12: the journal index and a copy it cannot read
// ---------------------------------------------------------------------------

func TestJournalIndexReportsCopiesItCannotRead(t *testing.T) {
	// v0.4.2's BlockCopies left out a copy it could not read and said nothing,
	// so fewer copies read the same as a block journalled fewer times.
	const fsBlock = 100
	t.Run("default", func(t *testing.T) {
		fs, r := openFailing(t, buildJournalFixture(t, []byte("journalled"), fsBlock), Options{})
		ix, err := fs.BuildJournalIndex()
		if err != nil {
			t.Fatalf("BuildJournalIndex: %v", err)
		}
		r.bad[testJournalFirstBlock+2] = true
		copies, err := ix.BlockCopies(fsBlock)
		if err != nil || len(copies) != 0 {
			t.Errorf("BlockCopies = %d copies, %v; want none and no error", len(copies), err)
		}
		if !degradedWith(fs, fmt.Sprintf("block %d", fsBlock)) {
			t.Errorf("no warning names the copy of block %d: %v", fsBlock, fs.Warnings())
		}
	})
	t.Run("StopOnReadError", func(t *testing.T) {
		fs, r := openFailing(t, buildJournalFixture(t, []byte("journalled"), fsBlock), Options{StopOnReadError: true})
		ix, err := fs.BuildJournalIndex()
		if err != nil {
			t.Fatalf("BuildJournalIndex: %v", err)
		}
		r.bad[testJournalFirstBlock+2] = true
		if _, err := ix.BlockCopies(fsBlock); !errors.Is(err, errInjectedRead) {
			t.Errorf("BlockCopies = %v, want the injected read failure", err)
		}
	})
	t.Run("tag past the journal", func(t *testing.T) {
		// The journal inode maps only the superblock and the descriptor, so the
		// copy the descriptor's tag names lies past the journal's end.
		img := buildJournalFixture(t, nil, fsBlock)
		writeTestInode(img, testJournalInode, ModeRegular|0o600, 2*testBlockSize, 0,
			classicRoot([]uint32{testJournalFirstBlock, testJournalFirstBlock + 1}, 0, 0, 0))

		fs := openFixture(t, img, Options{})
		if _, err := fs.BuildJournalIndex(); err != nil {
			t.Fatalf("BuildJournalIndex: %v", err)
		}
		if !degradedWith(fs, fmt.Sprintf("block %d", fsBlock)) {
			t.Errorf("no warning names the copy of block %d: %v", fsBlock, fs.Warnings())
		}
		fs = openFixture(t, img, Options{StopOnReadError: true})
		_, err := fs.BuildJournalIndex()
		errorNames(t, err, fmt.Sprintf("block %d", fsBlock))
	})
}

// ---------------------------------------------------------------------------
// EXT-13: the deep report and inodes it cannot read
// ---------------------------------------------------------------------------

func TestReportDeepReportsInodesItCannotRead(t *testing.T) {
	// v0.4.2's deep report left out every inode it could not read and said
	// nothing.
	fs, _ := openFailing(t, buildScanFaultFixture(t), Options{}, faultTableBlock)
	if _, err := fs.ReportDeep("t"); err != nil {
		t.Fatalf("ReportDeep: %v", err)
	}
	if !degradedWith(fs, fmt.Sprintf("%d inodes", faultInodes), fmt.Sprintf("inode %d", faultFirstInode)) {
		t.Errorf("no warning names the inodes left out: %v", fs.Warnings())
	}

	fs, _ = openFailing(t, buildScanFaultFixture(t), Options{StopOnReadError: true}, faultTableBlock)
	_, err := fs.ReportDeep("t")
	errorNames(t, err, fmt.Sprintf("inode %d", faultFirstInode))
	if !errors.Is(err, errInjectedRead) {
		t.Errorf("error = %v, want the injected read failure", err)
	}
}

func TestNeverWrittenInodeSlotsAreNotFaults(t *testing.T) {
	// A group descriptor marks the tail of its inode table never written
	// (bg_itable_unused, or all of it under INODE_UNINIT). The kernel never
	// reads those slots and their checksums were never set, so a checksum that
	// fails there leaves out nothing the filesystem holds. The real image keeps
	// 177 such slots; a pass that reads them must not count them as faults, or
	// VerifyChecksums and Strict fail a healthy volume.
	baseline := openCsumImage(t, loadCsumImage(t), Options{})
	want, err := baseline.ReportDeep("t")
	if err != nil {
		t.Fatalf("ReportDeep: %v", err)
	}
	wantDeleted, err := baseline.DeletedEntriesWithOptions(DeletedScanOptions{IncludeUninit: true})
	if err != nil {
		t.Fatalf("DeletedEntriesWithOptions: %v", err)
	}

	for name, opts := range map[string]Options{
		"VerifyChecksums": {VerifyChecksums: true},
		"StopOnReadError": {VerifyChecksums: true, StopOnReadError: true},
		"Strict":          {Strict: true},
	} {
		t.Run(name, func(t *testing.T) {
			fs := openCsumImage(t, loadCsumImage(t), opts)
			got, err := fs.ReportDeep("t")
			if err != nil {
				t.Fatalf("ReportDeep: %v", err)
			}
			if len(got.Files) != len(want.Files) {
				t.Errorf("ReportDeep: %d files, want the %d a default open reports", len(got.Files), len(want.Files))
			}
			deleted, err := fs.DeletedEntriesWithOptions(DeletedScanOptions{IncludeUninit: true})
			if err != nil {
				t.Fatalf("DeletedEntriesWithOptions(IncludeUninit): %v", err)
			}
			if len(deleted) != len(wantDeleted) {
				t.Errorf("DeletedEntriesWithOptions(IncludeUninit): %d entries, want %d", len(deleted), len(wantDeleted))
			}
			if w := degradedWarnings(fs); len(w) != 0 {
				t.Errorf("a healthy volume drew warnings: %v", w)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// EXT-14: a listing with metadata and an inode it cannot read
// ---------------------------------------------------------------------------

func TestListingWithMetadataReportsUnreadableInode(t *testing.T) {
	// v0.4.2 handed back /lostdir's entry without its inode's metadata and said
	// nothing, so it read as an empty regular file.
	calls := map[string]func(fs *FS) ([]DirEntry, error){
		"ListDirEx": func(fs *FS) ([]DirEntry, error) {
			return fs.ListDirEx(RootInode, DirOptions{WithInodeMetadata: true})
		},
		"File.ReadDir": func(fs *FS) ([]DirEntry, error) {
			root, err := fs.OpenPath("/")
			if err != nil {
				return nil, err
			}
			return root.ReadDir()
		},
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			fs := openFixture(t, buildUnreadableInodeFixture(t), Options{})
			entries, err := call(fs)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if !slices.Contains(entryNames(entries), "lostdir") {
				t.Errorf("entries = %q, want lostdir still listed", entryNames(entries))
			}
			if !degradedWith(fs, "lostdir", fmt.Sprint(unreadableInode)) {
				t.Errorf("no warning names lostdir: %v", fs.Warnings())
			}

			fs = openFixture(t, buildUnreadableInodeFixture(t), Options{StopOnReadError: true})
			_, err = call(fs)
			errorNames(t, err, "lostdir")
			if !errors.Is(err, ErrInvalidInode) {
				t.Errorf("error = %v, want one wrapping ErrInvalidInode", err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// EXT-15: directory slack checked against a partial listing
// ---------------------------------------------------------------------------

// buildSlackFaultFixture is /sdir: its first block holds a.txt, whose record
// still carries the removed y.txt in its slack, and its second block opens
// with a zero record length, so the live listing stops at the end of the first.
func buildSlackFaultFixture(t testing.TB) []byte {
	t.Helper()
	return buildSubdirFixture(t, "sdir", []uint32{skipDirBlockA, skipDirBlockB}, func(img []byte) {
		block := dirHead(skipDir, RootInode)
		live := dirent(skipA, uint16(testBlockSize-len(block)), FileTypeRegular, "a.txt")
		copy(live[16:], dirent(skipHidden, 20, FileTypeRegular, "y.txt"))
		writeTestBlock(img, skipDirBlockA, append(block, live...))
		writeTestBlock(img, skipDirBlockB, zeroLengthRecord(skipZ, "z.txt"))
	})
}

func TestScanDirSlackReportsUncheckedRecords(t *testing.T) {
	// Recovered records are checked against the live ones to mark copies of a
	// live entry. v0.4.2 checked against whatever live records parsed and said
	// nothing when that was not all of them, so a copy of a live entry past the
	// damage read as a deletion.
	fs := openFixture(t, buildSlackFaultFixture(t), Options{})
	slack, err := fs.ScanDirSlack(skipDir)
	if err != nil {
		t.Fatalf("ScanDirSlack: %v", err)
	}
	if len(slack) == 0 {
		t.Fatal("no slack recovered; the fixture is meant to hold y.txt")
	}
	if !degradedWith(fs, fmt.Sprintf("directory inode %d", skipDir), "ShadowsLive") {
		t.Errorf("no warning says the check was partial: %v", fs.Warnings())
	}

	fs = openFixture(t, buildSlackFaultFixture(t), Options{StopOnReadError: true})
	_, err = fs.ScanDirSlack(skipDir)
	errorNames(t, err, fmt.Sprintf("directory inode %d", skipDir))
}

// ---------------------------------------------------------------------------
// EXT-16: an allocation bit past the end of the bitmap
// ---------------------------------------------------------------------------

func TestAllocationPastBitmapEndIsAnError(t *testing.T) {
	// A bitmap is one block, so a superblock claiming more than 8 x BlockSize
	// inodes or blocks per group asks about bits no bitmap holds. The kernel
	// refuses such a superblock; libext opens it, and v0.4.2 answered "free"
	// for those bits.
	const perGroup = 2 * testBlockSize * bitsPerByte
	fs := &FS{
		sb: Superblock{
			BlockSize:      testBlockSize,
			InodesCount:    perGroup,
			InodesPerGroup: perGroup,
			BlocksCount:    perGroup + 1,
			BlocksPerGroup: perGroup,
			FirstDataBlock: 1,
		},
		groups:      []GroupDescriptor{{}},
		inodeBitmap: map[uint32][]byte{0: make([]byte, testBlockSize)},
		blockBitmap: map[uint32][]byte{0: make([]byte, testBlockSize)},
	}
	held := uint32(testBlockSize * bitsPerByte) // the last bit the bitmap holds, as an inode number

	if _, err := fs.InodeAllocated(held); err != nil {
		t.Errorf("InodeAllocated(%d) = %v, want an answer: the bitmap holds that bit", held, err)
	}
	if _, err := fs.InodeAllocated(held + 1); !errors.Is(err, ErrUnsupportedLayout) {
		t.Errorf("InodeAllocated(%d) = %v, want an error wrapping ErrUnsupportedLayout", held+1, err)
	}
	if _, err := fs.BlockAllocated(uint64(held)); err != nil {
		t.Errorf("BlockAllocated(%d) = %v, want an answer: the bitmap holds that bit", held, err)
	}
	if _, err := fs.BlockAllocated(uint64(held + 1)); !errors.Is(err, ErrUnsupportedLayout) {
		t.Errorf("BlockAllocated(%d) = %v, want an error wrapping ErrUnsupportedLayout", held+1, err)
	}
}

// ---------------------------------------------------------------------------
// EXT-17: journal features when the journal superblock cannot be read
// ---------------------------------------------------------------------------

func TestJournalFeaturesReportUnreadableJournal(t *testing.T) {
	// v0.4.2 left the journal_* keys out when it could not read the journal
	// superblock, and said nothing, so each read as false.
	fs, _ := openFailing(t, buildJournalFixture(t, nil, 100), Options{}, testJournalFirstBlock)
	features := fs.GetJournalFeatures()
	if _, ok := features["journal_revoke"]; ok {
		t.Errorf("journal_revoke present in %v, want it absent: the journal superblock was not read", features)
	}
	if !degradedWith(fs, "journal superblock") {
		t.Errorf("no warning says the journal superblock could not be read: %v", fs.Warnings())
	}
}

// ---------------------------------------------------------------------------
// EXT-18: a size probe that fails
// ---------------------------------------------------------------------------

// statFailingReader has no Size method and a Stat that fails, so the size
// probe has only an error to go on.
type statFailingReader struct{ r *bytes.Reader }

func (s statFailingReader) ReadAt(p []byte, off int64) (int, error) { return s.r.ReadAt(p, off) }
func (statFailingReader) Stat() (iofs.FileInfo, error)              { return nil, errors.New("stat failed") }

func TestOpenReportsFailedSizeProbe(t *testing.T) {
	// v0.4.2 treated a reader whose Stat failed like one with no size at all,
	// and turned bounds checking off without a word.
	fs, err := OpenWithOptions(statFailingReader{bytes.NewReader(buildTestImage(t, defaultSBConfig()))}, Options{})
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	if !degradedWith(fs, "stat failed") {
		t.Errorf("no warning says the size probe failed: %v", fs.Warnings())
	}
}

// ---------------------------------------------------------------------------
// EXT-21: a fast-commit area larger than the journal
// ---------------------------------------------------------------------------

func TestFastCommitAreaLargerThanJournal(t *testing.T) {
	// A journal superblock claiming more fast-commit blocks than the journal
	// holds puts the area nowhere; the kernel refuses such a journal. v0.4.2
	// shrank the claim to the whole journal without a word and parsed the
	// journal's own superblock and descriptors as fast-commit records.
	const claimed = 100
	img := buildJournalFixture(t, nil, 100)
	writeTestBlock(img, testJournalFirstBlock, jbd2Superblock(4, 2, journalIncompatFastCommit))
	binary.BigEndian.PutUint32(img[testJournalFirstBlock*testBlockSize+84:], claimed)

	fs := openFixture(t, img, Options{})
	if _, err := fs.FastCommitOps(); err != nil {
		t.Fatalf("FastCommitOps: %v", err)
	}
	if !degradedWith(fs, "fast commit", fmt.Sprint(claimed)) {
		t.Errorf("no warning says the fast-commit area does not fit: %v", fs.Warnings())
	}

	fs = openFixture(t, img, Options{StopOnReadError: true})
	_, err := fs.FastCommitOps()
	errorNames(t, err, fmt.Sprint(claimed))
	if !errors.Is(err, ErrUnsupportedLayout) {
		t.Errorf("error = %v, want ErrUnsupportedLayout", err)
	}
}

// ---------------------------------------------------------------------------
// ReadInodeState: a free slot whose table entry cannot be read
// ---------------------------------------------------------------------------

func TestReadInodeStateFreeSlotNeedsItsTableEntry(t *testing.T) {
	// The bitmap says free, but only the table can show that nothing still
	// claims the slot. An unreadable entry leaves the answer unknown, not free.
	img := buildInodeStateFixture(t)
	fs, _ := openFailing(t, img, Options{}, fixtureTableBlock(stateNeverUsed))
	if _, state, err := fs.ReadInodeState(stateNeverUsed); state != InodeStateUnreadable || !errors.Is(err, errInjectedRead) {
		t.Errorf("state = %s, %v; want unreadable with the injected read failure", state, err)
	}

	// Past the written part of the table there is nothing to confirm, so the
	// bitmap settles it without a read.
	setItableUnused(img, uint16(defaultSBConfig().inodesPerGroup-(stateNeverUsed-1)))
	fs, _ = openFailing(t, img, Options{}, fixtureTableBlock(stateNeverUsed))
	inode, state, err := fs.ReadInodeState(stateNeverUsed)
	if state != InodeStateFree || err != nil || inode.Number != 0 {
		t.Errorf("state = %s, inode %d, %v; want free, the zero Inode and no error", state, inode.Number, err)
	}
}
