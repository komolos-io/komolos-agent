package workspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
)

// How long Update waits for another writer, and when a lock left by a run
// that died is taken over. A save holds the lock for milliseconds.
var (
	LockWait   = 10 * time.Second
	StaleAfter = 30 * time.Second
)

// inProcess keeps the jobs of one run from contending for the lock file.
var inProcess sync.Mutex

// LockPath is the lock file next to komolos.yaml.
func LockPath(dir string) string { return Path(dir) + ".lock" }

// Lock takes the move's lock: dir/komolos.yaml.lock, created only if it does
// not exist (O_EXCL), so of two terminals saving at once one waits for the
// other. It holds the process and host that took it, for the engineer who
// finds it. A lock older than StaleAfter was left by a run that died, and is
// taken over.
func Lock(dir string) (unlock func(), err error) {
	inProcess.Lock()
	path := LockPath(dir)
	deadline := time.Now().Add(LockWait)
	for wait := 5 * time.Millisecond; ; wait = min(wait*2, 200*time.Millisecond) {
		var f *os.File
		err := patiently(func() (err error) {
			f, err = os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
			return err
		})
		if err == nil {
			host, _ := os.Hostname()
			fmt.Fprintf(f, "komolos-agent pid %d on %s since %s\n", os.Getpid(), host, time.Now().UTC().Format(time.RFC3339))
			f.Close()
			return func() {
				_ = patiently(func() error { return os.Remove(path) })
				inProcess.Unlock()
			}, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			inProcess.Unlock()
			return nil, err
		}
		if st, err := os.Stat(path); err == nil && time.Since(st.ModTime()) > StaleAfter {
			// Move it aside first, so only one waiter takes it over.
			aside := fmt.Sprintf("%s.stale-%d", path, os.Getpid())
			if os.Rename(path, aside) == nil {
				os.Remove(aside)
			}
			continue
		}
		if time.Now().After(deadline) {
			inProcess.Unlock()
			holder, _ := os.ReadFile(path)
			return nil, fmt.Errorf("%s is held by another run (%s); try again, or delete the lock file if that run is gone",
				path, strings.TrimSpace(string(holder)))
		}
		time.Sleep(wait)
	}
}

// busyFor is how long patiently keeps trying.
const busyFor = 3 * time.Second

// patiently runs one file operation, and on Windows tries again for a moment
// when it is refused because another process has the file open or is just
// deleting it. Windows reports both as if the file were not allowed, so a
// folder that really can't be written to fails too, after busyFor.
func patiently(op func() error) error {
	deadline := time.Now().Add(busyFor)
	for {
		err := op()
		if !busy(err) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func busy(err error) bool {
	const sharingViolation, lockViolation = syscall.Errno(32), syscall.Errno(33)
	return err != nil && runtime.GOOS == "windows" &&
		(errors.Is(err, fs.ErrPermission) || errors.Is(err, sharingViolation) || errors.Is(err, lockViolation))
}
