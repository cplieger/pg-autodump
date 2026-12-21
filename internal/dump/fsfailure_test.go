package dump

import (
	"fmt"
	"syscall"
	"testing"
)

// A rename onto a folder fails with EISDIR when the folder is empty and with
// EEXIST or ENOTEMPTY when it is not; each names the folder in the way.
func TestFSFailureNamesAFolderInTheWay(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EISDIR, syscall.ENOTEMPTY, syscall.EEXIST} {
		if got := FSFailure(fmt.Errorf("rename: %w", errno)); got != "a folder or special file is in the way" {
			t.Errorf("FSFailure(%v) = %q, want the folder in the way", errno, got)
		}
	}
}
