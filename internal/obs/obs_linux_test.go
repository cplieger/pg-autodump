package obs

import (
	"encoding/binary"
	"errors"
	"os"
	"syscall"
	"testing"
)

// A DUMP_DIR whose default list grants another user everything made under it
// passes the write probe and is left as found: that grant is the operator's.
// On POSIX.1e the key form passes here too, so this guards the probe's
// verdict, not the change of form.
func TestDirWritableUnderAnInheritedGrant(t *testing.T) {
	dir := t.TempDir()
	const undefined, grantedUID = 0xffffffff, 4242
	list := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range [][3]uint32{{0x01, 7, undefined}, {0x02, 7, grantedUID}, {0x04, 0, undefined}, {0x10, 7, undefined}, {0x20, 0, undefined}} {
		list = binary.LittleEndian.AppendUint16(list, uint16(e[0]))
		list = binary.LittleEndian.AppendUint16(list, uint16(e[1]))
		list = binary.LittleEndian.AppendUint32(list, e[2])
	}
	err := syscall.Setxattr(dir, "system.posix_acl_default", list, 0)
	if errors.Is(err, syscall.ENOTSUP) {
		t.Skipf("the filesystem has no POSIX.1e lists (%v)", err)
	}
	if err != nil {
		t.Fatal(err)
	}

	if err := dirWritable(t.Context(), dir); err != nil {
		t.Fatalf("dirWritable = %v, want nil", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Errorf("DUMP_DIR holds %d entries (err %v), want none", len(entries), err)
	}
}
