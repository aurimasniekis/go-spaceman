//go:build linux

package agent

import (
	"errors"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// The walk uses statx where the kernel has it, for the mount ID (a bind mount of a folder of the same file system has
// the same device number, but not the same mount); without statx it falls back to fstatat and the device number alone.
var noStatx atomic.Bool

const statxMask = unix.STATX_TYPE | unix.STATX_MODE | unix.STATX_NLINK | unix.STATX_INO | unix.STATX_BLOCKS | unix.STATX_MNT_ID

func fromStatx(x *unix.Statx_t) dstat {
	return dstat{dir: x.Mode&unix.S_IFMT == unix.S_IFDIR, dev: unix.Mkdev(x.Dev_major, x.Dev_minor), ino: x.Ino, nlink: uint64(x.Nlink),
		blocks: int64(min(x.Blocks, uint64(1)<<54)), mnt: x.Mnt_id, hasMnt: x.Mask&unix.STATX_MNT_ID != 0}
}

func fromStat(st *unix.Stat_t) dstat {
	return dstat{dir: st.Mode&unix.S_IFMT == unix.S_IFDIR, dev: st.Dev, ino: st.Ino, nlink: uint64(st.Nlink), blocks: st.Blocks} //nolint:unconvert // Nlink is uint32 on some architectures
}

func statxAt(dirfd int, name string, flags int) (dstat, error) {
	if !noStatx.Load() {
		var x unix.Statx_t
		err := unix.Statx(dirfd, name, flags|unix.AT_STATX_SYNC_AS_STAT, statxMask, &x)
		for errors.Is(err, unix.EINTR) {
			err = unix.Statx(dirfd, name, flags|unix.AT_STATX_SYNC_AS_STAT, statxMask, &x)
		}
		if !errors.Is(err, unix.ENOSYS) {
			if err != nil {
				return dstat{}, err
			}
			return fromStatx(&x), nil
		}
		noStatx.Store(true)
	}
	var st unix.Stat_t
	err := unix.Fstatat(dirfd, name, &st, flags)
	for errors.Is(err, unix.EINTR) {
		err = unix.Fstatat(dirfd, name, &st, flags)
	}
	if err != nil {
		return dstat{}, err
	}
	return fromStat(&st), nil
}

// lstatAt reads an entry of a folder without following a symbolic link or triggering an automount.
func lstatAt(dirfd int, name string) (dstat, error) {
	return statxAt(dirfd, name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT)
}

// fstatFd reads an open folder.
func fstatFd(fd int) (dstat, error) {
	return statxAt(fd, "", unix.AT_EMPTY_PATH)
}

// I/O priority (linux/ioprio.h).
const (
	ioprioWhoProcess = 1
	ioprioClassIdle  = 3
	ioprioClassShift = 13
)

// lowerThreadPriority gives the calling OS thread the idle I/O class and nice 19. Both are per thread on Linux (with
// who set to the thread ID), so the caller must have locked its goroutine to the thread and never unlock it.
func lowerThreadPriority() error {
	tid := unix.Gettid()
	var err error
	if _, _, e := unix.Syscall(unix.SYS_IOPRIO_SET, ioprioWhoProcess, uintptr(tid), ioprioClassIdle<<ioprioClassShift); e != 0 {
		err = e
	}
	if e := unix.Setpriority(unix.PRIO_PROCESS, tid, 19); e != nil {
		err = errors.Join(err, e)
	}
	return err
}
