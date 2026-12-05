//go:build linux

package agent

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// BenchmarkDiskWalk measures the walk's entry rate and memory on a tree of SPACEMAN_DISK_BENCH_ENTRIES entries (default
// 1,000,000: 1,000 folders of 999 files in one worktree), unthrottled. It reports entries/s and the heap the walk grew.
//
//	go test ./internal/agent -run '^$' -bench BenchmarkDiskWalk -benchtime 3x
func BenchmarkDiskWalk(b *testing.B) {
	total := 1_000_000
	if v, err := strconv.Atoi(os.Getenv("SPACEMAN_DISK_BENCH_ENTRIES")); err == nil && v > 0 {
		total = v
	}
	root := filepath.Join(b.TempDir(), "data")
	wt := filepath.Join(root, "spaces", "alpha", "worktrees", "big")
	const perDir = 1000
	for d := 0; d*perDir < total; d++ {
		dir := filepath.Join(wt, strconv.Itoa(d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			b.Fatal(err)
		}
		fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			b.Fatal(err)
		}
		for i := 1; i < perDir && d*perDir+i < total; i++ {
			f, err := unix.Openat(fd, strconv.Itoa(i), unix.O_WRONLY|unix.O_CREAT|unix.O_CLOEXEC, 0o644)
			if err != nil {
				b.Fatal(err)
			}
			_ = unix.Close(f)
		}
		_ = unix.Close(fd)
	}
	in := dskInput(root)
	in.budget = time.Hour
	b.ResetTimer()
	var entries int64
	var heap uint64
	for range b.N {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		res := walkDisk(context.Background(), in)
		runtime.ReadMemStats(&after)
		if !res.complete {
			b.Fatalf("incomplete: %v", res.errs)
		}
		entries += res.entries
		heap = max(heap, after.TotalAlloc-before.TotalAlloc)
	}
	b.ReportMetric(float64(entries)/b.Elapsed().Seconds(), "entries/s")
	b.ReportMetric(float64(heap)/(1<<20), "MiB-alloc/walk")
}
