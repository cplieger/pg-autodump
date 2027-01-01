package dump

import (
	"context"
	"errors"
	"io/fs"
	"syscall"

	"github.com/cplieger/go/core/filesafe"
)

// FSFailure names the class of a filesystem error under DUMP_DIR as a fixed
// phrase. An os or filesafe error's own text quotes the path, and so the
// DUMP_DIR value, which a log line or /healthz must not carry.
// Callers pass a non-nil err.
func FSFailure(err error) string {
	switch {
	case errors.Is(err, filesafe.ErrNotOwned):
		return "another user owns it"
	case errors.Is(err, filesafe.ErrSymlinkTarget):
		return "it is a symbolic link"
	case errors.Is(err, filesafe.ErrRaced):
		return "it changed while it was opened"
	case errors.Is(err, filesafe.ErrNotRegular), errors.Is(err, syscall.EISDIR), errors.Is(err, syscall.ENOTEMPTY):
		return "a folder or special file is in the way"
	case errors.Is(err, syscall.EEXIST):
		return "something already holds the name"
	case errors.Is(err, filesafe.ErrNotDirectory), errors.Is(err, syscall.ENOTDIR):
		return "a part of the path is not a folder"
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		return "it does not exist"
	case errors.Is(err, syscall.ENOSPC), errors.Is(err, syscall.EDQUOT):
		return "the filesystem is full"
	case errors.Is(err, syscall.EROFS):
		return "the filesystem is read-only"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "the time allowed ran out"
	default:
		return "a filesystem error"
	}
}
