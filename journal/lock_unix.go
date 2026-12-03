//go:build unix

package journal

import (
	"os"
	"syscall"
)

// lock takes an exclusive advisory lock, released when the file is closed
// or the process dies. Two processes resuming one run would each repeat the
// other's work.
func lock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}
