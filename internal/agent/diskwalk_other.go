//go:build !unix

package agent

import (
	"context"
	"errors"
)

var errNoThreadPriority = errors.New("per-thread I/O priority is not supported on this system")

func lowerThreadPriority() error { return errNoThreadPriority }

// walkDisk is not implemented on this system: the report says nothing is known (every figure incomplete).
func walkDisk(_ context.Context, in diskInput) diskResult {
	a := newDiskAttr(in)
	for c := range a.node {
		a.node[c].incomplete = true
	}
	for c := range a.wild {
		a.wild[c].incomplete = true
	}
	return diskResult{attr: a, errs: map[string]int{"root/other": 1}}
}
