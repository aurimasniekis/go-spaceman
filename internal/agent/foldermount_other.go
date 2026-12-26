//go:build !unix

package agent

import (
	"errors"
	"os"
)

// renameEntry is not supported on this system, so no instance folder is reduced.
func renameEntry(*os.Root, string, *os.Root, string) error { return errors.ErrUnsupported }

// folderMount cannot tell mounts apart on this system.
func folderMount(*os.Root) (dev, mnt uint64, err error) { return 0, 0, nil }
