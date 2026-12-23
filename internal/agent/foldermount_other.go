//go:build !unix

package agent

import "os"

// folderMount cannot tell mounts apart on this system.
func folderMount(*os.Root) (dev, mnt uint64, err error) { return 0, 0, nil }
