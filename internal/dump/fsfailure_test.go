package dump

import (
	"fmt"
	"syscall"
	"testing"
)

func TestFSFailureNamesWhatHoldsTheName(t *testing.T) {
	for errno, want := range map[syscall.Errno]string{
		syscall.EISDIR:    "a folder or special file is in the way",
		syscall.ENOTEMPTY: "a folder or special file is in the way",
		syscall.EEXIST:    "something already holds the name",
	} {
		if got := FSFailure(fmt.Errorf("rename: %w", errno)); got != want {
			t.Errorf("FSFailure(%v) = %q, want %q", errno, got, want)
		}
	}
}
