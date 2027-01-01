package dump

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"syscall"

	"github.com/cplieger/go/core/filesafe"
)

// openRoot is os.OpenRoot; a test swaps the folder in between openDumpDir's
// check and its open through it.
var openRoot = os.OpenRoot

// CreateDumpDir creates dir, the DUMP_DIR folder, and any missing folder
// above it, with mode 0700, when nothing is at that path, then opens it
// (openDumpDir). Each new folder's entry is flushed into its parent, so the
// first dumps cannot vanish with it in a power loss. Whatever holds the path
// first, a symbolic link included, is judged by openDumpDir.
func CreateDumpDir(dir string) (*os.Root, error) {
	dir = filepath.Clean(dir)
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := makeDir(dir); err != nil {
			return nil, err
		}
	}
	return openDumpDir(dir)
}

// makeDir creates dir after any missing folder above it, each at 0700, and
// flushes each new entry into its parent. A dir that appeared meanwhile is
// left for openDumpDir to judge.
func makeDir(dir string) error {
	parent := filepath.Dir(dir)
	if parent != dir {
		if _, err := os.Lstat(parent); errors.Is(err, fs.ErrNotExist) {
			if err := makeDir(parent); err != nil {
				return err
			}
		}
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return nil
		}
		return err
	}
	return syncPath(parent)
}

// syncPath flushes the folder at dir, which the operator's mount path may
// reach through a link, to disk.
func syncPath(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	return f.Sync()
}

// openDumpDir opens dir, the DUMP_DIR folder, as a root for the reads, writes
// and removals the caller runs through it. It refuses a symbolic link or a
// non-folder at dir, and a folder put in its place between the check and the
// open, with errors that match filesafe.ErrSymlinkTarget,
// filesafe.ErrNotDirectory and filesafe.ErrRaced. The folders above dir are
// the operator's mount path and are followed. A missing dir is
// fs.ErrNotExist; the caller closes the root.
func openDumpDir(dir string) (*os.Root, error) {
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
	if errors.Is(err, fs.ErrNotExist) { // gone since the Lstat saw it: a swap, not an absence
		return nil, fmt.Errorf("DUMP_DIR: %w", errors.Join(filesafe.ErrRaced, err))
	}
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
// 0700 when it is new, flushes root to disk and opens the folder
// (openServerDir). The flush runs whether this call or another worker made
// the folder, so no dump lands in a folder whose entry a power loss can drop.
// A folder it finds is used as it is, whoever owns it and whoever else can
// reach it: DUMP_DIR is the operator's backup folder, so its access is theirs
// to set.
func ensureServerDir(root *os.Root, server string) (*os.Root, error) {
	if err := root.Mkdir(server, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	if _, err := filesafe.SyncDirInRoot(root, "."); err != nil {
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
