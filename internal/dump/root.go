package dump

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"syscall"

	"github.com/cplieger/go/filesafe"
)

// openRoot is os.OpenRoot; a test swaps the folder in between OpenDumpDir's
// check and its open through it.
var openRoot = os.OpenRoot

// CreateDumpDir creates dir, the DUMP_DIR folder, with mode 0700 when nothing
// is at that path, then opens it (OpenDumpDir), so a symbolic link there,
// dangling or not, is refused as a link and never created through.
func CreateDumpDir(dir string) (*os.Root, error) {
	if _, err := os.Lstat(filepath.Clean(dir)); errors.Is(err, fs.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, err
		}
	}
	return OpenDumpDir(dir)
}

// OpenDumpDir opens dir, the DUMP_DIR folder, as a root for the reads, writes
// and removals the caller runs through it. It refuses a symbolic link or a
// non-folder at dir, and a folder put in its place between the check and the
// open, with errors that match filesafe.ErrSymlinkTarget,
// filesafe.ErrNotDirectory and filesafe.ErrRaced. The folders above dir are
// the operator's mount path and are followed. A missing dir is
// fs.ErrNotExist; the caller closes the root.
func OpenDumpDir(dir string) (*os.Root, error) {
	dir = filepath.Clean(dir)
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return nil, fmt.Errorf("DUMP_DIR: %w", filesafe.ErrSymlinkTarget)
	case !info.IsDir():
		return nil, fmt.Errorf("DUMP_DIR: %w", filesafe.ErrNotDirectory)
	}
	root, err := openRoot(dir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err == nil && !os.SameFile(info, opened) {
		err = fmt.Errorf("DUMP_DIR: %w", filesafe.ErrRaced)
	}
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return root, nil
}

// serverDirLeaf is the last element of the name openServerDir gives
// filesafe.OpenParentInRoot, which opens the folder holding that element and
// never the element itself.
const serverDirLeaf = "dump"

// openServerDir opens the server folder named server in root as its own
// root. It refuses a symbolic link or a non-folder there, and a folder swapped
// in during the open, so a cycle lists, writes and prunes one folder.
func openServerDir(root *os.Root, server string) (*os.Root, error) {
	dir, _, err := filesafe.OpenParentInRoot(root, path.Join(server, serverDirLeaf))
	return dir, err
}

// ensureServerDir makes the server folder named server in root, with mode
// 0700 when it is new, and opens it (openServerDir). A new folder's entry is
// synced into root, so a power loss cannot drop the folder of a dump already
// committed. A folder it finds is used as it is, whoever owns it and whoever
// else can reach it: DUMP_DIR is the operator's backup folder, so its access
// is theirs to set.
func ensureServerDir(root *os.Root, server string) (*os.Root, error) {
	switch err := root.Mkdir(server, 0o700); {
	case err == nil:
		if _, serr := filesafe.SyncDirInRoot(root, "."); serr != nil {
			return nil, serr
		}
	case !errors.Is(err, fs.ErrExist):
		return nil, err
	}
	return openServerDir(root, server)
}

// containerUID is the effective uid pg-autodump runs as.
var containerUID = uint32(os.Geteuid())

// fileOwner is the uid that owns info's file, false when the platform keeps
// none.
func fileOwner(info fs.FileInfo) (uint32, bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Uid, true
}

// ownedBy reports whether e is a regular file uid owns. Names in DUMP_DIR are
// untrusted: another user's file under one of pg-autodump's names is never
// counted or removed.
func ownedBy(e fs.DirEntry, uid uint32) bool {
	if !e.Type().IsRegular() {
		return false
	}
	info, err := e.Info()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	owner, ok := fileOwner(info)
	return ok && owner == uid
}
