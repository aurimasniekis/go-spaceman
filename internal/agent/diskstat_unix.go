//go:build unix && !linux

package agent

import (
	"errors"

	"golang.org/x/sys/unix"
)

func fstatatRetry(dirfd int, name string, flags int) (dstat, error) {
	var st unix.Stat_t
	err := unix.Fstatat(dirfd, name, &st, flags)
	for errors.Is(err, unix.EINTR) {
		err = unix.Fstatat(dirfd, name, &st, flags)
	}
	if err != nil {
		return dstat{}, err
	}
	return dstat{dir: st.Mode&unix.S_IFMT == unix.S_IFDIR, dev: uint64(st.Dev), ino: uint64(st.Ino), nlink: uint64(st.Nlink), //nolint:gosec,unconvert // widths differ by system
		blocks: int64(st.Blocks)}, nil
}

// lstatAt reads an entry of a folder without following a symbolic link.
func lstatAt(dirfd int, name string) (dstat, error) {
	return fstatatRetry(dirfd, name, unix.AT_SYMLINK_NOFOLLOW)
}

// fstatFd reads an open folder.
func fstatFd(fd int) (dstat, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return dstat{}, err
	}
	return dstat{dir: st.Mode&unix.S_IFMT == unix.S_IFDIR, dev: uint64(st.Dev), ino: uint64(st.Ino), nlink: uint64(st.Nlink), //nolint:gosec,unconvert // widths differ by system
		blocks: int64(st.Blocks)}, nil
}

// errNoThreadPriority: only Linux lowers one thread's priority; elsewhere the walk is only rate limited.
var errNoThreadPriority = errors.New("per-thread I/O priority is not supported on this system")

func lowerThreadPriority() error { return errNoThreadPriority }
