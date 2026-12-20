package discover

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"sync/atomic"
	"syscall"
	"time"

	"gogetjob/internal/source"
)

// pollLock is the file that poll.sh locks (flock) while a poll runs, see
// docs/deploy.md. All workers of a run share one.
type pollLock struct {
	path      string
	wait      time.Duration // look again after this time
	isWaiting atomic.Bool   // so that the log says it once, not once per worker
}

var _ source.RequestGate = (*pollLock)(nil)

// check returns an error when the lock cannot be read, before any request. A
// missing file is only logged: the first poll makes it.
func (l *pollLock) check() error {
	if _, err := l.isHeld(); err != nil {
		return err
	}
	if _, err := os.Stat(l.path); errors.Is(err, fs.ErrNotExist) {
		log.Printf("discover: no file %s: no poll has run here yet, or discover.poll_lock names the wrong file", l.path)
	}
	return nil
}

// WaitUntilOpen returns when no poll runs. A lock that cannot be read counts
// as held: better late than during a poll.
func (l *pollLock) WaitUntilOpen(ctx context.Context) error {
	for {
		isHeld, err := l.isHeld()
		switch {
		case err != nil:
			log.Printf("discover: cannot tell whether a poll is running, next try in %s: %v", l.wait, err)
		case !isHeld:
			if l.isWaiting.Swap(false) {
				log.Print("discover: the poll is over, going on")
			}
			return nil
		case !l.isWaiting.Swap(true):
			log.Print("discover: a poll is running, waiting for its end")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(l.wait):
		}
	}
}

// isHeld reports whether a poll holds the lock. It takes the lock without
// waiting and gives it back at once. LOCK_SH (shared): two workers may look at
// the same time, but not while flock(1) has its exclusive lock.
func (l *pollLock) isHeld() (bool, error) {
	file, err := os.Open(l.path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("poll lock: %w", err)
	}
	defer file.Close()

	err = syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("poll lock %s: %w", l.path, err)
	}
	// Not only by Close: a child process that starts in this moment (the
	// Workday Python) has a copy of the file until it runs.
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		return false, fmt.Errorf("poll lock %s: give back: %w", l.path, err)
	}
	return false, nil
}
