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

// OpenDumpDir opens dir, the DUMP_DIR folder, as a root that every read,
// write and removal under it goes through. It refuses a symbolic link or a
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
// 0700 when it is new, and opens it (openServerDir). A folder it finds is
// used as it is, whoever owns it and whoever else can reach it: DUMP_DIR is
// the operator's backup folder, so its access is theirs to set.
func ensureServerDir(root *os.Root, server string) (*os.Root, error) {
	if err := root.Mkdir(server, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	return openServerDir(root, server)
}

// ownFile reports whether e is a regular file the container user owns. Names
// in DUMP_DIR are untrusted: another user's file under one of pg-autodump's
// names is never counted, read as a dump or removed.
func ownFile(e fs.DirEntry) bool {
	if !e.Type().IsRegular() {
		return false
	}
	info, err := e.Info()
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && int64(st.Uid) == int64(os.Geteuid())
}
