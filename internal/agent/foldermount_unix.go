//go:build unix

package agent

import (
	"os"

	"golang.org/x/sys/unix"
)

// renameEntry renames one entry of an open folder into another open folder. Names are single path elements, so no
// symbolic link is followed, and a rename never crosses a file system.
func renameEntry(from *os.Root, name string, to *os.Root, as string) error {
	src, err := from.Open(".")
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := to.Open(".")
	if err != nil {
		return err
	}
	defer dst.Close()
	return unix.Renameat(int(src.Fd()), name, int(dst.Fd()), as) //nolint:gosec // a file descriptor fits an int
}

// folderMount identifies the file system and, where the kernel tells (Linux statx), the mount an open folder is on; the
// mount is 0 where it is not known.
func folderMount(dir *os.Root) (dev, mnt uint64, err error) {
	f, err := dir.Open(".")
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	st, err := fstatFd(int(f.Fd())) //nolint:gosec // a file descriptor fits an int
	if err != nil {
		return 0, 0, err
	}
	if st.hasMnt {
		mnt = st.mnt
	}
	return st.dev, mnt, nil
}
