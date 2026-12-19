package libext

import (
	"encoding/binary"
	"errors"
	"testing"
)

// ReadInodeState answers what ReadInode cannot: whether a slot holds a live
// file. A free slot reads without error, and its bytes may still describe
// whatever lived there last.

const (
	stateOrphanTail = 45 // bit set, no links, no deletion time: the orphan list's last inode
	stateNeverUsed  = 46 // bit clear, slot all zero
	stateDisagree   = 47 // bit clear, yet one link and no deletion time
	stateFreed      = 48 // bit clear, one link but a deletion time
)

// buildInodeStateFixture is the nested fixture with its inode bitmap filled in,
// plus one slot for each case the bitmap alone would answer wrongly.
func buildInodeStateFixture(t testing.TB) []byte {
	t.Helper()
	img := buildNestedDirFixture(t)
	for _, n := range []uint32{RootInode, nestedNotes, nestedGone, nestedSub, nestedDeep, stateOrphanTail} {
		setBitmapBit(img, testInodeBitmapBlock, uint64(n-1))
	}

	writeTestInode(img, stateOrphanTail, ModeRegular|0o644, 0, 0, nil)
	binary.LittleEndian.PutUint16(img[testInodeOffset(stateOrphanTail)+InodeOffLinksCount:], 0)

	writeTestInode(img, stateDisagree, ModeRegular|0o644, 0, 0, nil)

	writeTestInode(img, stateFreed, ModeRegular|0o644, 0, 0, nil)
	binary.LittleEndian.PutUint32(img[testInodeOffset(stateFreed)+InodeOffDtime:], 0x69e58900)
	return img
}

func TestReadInodeState(t *testing.T) {
	fs := openFixture(t, buildInodeStateFixture(t), Options{})

	for _, tc := range []struct {
		name  string
		inode uint32
		want  InodeState
		err   error // what the error must wrap; nil for no error
	}{
		{"linked and allocated", nestedNotes, InodeStateInUse, nil},
		{"no links and a deletion time, bit still set", nestedGone, InodeStateFree, nil},
		// The orphan list keeps the next inode's number in i_dtime, so its last
		// member has neither links nor a deletion time. Both the kernel
		// (ext4_iget) and e2fsck treat an inode with no links as not live.
		{"no links and no deletion time, bit set", stateOrphanTail, InodeStateFree, nil},
		{"never used", stateNeverUsed, InodeStateFree, nil},
		{"bit clear, deletion time set", stateFreed, InodeStateFree, nil},
		{"bit clear but the inode still linked", stateDisagree, InodeStateUnreadable, ErrUnsupportedLayout},
		{"inode zero", 0, InodeStateUnreadable, ErrInvalidInode},
		{"past the inode count", 65, InodeStateUnreadable, ErrInvalidInode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, state, err := fs.ReadInodeState(tc.inode)
			if state != tc.want {
				t.Errorf("state = %s, want %s (err %v)", state, tc.want, err)
			}
			switch {
			case tc.err == nil && err != nil:
				t.Errorf("error = %v, want none", err)
			case tc.err != nil && !errors.Is(err, tc.err):
				t.Errorf("error = %v, want one wrapping %v", err, tc.err)
			}
		})
	}

	// The in-use answer carries the identity a comparison matches on.
	inode, _, err := fs.ReadInodeState(nestedNotes)
	if err != nil || inode.Generation != testGeneration || inode.Number != nestedNotes {
		t.Errorf("in-use inode = %d gen %#x (%v), want %d gen %#x",
			inode.Number, inode.Generation, err, nestedNotes, testGeneration)
	}
}

func TestReadInodeStateIgnoresUnwrittenTable(t *testing.T) {
	// A slot the table never had written holds whatever the disk held before,
	// so a live-looking one there is not a disagreement: the bitmap's "free"
	// stands.
	for _, tc := range []struct {
		name  string
		patch func(img []byte)
	}{
		{"INODE_UNINIT group", func(img []byte) { setGroupFlags(img, GroupInodeUninit) }},
		// 64 inodes per group; leaving the last 64-46 unused puts 47 past the
		// written part of the table.
		{"past bg_itable_unused", func(img []byte) { setItableUnused(img, 64-(stateDisagree-1)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img := buildInodeStateFixture(t)
			tc.patch(img)
			fs := openFixture(t, img, Options{})

			if _, state, err := fs.ReadInodeState(stateDisagree); state != InodeStateFree || err != nil {
				t.Errorf("state = %s, %v; want free", state, err)
			}
		})
	}
}

func TestReadInodeStateUnreadable(t *testing.T) {
	t.Run("bitmap", func(t *testing.T) {
		img := buildInodeStateFixture(t)
		binary.LittleEndian.PutUint32(img[testGroupDescOffset+GdOffInodeBitmapLo:], 0)
		fs := openFixture(t, img, Options{})

		if _, state, err := fs.ReadInodeState(nestedNotes); state != InodeStateUnreadable || err == nil {
			t.Errorf("state = %s, %v; want unreadable with the bitmap's error", state, err)
		}
	})

	t.Run("inode table", func(t *testing.T) {
		// The table moved to the image's last blocks, so inode 40 lies past the end.
		img := buildInodeStateFixture(t)
		binary.LittleEndian.PutUint32(img[testGroupDescOffset+GdOffInodeTableLo:], 1020)
		fs := openFixture(t, img, Options{})

		if _, state, err := fs.ReadInodeState(nestedNotes); state != InodeStateUnreadable || err == nil {
			t.Errorf("allocated slot: state = %s, %v; want unreadable with the read error", state, err)
		}
		// A free bit is not the whole answer: only the table entry can show that
		// nothing still claims the slot, so a free slot it cannot read is
		// unreadable too.
		if _, state, err := fs.ReadInodeState(stateNeverUsed); state != InodeStateUnreadable || err == nil {
			t.Errorf("free slot: state = %s, %v; want unreadable with the read error", state, err)
		}
	})
}

func TestInodeStateString(t *testing.T) {
	for state, want := range map[InodeState]string{
		InodeStateUnreadable: "unreadable",
		InodeStateInUse:      "in-use",
		InodeStateFree:       "free",
	} {
		if got := state.String(); got != want {
			t.Errorf("%d.String() = %q, want %q", state, got, want)
		}
	}
}
