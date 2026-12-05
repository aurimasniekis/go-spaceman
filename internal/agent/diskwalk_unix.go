//go:build unix

package agent

import (
	"context"
	"errors"
	"time"

	"golang.org/x/sys/unix"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// dstat is what the walk reads of an entry (lstat semantics: a symbolic link is the link itself).
type dstat struct {
	dir      bool
	dev, ino uint64
	nlink    uint64
	blocks   int64
	mnt      uint64 // mount ID (Linux statx), when hasMnt
	hasMnt   bool
}

const dirOpenFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

// diskFrame is a folder on the walk's path: its descriptor (-1 while closed; reopened from its parent and checked
// against dev and ino), attribution and the subfolders it still has to visit.
type diskFrame struct {
	name     string
	dev, ino uint64
	fd       int
	mode     dmode
	fig      *diskFig
	e        *diskEntry
	kids     []diskKid
	next     int
}

// diskWalker is one walk's state. It is used by one goroutine only.
type diskWalker struct {
	ctx      context.Context
	a        *diskAttr
	now      func() time.Time
	start    time.Time
	deadline time.Time
	rate     int
	statDev  func(name string, dev uint64) uint64
	statMnt  func(name string, mnt uint64) uint64

	entries, skippedMounts int64
	// ops counts entries and folder reopens: the budget, the rate cap and cancellation are checked every diskCheckEvery ops.
	ops              int64
	stopped, failed  bool
	pendingKids      int
	links            map[[2]uint64]struct{}
	rootDev, rootMnt uint64
	rootHasMnt       bool
	errs             map[string]int
	buf              []byte
	names            []string
}

// walkDisk walks the data directory once (see diskusage.go). It returns when the walk ends, the budget runs out or ctx
// ends; it never returns an error: what it could not measure is marked incomplete.
func walkDisk(ctx context.Context, in diskInput) diskResult {
	now := in.now
	if now == nil {
		now = time.Now
	}
	w := &diskWalker{ctx: ctx, a: newDiskAttr(in), now: now, rate: in.rate, statDev: in.statDev, statMnt: in.statMnt,
		links: map[[2]uint64]struct{}{}, errs: map[string]int{}, buf: make([]byte, 32<<10)}
	w.start = now()
	w.deadline = w.start.Add(in.budget)
	if in.started != nil {
		in.started()
	}
	w.walk()
	for c := range w.a.node {
		w.a.node[c].incomplete = w.a.node[c].incomplete || w.failed
	}
	for c := range w.a.wild {
		w.a.wild[c].incomplete = w.a.wild[c].incomplete || w.failed
	}
	return diskResult{attr: w.a, entries: w.entries, skippedMounts: w.skippedMounts, complete: !w.stopped && !w.failed,
		elapsed: now().Sub(w.start), errs: w.errs}
}

func (w *diskWalker) walk() {
	fd, err := diskOpenat(unix.AT_FDCWD, w.a.in.root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	if err != nil {
		w.note("root", err)
		w.failed = true
		return
	}
	st, err := fstatFd(fd)
	if err != nil {
		_ = unix.Close(fd)
		w.note("root", err)
		w.failed = true
		return
	}
	w.rootDev, w.rootMnt, w.rootHasMnt = st.dev, st.mnt, st.hasMnt
	w.entries++
	root := &diskFrame{fd: fd, mode: mRoot, fig: &w.a.node[nodeOther], dev: st.dev, ino: st.ino}
	// The path of the walk is kept as frames, one per level of depth: memory grows with the depth of the tree (a few
	// hundred bytes a level; the 10,000-level test covers it), not with a path length, and the depth is not bounded.
	stack := []*diskFrame{root}
	defer func() {
		for _, f := range stack {
			if f.fd >= 0 {
				_ = unix.Close(f.fd)
			}
		}
	}()
	// While the data directory is being listed, every figure could still grow.
	w.a.reach(mRoot, root.fig, nil, func(f *diskFig) { f.pending++ })
	if !w.readDir(root) {
		if !w.stopped {
			w.failed = true // the data directory could not be listed: nothing is known
		}
		return
	}
	w.a.reach(mRoot, root.fig, nil, func(f *diskFig) { f.pending-- })
	sortKids(root.mode, root.kids)
	for len(stack) > 0 && !w.stopped {
		top := stack[len(stack)-1]
		if top.next == len(top.kids) {
			if top.fd >= 0 {
				_ = unix.Close(top.fd)
				top.fd = -1
			}
			top.kids = nil
			stack = stack[:len(stack)-1]
			continue
		}
		k := top.kids[top.next]
		top.kids[top.next] = diskKid{} // the name and pointers can go
		top.next++
		w.pendingKids--
		var ok bool
		if stack, ok = w.ensureOpen(stack); !ok {
			if w.stopped {
				w.a.reach(k.mode, k.fig, k.e, func(f *diskFig) { f.incomplete = true })
				return
			}
			w.lost(k, errChanged)
			continue
		}
		child, err := w.open(top.fd, k)
		if err != nil {
			w.lost(k, err)
			continue
		}
		read := w.readDir(child)
		if w.stopped {
			_ = unix.Close(child.fd) // k's figures stay pending: incomplete
			return
		}
		w.release(k)
		if !read || len(child.kids) == 0 {
			_ = unix.Close(child.fd)
			continue
		}
		sortKids(child.mode, child.kids)
		stack = append(stack, child)
		if i := len(stack) - 1 - diskOpenWindow; i >= 1 && stack[i].fd >= 0 {
			_ = unix.Close(stack[i].fd)
			stack[i].fd = -1
		}
	}
}

var errChanged = errors.New("the folder changed during the walk")

// open opens a subfolder from its parent's descriptor without following a symbolic link and checks it is the folder the
// parent listed (same device and inode, same mount): anything else means the tree changed under the walk.
func (w *diskWalker) open(parent int, k diskKid) (*diskFrame, error) {
	if w.a.in.beforeOpen != nil {
		w.a.in.beforeOpen(k.name)
	}
	fd, err := diskOpenat(parent, k.name, dirOpenFlags)
	if err != nil {
		return nil, err
	}
	st, err := fstatFd(fd)
	if err == nil && (st.dev != k.dev || st.ino != k.ino || !st.dir || w.otherMount(k.name, st)) {
		err = errChanged
	}
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &diskFrame{name: k.name, dev: k.dev, ino: k.ino, fd: fd, mode: k.mode, fig: k.fig, e: k.e}, nil
}

func (w *diskWalker) otherMount(name string, st dstat) bool {
	if w.statMnt != nil && st.hasMnt {
		st.mnt = w.statMnt(name, st.mnt)
	}
	return st.hasMnt && w.rootHasMnt && st.mnt != w.rootMnt
}

// ensureOpen makes the top frame's descriptor usable, opening closed frames again from the nearest open ancestor (the
// data directory always is). A frame that cannot be opened again, or is not the folder it was, is dropped with
// everything below it, and their unvisited subfolders are marked incomplete; it then returns false.
func (w *diskWalker) ensureOpen(stack []*diskFrame) ([]*diskFrame, bool) {
	top := len(stack) - 1
	if stack[top].fd >= 0 {
		return stack, true
	}
	i := top - 1
	for stack[i].fd < 0 {
		i--
	}
	for j := i + 1; j <= top; j++ {
		f := stack[j]
		if w.op() {
			return stack, false // stopped: what is left stays pending
		}
		fd, err := diskOpenat(stack[j-1].fd, f.name, dirOpenFlags)
		if err == nil {
			st, serr := fstatFd(fd)
			if serr != nil || st.dev != f.dev || st.ino != f.ino || w.otherMount(f.name, st) {
				_ = unix.Close(fd)
				err = errChanged
			}
		}
		if err != nil {
			for _, d := range stack[j:] {
				if d.fd >= 0 {
					_ = unix.Close(d.fd)
					d.fd = -1
				}
				for _, k := range d.kids[d.next:] {
					w.pendingKids--
					w.lost(k, err)
				}
				d.kids = nil
			}
			return stack[:j], false
		}
		f.fd = fd
		if p := j - 1; p >= 1 && p < len(stack)-diskOpenWindow {
			_ = unix.Close(stack[p].fd)
			stack[p].fd = -1
		}
	}
	return stack, true
}

// lost marks everything a subfolder could add to as incomplete and releases it.
func (w *diskWalker) lost(k diskKid, err error) {
	w.a.reach(k.mode, k.fig, k.e, func(f *diskFig) { f.incomplete = true })
	w.release(k)
	w.note(w.catName(k.mode, k.fig, k.e), err)
}

func (w *diskWalker) release(k diskKid) {
	w.a.reach(k.mode, k.fig, k.e, func(f *diskFig) { f.pending-- })
}

// readDir lists a folder, counts its files and queues its subfolders. False when the listing failed (the folder's
// figures are then incomplete) or the walk stopped.
func (w *diskWalker) readDir(f *diskFrame) bool {
	for {
		n, err := unix.ReadDirent(f.fd, w.buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			w.a.reach(f.mode, f.fig, f.e, func(g *diskFig) { g.incomplete = true })
			for _, k := range f.kids {
				w.pendingKids--
				w.lost(k, err)
			}
			f.kids = nil
			w.note(w.catName(f.mode, f.fig, f.e), err)
			return false
		}
		if n <= 0 {
			return true
		}
		_, _, w.names = unix.ParseDirent(w.buf[:n], -1, w.names[:0])
		for _, name := range w.names {
			if w.tick() {
				return false
			}
			w.entry(f, name)
		}
	}
}

// entry counts one directory entry and queues it when it is a folder to walk.
func (w *diskWalker) entry(f *diskFrame, name string) {
	st, err := lstatAt(f.fd, name)
	if err != nil {
		// Vanished between the listing and the stat, or unreadable (a folder that can be listed but not searched): it
		// may have been a file or a folder, so every figure either could have fed is incomplete.
		_, fig, e := w.a.classify(f.mode, f.fig, f.e, name, false)
		fig.incomplete = true
		dm, dfig, de := w.a.classify(f.mode, f.fig, f.e, name, true)
		w.a.reach(dm, dfig, de, func(g *diskFig) { g.incomplete = true })
		if f.mode == mSpaces {
			// An unknown space folder has no Claude Code key: a scratch folder of it in tmp/ would go to the node's tmp.
			w.a.wild[catRuns].incomplete, w.a.node[nodeTmp].incomplete = true, true
		}
		w.note(w.catName(mPlain, fig, e), err)
		return
	}
	dev := st.dev
	if w.statDev != nil {
		dev = w.statDev(name, dev)
	}
	if dev != w.rootDev || w.otherMount(name, st) {
		w.skippedMounts++ // another file system or mount: not this disk's, and never crossed
		return
	}
	if !st.dir {
		_, fig, _ := w.a.classify(f.mode, f.fig, f.e, name, false)
		if st.nlink > 1 {
			key := [2]uint64{st.dev, st.ino}
			if _, seen := w.links[key]; seen {
				return // counted where it was first reached
			}
			if len(w.links) >= diskMaxLinks {
				fig.incomplete = true // could be a second link of a file counted elsewhere
			} else {
				w.links[key] = struct{}{}
			}
		}
		fig.add(st.blocks)
		return
	}
	mode, fig, e := w.a.classify(f.mode, f.fig, f.e, name, true)
	fig.add(st.blocks)
	if w.pendingKids >= diskMaxPending {
		w.a.reach(mode, fig, e, func(g *diskFig) { g.incomplete = true })
		w.note(w.catName(mode, fig, e), errTooMany)
		return
	}
	w.pendingKids++
	w.a.reach(mode, fig, e, func(g *diskFig) { g.pending++ })
	f.kids = append(f.kids, diskKid{name: name, dev: st.dev, ino: st.ino, mode: mode, fig: fig, e: e})
}

var errTooMany = errors.New("too many folders waiting")

// tick counts an entry and, every diskCheckEvery entries, checks the cancellation and the budget and keeps the entry
// rate under the cap. True when the walk must stop.
func (w *diskWalker) tick() bool {
	w.entries++
	return w.op()
}

// op counts one operation (an entry read, or a folder opened again) and does tick's checks every diskCheckEvery of them.
func (w *diskWalker) op() bool {
	w.ops++
	if w.ops%diskCheckEvery != 0 {
		return false
	}
	if w.ctx.Err() != nil || !w.now().Before(w.deadline) {
		w.stopped = true
		return true
	}
	if w.rate > 0 {
		want := time.Duration(float64(w.ops) / float64(w.rate) * float64(time.Second))
		if ahead := want - w.now().Sub(w.start); ahead > 0 {
			t := time.NewTimer(min(ahead, w.deadline.Sub(w.now())))
			select {
			case <-w.ctx.Done():
			case <-t.C:
			}
			t.Stop()
			if w.ctx.Err() != nil || !w.now().Before(w.deadline) {
				w.stopped = true
				return true
			}
		}
	}
	return false
}

// note counts an error by category and class; no path is kept.
func (w *diskWalker) note(cat string, err error) {
	w.errs[cat+"/"+errClass(err)]++
}

func errClass(err error) string {
	switch {
	case errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		return "permission"
	case errors.Is(err, unix.ENOENT):
		return "vanished"
	case errors.Is(err, errChanged), errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		return "changed"
	case errors.Is(err, unix.EMFILE), errors.Is(err, unix.ENFILE):
		return "descriptors"
	case errors.Is(err, errTooMany):
		return "too_many"
	}
	return "other"
}

// catName names a figure's category for the error counts (bounded: the category names).
func (w *diskWalker) catName(_ dmode, fig *diskFig, e *diskEntry) string {
	for c := range w.a.node {
		if fig == &w.a.node[c] {
			return proto.DiskNodeCategories[c]
		}
	}
	if e != nil {
		for c := range e.cats {
			if fig == &e.cats[c] {
				return proto.DiskSpaceCategories[c]
			}
		}
	}
	return "unknown"
}

func diskOpenat(dirfd int, name string, flags int) (int, error) {
	for {
		fd, err := unix.Openat(dirfd, name, flags, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return fd, err
	}
}
