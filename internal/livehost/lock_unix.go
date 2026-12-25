//go:build unix

package livehost

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

const lockWait = 5 * time.Second

// lockStack keeps two replays from driving the stack of the same configuration
// at once. The kernel drops the lock if the host is killed.
func lockStack(configPath string) (unlock func(), err error) {
	name := fmt.Sprintf("kavach-live-%x.lock", sha256.Sum256([]byte(configPath)))
	f, err := os.OpenFile(filepath.Join(os.TempDir(), name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("locking the stack: %w", err)
	}
	for deadline := time.Now().Add(lockWait); ; time.Sleep(20 * time.Millisecond) {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || time.Now().After(deadline) {
			f.Close()
			return nil, errors.New("another replay is driving this stack; run one at a time (KAVACH_PARALLEL=1 if --bin is a script that starts kavach live host)")
		}
	}
}
