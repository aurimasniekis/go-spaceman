//go:build unix

package hc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// CoreLockFile is the lock file next to the core's state (in CoreOptions.Home). Whoever starts the core holds an exclusive
// flock on it for life: the runner host, or an agent in the embedded runner mode (ADR-0127). So two hosts, or a host and an
// embedded agent, never run cores on one state directory. The kernel drops the lock with its process.
const CoreLockFile = "core-owner.lock"

// Core owners, as recorded in the lock file.
const (
	OwnerRunnerHost = "runner-host"
	OwnerAgent      = "agent"
)

// ErrCoreOwned means another live process owns the core's state directory.
var ErrCoreOwned = errors.New("hc: another process already runs the herdr-core core of this data directory")

// CoreOwner says who holds the core lock. It is for diagnostics: the flock decides, not the content.
type CoreOwner struct {
	Owner   string `json:"owner"`
	PID     int    `json:"pid"`
	Version string `json:"version"`
}

func (o CoreOwner) String() string {
	if o.Owner == "" {
		return "an unknown process"
	}
	return fmt.Sprintf("%s %s (pid %d)", o.Owner, o.Version, o.PID)
}

// CoreLock is the held lock.
type CoreLock struct{ f *os.File }

// coreLockWait is how long LockCore waits for the lock: a check that looks at it (ReadCoreOwner) or a predecessor that is
// just ending holds it for a moment.
const coreLockWait = 2 * time.Second

// LockCore takes the core lock of home for owner, or fails with ErrCoreOwned.
func LockCore(ctx context.Context, home string, owner CoreOwner) (*CoreLock, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, err
	}
	path := filepath.Join(home, CoreLockFile)
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // inside the data directory
	if err != nil {
		return nil, fmt.Errorf("open the core lock: %w", err)
	}
	for deadline := time.Now().Add(coreLockWait); ; {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // fd fits int
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if time.Now().After(deadline) {
			held := readOwner(f)
			_ = f.Close()
			return nil, fmt.Errorf("%w: %s holds %s", ErrCoreOwned, held, path)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	owner.PID = os.Getpid()
	b, err := json.Marshal(owner)
	if err == nil {
		if err = f.Truncate(0); err == nil {
			_, err = f.WriteAt(append(b, '\n'), 0)
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	return &CoreLock{f: f}, nil
}

// Release drops the lock. The file stays: removing it would let two processes lock two different files.
func (l *CoreLock) Release() error { return l.f.Close() }

// ReadCoreOwner says who holds the core lock of home; nil when nobody does.
func ReadCoreOwner(home string) (*CoreOwner, error) {
	f, err := os.Open(filepath.Join(home, CoreLockFile)) //nolint:gosec // inside the data directory
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil //nolint:nilnil // no file: nobody ever held it
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()                                                              // also drops the shared lock
	switch err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); { //nolint:gosec // fd fits int
	case err == nil:
		return nil, nil //nolint:nilnil // free
	case !errors.Is(err, syscall.EWOULDBLOCK):
		return nil, fmt.Errorf("probe the core lock: %w", err)
	}
	o := readOwner(f)
	return &o, nil
}

func readOwner(f *os.File) CoreOwner {
	var o CoreOwner
	b := make([]byte, 1024)
	n, _ := f.ReadAt(b, 0)
	_ = json.Unmarshal(b[:n], &o)
	return o
}
