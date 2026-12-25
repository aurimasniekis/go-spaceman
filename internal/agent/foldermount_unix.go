//go:build unix

package agent

import "os"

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
