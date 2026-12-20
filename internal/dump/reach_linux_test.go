package dump

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/cplieger/pg-autodump/internal/spec"
)

// grantedUID is the uid the access-control entries below grant; no test runs
// as it.
const grantedUID = 4242

// nfs4ACE is one OpenZFS NFSv4 entry as system.nfs4_acl_xdr carries it: type,
// flags, whether who is special, access mask, who.
type nfs4ACE [5]uint32

// inheritedGrantACL is a ZFS dataset's list that passes the owner and a named
// user full access to every file and folder made under it, as an operator's
// backup share does, beside the owning group and everyone with read and
// execute on the dataset alone.
var inheritedGrantACL = []nfs4ACE{
	{0, 0x3, 1, 0x1f01ff, 1},
	{0, 0x3, 0, 0x1f01ff, grantedUID},
	{0, 0x40, 1, 0x1200a9, 2},
	{0, 0, 1, 0x1200a9, 3},
}

// setNFS4ACL replaces path's NFSv4 list with entries, keeping the list's
// flags word, and skips the test on a filesystem that serves no such list.
func setNFS4ACL(t *testing.T, path string, entries []nfs4ACE) {
	t.Helper()
	const attr = "system.nfs4_acl_xdr"
	cur := make([]byte, 64<<10)
	n, err := syscall.Getxattr(path, attr, cur)
	if errors.Is(err, syscall.ENOTSUP) || errors.Is(err, syscall.ENODATA) {
		t.Skipf("the filesystem serves no OpenZFS NFSv4 list (%v)", err)
	}
	if err != nil || n < 8 {
		t.Fatalf("read the NFSv4 list: %d bytes, %v", n, err)
	}
	list := binary.BigEndian.AppendUint32(cur[:4:4], uint32(len(entries)))
	for _, e := range entries {
		for _, word := range e {
			list = binary.BigEndian.AppendUint32(list, word)
		}
	}
	if err := syscall.Setxattr(path, attr, list, 0); err != nil {
		t.Fatalf("write the NFSv4 list: %v", err)
	}
}

// setPOSIXGrant sets attr, a POSIX.1e access or default list, on path to
// grant grantedUID rwx beside an owner-only mode, under an rwx mask, and skips
// the test on a filesystem without POSIX.1e lists.
func setPOSIXGrant(t *testing.T, path, attr string) {
	t.Helper()
	const undefined = 0xffffffff
	list := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range [][3]uint32{{0x01, 7, undefined}, {0x02, 7, grantedUID}, {0x04, 0, undefined}, {0x10, 7, undefined}, {0x20, 0, undefined}} {
		list = binary.LittleEndian.AppendUint16(list, uint16(e[0]))
		list = binary.LittleEndian.AppendUint16(list, uint16(e[1]))
		list = binary.LittleEndian.AppendUint32(list, e[2])
	}
	err := syscall.Setxattr(path, attr, list, 0)
	if errors.Is(err, syscall.ENOTSUP) {
		t.Skipf("the filesystem has no POSIX.1e lists (%v)", err)
	}
	if err != nil {
		t.Fatalf("set %s: %v", attr, err)
	}
}

func requireMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != want {
		t.Errorf("%s mode = %v, want %v", filepath.Base(path), got, want)
	}
}

// On a ZFS dataset whose list passes a named user to everything made under it,
// a server folder from an earlier run carries that grant. The grant is the
// operator's, so the dumps land with owner-only modes, each reach is warned
// about once, and the cycle is healthy. It runs where the test's temp folder
// is on OpenZFS with acltype=nfsv4 (set GOTMPDIR, or TMPDIR when GOTMPDIR is
// unset) and skips elsewhere.
func TestRunDumpsUnderAnInheritedNFS4Grant(t *testing.T) {
	dir := t.TempDir()
	setNFS4ACL(t, dir, inheritedGrantACL)
	if err := os.Mkdir(filepath.Join(dir, "h1_5432"), 0o700); err != nil {
		t.Fatal(err)
	}
	orch, rec, st := reachOrchestrator(t, dir, []spec.DBSpec{
		{Host: "h1", Port: 5432, DBName: "app", User: "u"},
		{Host: "h2", Port: 5432, DBName: "app", User: "u"},
	})

	res := orch.Run(deadlineCtx(t))

	for i, r := range res {
		if r.Reason != ReasonOK {
			t.Errorf("spec[%d] reason = %q, want ok (detail %q)", i, r.Reason, r.Detail)
		}
	}
	if !st.Healthy() {
		t.Error("the cycle dumped every database; want the verdict healthy")
	}
	for _, server := range []string{"h1_5432", "h2_5432"} {
		requireMode(t, filepath.Join(dir, server), 0o700)
		requireMode(t, filepath.Join(dir, server, "app.dump"), 0o600)
	}
	requireReachWarnings(t, rec, dir,
		"h1_5432: directory reachable by named user", "h1_5432/app: file reachable by named user",
		"h2_5432: directory reachable by named user", "h2_5432/app: file reachable by named user")
}

// A POSIX.1e grant on a server folder pg-autodump found is kept and warned
// about. The folder and dump it creates under a default list that grants the
// same user keep that entry, masked by their owner-only modes, so they reach
// no one.
func TestRunKeepsAndReportsAPOSIXGrant(t *testing.T) {
	dir := t.TempDir()
	setPOSIXGrant(t, dir, "system.posix_acl_default")
	found := filepath.Join(dir, "h1_5432")
	if err := os.Mkdir(found, 0o700); err != nil {
		t.Fatal(err)
	}
	setPOSIXGrant(t, found, "system.posix_acl_access")
	orch, rec, st := reachOrchestrator(t, dir, []spec.DBSpec{
		{Host: "h1", Port: 5432, DBName: "app", User: "u"},
		{Host: "h2", Port: 5432, DBName: "app", User: "u"},
	})

	res := orch.Run(deadlineCtx(t))

	for i, r := range res {
		if r.Reason != ReasonOK {
			t.Errorf("spec[%d] reason = %q, want ok (detail %q)", i, r.Reason, r.Detail)
		}
	}
	if !st.Healthy() {
		t.Error("the cycle dumped every database; want the verdict healthy")
	}
	requireMode(t, found, 0o770)
	requireMode(t, filepath.Join(dir, "h2_5432"), 0o700)
	for _, server := range []string{"h1_5432", "h2_5432"} {
		requireMode(t, filepath.Join(dir, server, "app.dump"), 0o600)
	}
	if !slices.Contains(posixNamedUsers(t, filepath.Join(dir, "h2_5432", "app.dump")), grantedUID) {
		t.Error("h2_5432/app.dump lost the entry it inherits; a dump keeps the operator's entries")
	}
	requireReachWarnings(t, rec, dir, "h1_5432: directory reachable by named user")
}

// posixNamedUsers lists the uids path's POSIX.1e access list names.
func posixNamedUsers(t *testing.T, path string) []uint32 {
	t.Helper()
	list := make([]byte, 64<<10)
	n, err := syscall.Getxattr(path, "system.posix_acl_access", list)
	if err != nil {
		t.Fatalf("read the access list of %s: %v", filepath.Base(path), err)
	}
	var uids []uint32
	for e := list[4:n]; len(e) >= 8; e = e[8:] {
		if binary.LittleEndian.Uint16(e) == 0x02 {
			uids = append(uids, binary.LittleEndian.Uint32(e[4:]))
		}
	}
	return uids
}
