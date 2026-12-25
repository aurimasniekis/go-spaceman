package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"math/big"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/obs/fsstat"
	"github.com/aurimasniekis/go-spaceman/internal/obs/metrics"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Disk usage measurement (ADR-0121, plan docs/plans/2026-12-04-space-disk-usage.md §2-§3). One node-wide timer starts a
// scan every interval; the scan walks the data directory once, on one goroutine locked to its OS thread with idle I/O
// and the lowest CPU priority for that thread (Linux), and attributes every file to a space category or a node-level
// category by its path alone. It never opens a file and never follows a symbolic link, counts an inode with several
// links once per scan, stays on the data directory's file system and mount, and uses an explicit stack. A scan that runs
// out of budget, meets an unreadable folder or a folder replaced under it (another inode, a link, a mount) reports what
// it measured, with the affected categories marked incomplete: a figure is complete only when every folder that could add
// to it was read. Like any walk without a snapshot, it does not notice a file moved between two folders during the scan
// (counted twice or not at all).
//
// The latest report is kept in memory only (a lost one is replaced by the next scan): it is sent when the scan ends, on a
// connection that negotiated minor 20, and again after each welcome while it is younger than the interval.

// DiskUsageOptions configure the disk usage measurement (agent configuration disk_usage).
type DiskUsageOptions struct {
	// Interval is the time between the starts of two scans; 0 turns the measurement off (the node then reports it as off).
	Interval time.Duration
	// Budget bounds one scan (0: the interval).
	Budget time.Duration
	// MaxEntriesPerSecond caps the entries read per second (0: no cap).
	MaxEntriesPerSecond int
	// FirstDelay is the wait before the first scan; 0 is 2 minutes plus a random 0-5 minutes (tests shorten it).
	FirstDelay time.Duration
	// Metrics records the scans; nil keeps them on a private registry.
	Metrics *metrics.AgentDisk
}

// diskSendGap is the shortest time between two disk.usage reports on one connection: central drops a report that comes
// within a minute of the last one it accepted from the session (fleet.DiskUsageMinGap), so a scan that ends right after
// the resend that followed a welcome waits out the gap instead. The gap is measured from the end of the write (central
// stamps a report when it reads it), and is 90 s so that a slow write or a clock step never lands a report inside
// central's minute. A variable for tests.
var diskSendGap = 90 * time.Second

// diskCheckEvery is how many entries the walk reads between two looks at the clock (budget, rate, cancellation).
var diskCheckEvery int64 = 1000

// Bounds of one scan's memory: the hard-link set and the folders waiting to be read. Past them the scan goes on, and
// the figures that could be wrong are marked incomplete. Variables for tests.
var (
	diskMaxLinks   = 1_000_000
	diskMaxPending = 1_000_000
)

// diskOpenWindow is how many of the deepest folders on the walk's path keep their descriptor open (with the data
// directory itself); a shallower one is opened again, component by component and checked, when the walk comes back to it.
const diskOpenWindow = 32

// diskState is the agent's disk usage measurement state.
type diskState struct {
	scanning atomic.Bool
	metrics  *metrics.AgentDisk
	// scans counts the scans that ran (tests).
	scans atomic.Int64
	// statDev, when set, replaces an entry's device number (tests simulate a mount point with it).
	statDev func(name string, dev uint64) uint64
	// statMnt, when set, replaces a folder's mount ID where the kernel gives one (tests simulate a bind mount with it).
	statMnt func(name string, mnt uint64) uint64
	// walkStarted, when set, runs on the walk's locked thread before it reads anything (tests).
	walkStarted func()
	// beforeWrite, when set, runs before each report is written, outside the lock (tests hold a write in flight).
	beforeWrite func()

	mu     sync.Mutex
	report *proto.DiskUsageReport
	// sentConn and sentAt are the connection the last report went out on and when; timer is a send waiting for the gap.
	sentConn *websocket.Conn
	sentAt   time.Time
	timer    *time.Timer
	// sending is a write in flight (sentAt is taken when it ends); sendAgain asks for another send once it has.
	sending, sendAgain bool
}

func (a *Agent) diskMetrics() *metrics.AgentDisk {
	a.disk.mu.Lock()
	defer a.disk.mu.Unlock()
	if a.disk.metrics == nil {
		if o := a.o.DiskUsage; o != nil && o.Metrics != nil {
			a.disk.metrics = o.Metrics
		} else {
			a.disk.metrics = metrics.NewAgentDisk(prometheus.NewRegistry())
		}
	}
	return a.disk.metrics
}

// diskLoop is the measurement's one timer (SM-ARCH-004: one per node, not per space). Without options it does nothing;
// with the interval 0 it only keeps an "off" report for the welcomes. A scan is due Interval after the previous one
// started; one that would start while another runs is skipped (runDiskScan).
func (a *Agent) diskLoop(ctx context.Context) {
	o := a.o.DiskUsage
	if o == nil {
		return
	}
	if o.Interval <= 0 {
		now := a.now()
		rep := proto.DiskUsageReport{ScanID: newScanID(), StartedAt: now, FinishedAt: now, Complete: true, Spaces: []proto.DiskSpace{},
			Node: map[string]proto.DiskFigure{}}
		rep.FS = diskFS(a.o.DataDir)
		a.setDiskReport(rep)
		return
	}
	delay := o.FirstDelay
	if delay <= 0 {
		delay = 2*time.Minute + randDuration(5*time.Minute)
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		start := time.Now()
		a.runDiskScan(ctx)
		next := start.Add(o.Interval)
		for !next.After(time.Now()) {
			next = next.Add(o.Interval) // a scan that ran past a due time skips it
		}
		t.Reset(time.Until(next))
	}
}

func randDuration(n time.Duration) time.Duration {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return time.Duration(v.Int64())
}

func newScanID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "dsk_" + hex.EncodeToString(b[:])
}

func diskFS(dir string) proto.DiskFS {
	u, err := fsstat.Stat(dir)
	if err != nil {
		return proto.DiskFS{}
	}
	return proto.DiskFS{TotalBytes: clampDisk(u.Total), FreeBytes: clampDisk(u.Avail)}
}

func clampDisk(v uint64) int64 {
	if v > uint64(proto.DiskMaxValue) {
		return proto.DiskMaxValue
	}
	return int64(v)
}

// runDiskScan runs one scan, unless one is running (it returns false then), keeps its report and sends it.
func (a *Agent) runDiskScan(ctx context.Context) bool {
	if !a.disk.scanning.CompareAndSwap(false, true) {
		return false
	}
	defer a.disk.scanning.Store(false)
	a.disk.scans.Add(1)
	o := a.o.DiskUsage
	in, err := a.diskInputs(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Warn("disk usage scan not started: the journal could not be read", obs.Err(err))
		}
		return true
	}
	in.budget, in.rate = o.Budget, o.MaxEntriesPerSecond
	if in.budget <= 0 || in.budget > o.Interval {
		in.budget = o.Interval
	}
	started := a.now()
	res := a.walkOnLockedThread(ctx, in)
	rep := res.report(started, a.now(), o.Interval)
	rep.FS = diskFS(a.o.DataDir)
	a.diskMetrics().Scan(res.elapsed, res.entries, rep.Complete)
	attrs := []any{slog.Bool("complete", rep.Complete), slog.Int64("entries", rep.Entries), slog.Duration("took", res.elapsed),
		slog.Int64("skipped_mounts", rep.SkippedMounts), slog.Int("spaces", len(rep.Spaces))}
	if res.priorityErr != nil {
		attrs = append(attrs, slog.String("priority", "unchanged"))
	}
	if len(res.errs) > 0 {
		attrs = append(attrs, slog.Any("errors", res.errs)) // category/class counts only, never a path
	}
	a.log.Info("disk usage scan finished", attrs...)
	if ctx.Err() != nil {
		return true // shutdown: nothing is sent
	}
	a.setDiskReport(rep)
	return true
}

// diskInputs reads what attribution needs and the walk must not look up itself: the leased spaces' workdirs and the
// journal's runs.
func (a *Agent) diskInputs(ctx context.Context) (diskInput, error) {
	in := diskInput{root: a.o.DataDir, leases: map[string]string{}, workdirs: map[string]string{}, runs: map[string]string{}}
	if real, err := filepath.EvalSymlinks(a.o.DataDir); err == nil && real != a.o.DataDir {
		in.realRoot = real
	}
	a.mu.Lock()
	for id, l := range a.leases {
		if l.Workdir != "" {
			in.leases[l.Workdir], in.workdirs[id] = id, l.Workdir
		}
	}
	a.mu.Unlock()
	runs, err := a.j.runs(ctx, false)
	if err != nil {
		return in, err
	}
	for _, r := range runs {
		in.runs[r.RunID] = r.SpaceID
	}
	in.statDev, in.statMnt = a.disk.statDev, a.disk.statMnt
	in.started = a.disk.walkStarted
	return in, nil
}

// walkOnLockedThread runs the walk on a goroutine of its own, locked to its OS thread with that thread's I/O and CPU
// priority lowered. The goroutine ends without unlocking, so Go terminates the thread (or, for the main thread, parks it
// for good) rather than hand a low-priority thread to other goroutines; threads the runtime starts meanwhile are cloned
// by its template thread, never from a locked one, so none inherits the priority.
func (a *Agent) walkOnLockedThread(ctx context.Context, in diskInput) diskResult {
	done := make(chan diskResult, 1)
	go func() {
		runtime.LockOSThread()
		perr := lowerThreadPriority()
		r := walkDisk(ctx, in)
		r.priorityErr = perr
		done <- r
	}()
	return <-done
}

// setDiskReport keeps the report and sends it.
func (a *Agent) setDiskReport(rep proto.DiskUsageReport) {
	a.disk.mu.Lock()
	a.disk.report = &rep
	a.disk.mu.Unlock()
	a.sendDiskUsage()
}

// resendDiskUsage sends the kept report after a welcome when it is younger than the interval (an "off" report always).
func (a *Agent) resendDiskUsage() {
	a.disk.mu.Lock()
	rep := a.disk.report
	a.disk.mu.Unlock()
	if rep == nil {
		return
	}
	if rep.IntervalNS > 0 && a.now().Sub(rep.FinishedAt) >= time.Duration(rep.IntervalNS) {
		return
	}
	a.sendDiskUsage()
}

// sendDiskUsage sends the kept report on the current connection when it negotiated minor 20, at least diskSendGap after
// the last report sent on it (a send within the gap waits for it on a timer). The write runs under that connection's
// context, never a caller's: a timer armed for an earlier connection must not write with that connection's ended
// context (which would close the newer one).
func (a *Agent) sendDiskUsage() {
	a.mu.Lock()
	conn, ctx, ok := a.conn, a.connCtx, a.connected && a.minor >= proto.MinorDiskUsage
	a.mu.Unlock()
	if !ok || conn == nil || ctx == nil || ctx.Err() != nil {
		return // sent after the next welcome (resendDiskUsage)
	}
	a.disk.mu.Lock()
	rep := a.disk.report
	if rep == nil {
		a.disk.mu.Unlock()
		return
	}
	if a.disk.sending {
		a.disk.sendAgain = true // a newer report waits for the write in flight, then for the gap
		a.disk.mu.Unlock()
		return
	}
	if a.disk.sentConn == conn {
		if wait := time.Until(a.disk.sentAt.Add(diskSendGap)); wait > 0 {
			if a.disk.timer == nil {
				a.disk.timer = time.AfterFunc(wait, func() {
					a.disk.mu.Lock()
					a.disk.timer = nil
					a.disk.mu.Unlock()
					a.track(a.sendDiskUsage)
				})
			}
			a.disk.mu.Unlock()
			return
		}
	}
	a.disk.sending = true
	body := *rep
	a.disk.mu.Unlock()
	if a.disk.beforeWrite != nil {
		a.disk.beforeWrite()
	}
	err := a.sendOn(ctx, conn, proto.TypeDiskUsage, body)
	a.disk.mu.Lock()
	a.disk.sending = false
	again := a.disk.sendAgain
	a.disk.sendAgain = false
	if err == nil {
		a.disk.sentConn, a.disk.sentAt = conn, time.Now() // after the write: the gap counts from when central can have read it
	}
	a.disk.mu.Unlock()
	if err != nil {
		a.log.Debug("disk usage report not sent; sent again after the next welcome", obs.Err(err))
	}
	if again {
		a.sendDiskUsage()
	}
}

// stopDiskTimer drops a send waiting for the gap (shutdown).
func (a *Agent) stopDiskTimer() {
	a.disk.mu.Lock()
	defer a.disk.mu.Unlock()
	if a.disk.timer != nil {
		a.disk.timer.Stop()
		a.disk.timer = nil
	}
}

// Attribution (plan §2).

// Indexes of the space categories, in proto.DiskSpaceCategories order.
const (
	catRepositories = iota
	catWorktrees
	catWork
	catSessions
	catHarness
	catAttachments
	catMemory
	catRuns
	nSpaceCats
)

// Indexes of the node-level categories, in proto.DiskNodeCategories order.
const (
	nodeHarnessVersions = iota
	nodeJournal
	nodeRetained
	nodeRelocations
	nodeTmp
	nodeUnattributed
	nodeOther
	nNodeCats
)

// diskFig is one figure being measured. pending counts the folders not yet read that could add to it; a figure with
// folders still pending when the walk stops is incomplete.
type diskFig struct {
	bytes, files int64
	incomplete   bool
	pending      int
}

func (f *diskFig) add(blocks int64) {
	f.bytes = satAddDisk(f.bytes, blocks*512)
	f.files = satAddDisk(f.files, 1)
}

func satAddDisk(a, b int64) int64 {
	if b < 0 {
		b = 0
	}
	if a >= proto.DiskMaxValue-b {
		return proto.DiskMaxValue
	}
	return a + b
}

// diskEntry is one space entry of the report: a space ID (from the lease, a memory folder or the journal), a workdir
// (a space folder), or both.
type diskEntry struct {
	spaceID, workdir string
	cats             [nSpaceCats]diskFig
}

// diskInput is what one walk needs besides the tree.
type diskInput struct {
	root     string
	realRoot string            // the data directory with its symbolic links resolved, when it differs (tmp key matching)
	leases   map[string]string // workdir → space ID, for the spaces this node holds a lease of
	workdirs map[string]string // space ID → workdir
	runs     map[string]string // run ID → space ID (journal)
	budget   time.Duration
	rate     int
	statDev  func(name string, dev uint64) uint64
	statMnt  func(name string, mnt uint64) uint64
	started  func()
	now      func() time.Time // nil: time.Now
	// beforeOpen, when set, runs before the walk opens a subfolder it listed (tests change the tree there).
	beforeOpen func(name string)
}

// dmode is what a folder is, which decides its children's categories.
type dmode uint8

const (
	mPlain     dmode = iota // everything below goes to one figure
	mRoot                   // the data directory
	mSpaces                 // spaces/
	mSpace                  // spaces/<workdir>
	mInstances              // spaces/<workdir>/instances
	mInstance               // spaces/<workdir>/instances/<id>
	mClaude                 // .../instances/<id>/claude
	mCodex                  // .../instances/<id>/codex
	mMemRoot                // memory/ and automemory/
	mRuns                   // runs/
	mTmp                    // tmp/
	mTmpClaude              // tmp/claude-<uid>
)

// diskAttr is the attribution state of one walk: entries, node figures, and the "every space" figures that stand for
// what a folder not yet read (spaces/, memory/, runs/, tmp/) could add to any space.
type diskAttr struct {
	in      diskInput
	entries map[string]*diskEntry
	order   []*diskEntry
	node    [nNodeCats]diskFig
	wild    [nSpaceCats]diskFig
	tmpKeys map[string][]string // workdir → Claude Code project keys of its space folder
}

func newDiskAttr(in diskInput) *diskAttr {
	return &diskAttr{in: in, entries: map[string]*diskEntry{}, tmpKeys: map[string][]string{}}
}

func (d *diskAttr) entry(key, spaceID, workdir string) *diskEntry {
	if e, ok := d.entries[key]; ok {
		return e
	}
	e := &diskEntry{spaceID: spaceID, workdir: workdir}
	d.entries[key] = e
	d.order = append(d.order, e)
	return e
}

// byWorkdir is the entry of a space folder: the leased space's when the node holds its lease, else the workdir's alone
// (central resolves it).
func (d *diskAttr) byWorkdir(w string) *diskEntry {
	if id, ok := d.in.leases[w]; ok {
		return d.byID(id)
	}
	return d.entry("w/"+w, "", w)
}

func (d *diskAttr) byID(id string) *diskEntry {
	return d.entry("s/"+id, id, d.in.workdirs[id])
}

var rootNodeCats = map[string]int{
	"harness": nodeHarnessVersions, "journal": nodeJournal, "hc": nodeJournal, "leases": nodeJournal, "secrets": nodeJournal,
	"imports": nodeJournal, "retained": nodeRetained, "relocations": nodeRelocations,
}

// rootRank orders the data directory's folders as attribution requires: space folders, memory, auto memory, runs, tmp,
// then the node's own folders (a file with several links counts for the first place that reaches it).
func rootRank(name string) int {
	switch name {
	case "spaces":
		return 0
	case "memory":
		return 1
	case "automemory":
		return 2
	case "runs":
		return 3
	case "tmp":
		return 4
	}
	return 5
}

// classify returns the mode, figure and entry of a child of folder (mode m, figure fig, entry e). For a file only the
// figure matters.
func (d *diskAttr) classify(m dmode, fig *diskFig, e *diskEntry, name string, dir bool) (dmode, *diskFig, *diskEntry) {
	switch m {
	case mPlain:
		return mPlain, fig, e
	case mRoot:
		if !dir {
			if name == "node.credential" {
				return mPlain, &d.node[nodeJournal], nil
			}
			return mPlain, &d.node[nodeOther], nil
		}
		switch name {
		case "spaces":
			return mSpaces, &d.node[nodeOther], nil
		case "memory", "automemory":
			return mMemRoot, &d.node[nodeOther], nil
		case "runs":
			return mRuns, &d.node[nodeOther], nil
		case "tmp":
			return mTmp, &d.node[nodeTmp], nil
		}
		if c, ok := rootNodeCats[name]; ok {
			return mPlain, &d.node[c], nil
		}
		return mPlain, &d.node[nodeOther], nil
	case mSpaces:
		if !dir || !proto.ValidDiskWorkdir(name) {
			return mPlain, &d.node[nodeUnattributed], nil
		}
		se := d.byWorkdir(name)
		if _, ok := d.tmpKeys[name]; !ok {
			keys := []string{ClaudeProjectKey(filepath.Join(d.in.root, "spaces", name))}
			if d.in.realRoot != "" {
				keys = append(keys, ClaudeProjectKey(filepath.Join(d.in.realRoot, "spaces", name)))
			}
			d.tmpKeys[name] = keys
		}
		return mSpace, &se.cats[catRepositories], se
	case mSpace:
		if dir {
			switch name {
			case "worktrees":
				return mPlain, &e.cats[catWorktrees], e
			case "work", "dreams":
				return mPlain, &e.cats[catWork], e
			case "instances":
				return mInstances, &e.cats[catHarness], e
			}
		}
		return mPlain, &e.cats[catRepositories], e
	case mInstances:
		if dir {
			return mInstance, &e.cats[catHarness], e
		}
		return mPlain, &e.cats[catHarness], e
	case mInstance:
		if dir {
			switch name {
			case "claude":
				return mClaude, &e.cats[catHarness], e
			case "codex":
				return mCodex, &e.cats[catHarness], e
			case "attachments":
				return mPlain, &e.cats[catAttachments], e
			}
		}
		return mPlain, &e.cats[catHarness], e
	case mClaude, mCodex:
		if dir && (m == mClaude && name == "projects" || m == mCodex && name == "sessions") {
			return mPlain, &e.cats[catSessions], e
		}
		return mPlain, &e.cats[catHarness], e
	case mMemRoot:
		if dir && proto.ValidSpaceID(name) {
			se := d.byID(name)
			return mPlain, &se.cats[catMemory], se
		}
		return mPlain, &d.node[nodeUnattributed], nil
	case mRuns:
		if id, ok := d.in.runs[name]; ok && dir && proto.ValidSpaceID(id) {
			se := d.byID(id)
			return mPlain, &se.cats[catRuns], se
		}
		return mPlain, &d.node[nodeUnattributed], nil
	case mTmp:
		if dir && isClaudeTmp(name) {
			return mTmpClaude, &d.node[nodeTmp], nil
		}
		return mPlain, &d.node[nodeTmp], nil
	case mTmpClaude:
		if dir {
			if w := d.tmpOwner(name); w != "" {
				se := d.byWorkdir(w)
				return mPlain, &se.cats[catRuns], se
			}
		}
		return mPlain, &d.node[nodeTmp], nil
	}
	return mPlain, &d.node[nodeOther], nil
}

// isClaudeTmp reports whether a folder in tmp/ is Claude Code's per-user scratch folder (claude-<uid>).
func isClaudeTmp(name string) bool {
	uid, ok := strings.CutPrefix(name, "claude-")
	if !ok || uid == "" || len(uid) > 10 {
		return false
	}
	for _, c := range uid {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// tmpOwner is the workdir whose space folder a Claude Code scratch folder belongs to: the one space folder whose project
// key is the folder's name or a prefix of it followed by "-" (a path below the space folder). Two candidates (a key
// cannot always be decoded: "a-b" and "a/b" give the same key) or none: "".
func (d *diskAttr) tmpOwner(name string) string {
	owner := ""
	for w, keys := range d.tmpKeys {
		for _, k := range keys {
			if name == k || strings.HasPrefix(name, k+"-") {
				if owner != "" && owner != w {
					return ""
				}
				owner = w
				break
			}
		}
	}
	return owner
}

// reach calls f for every figure a folder of mode m (figure fig, entry e) could add to.
func (d *diskAttr) reach(m dmode, fig *diskFig, e *diskEntry, f func(*diskFig)) {
	switch m {
	case mPlain:
		f(fig)
	case mRoot:
		for c := range d.node {
			f(&d.node[c])
		}
		for c := range d.wild {
			f(&d.wild[c])
		}
	case mSpaces:
		for _, c := range []int{catRepositories, catWorktrees, catWork, catSessions, catHarness, catAttachments} {
			f(&d.wild[c])
		}
		f(&d.node[nodeUnattributed])
		// A space folder that cannot be listed hides its Claude Code scratch folders too: tmp/ can no longer tell whose
		// they are, so they go to the node's tmp, and each space's runs lack that share.
		f(&d.wild[catRuns])
		f(&d.node[nodeTmp])
	case mSpace:
		for _, c := range []int{catRepositories, catWorktrees, catWork, catSessions, catHarness, catAttachments} {
			f(&e.cats[c])
		}
	case mInstances, mInstance:
		f(&e.cats[catHarness])
		f(&e.cats[catSessions])
		f(&e.cats[catAttachments])
	case mClaude, mCodex:
		f(&e.cats[catHarness])
		f(&e.cats[catSessions])
	case mMemRoot:
		f(&d.wild[catMemory])
		f(&d.node[nodeUnattributed])
	case mRuns:
		f(&d.wild[catRuns])
		f(&d.node[nodeUnattributed])
	case mTmp, mTmpClaude:
		f(&d.wild[catRuns])
		f(fig)
	}
}

// sortKids orders a folder's subfolders where the order decides attribution (hard links count for the first place that
// reaches them): the data directory by rootRank, every other attributing folder by name. Below a plain folder every
// child has the same figure, so the order does not matter.
func sortKids(m dmode, kids []diskKid) {
	switch m {
	case mPlain:
	case mRoot:
		sort.Slice(kids, func(i, j int) bool {
			ri, rj := rootRank(kids[i].name), rootRank(kids[j].name)
			if ri != rj {
				return ri < rj
			}
			return kids[i].name < kids[j].name
		})
	default:
		sort.Slice(kids, func(i, j int) bool { return kids[i].name < kids[j].name })
	}
}

// diskKid is a subfolder waiting to be read: its name, device and inode (checked when it is opened), and attribution.
type diskKid struct {
	name     string
	dev, ino uint64
	mode     dmode
	fig      *diskFig
	e        *diskEntry
}

// diskResult is what a walk measured.
type diskResult struct {
	attr          *diskAttr
	entries       int64
	skippedMounts int64
	// complete: the walk read every folder (no budget stop, no failure that left a figure unknown).
	complete    bool
	elapsed     time.Duration
	errs        map[string]int // "<category>/<class>" → count
	priorityErr error
}

// figOut is a figure as reported: complete only when nothing marked it incomplete, no folder that could add to it is left
// unread, and the same holds for the "every space" figure of its category (wild, nil for node figures).
func figOut(f, wild *diskFig) proto.DiskFigure {
	ok := !f.incomplete && f.pending == 0 && (wild == nil || !wild.incomplete && wild.pending == 0)
	return proto.DiskFigure{Bytes: f.bytes, Files: f.files, Complete: ok}
}

// report builds the disk.usage body. Every entry carries every space category and the node every node category, so a
// category the walk never reached is reported as an incomplete zero rather than left out. More than proto.DiskMaxSpaces
// entries: the smallest go to unattributed.
func (r diskResult) report(started, finished time.Time, interval time.Duration) proto.DiskUsageReport {
	d := r.attr
	rep := proto.DiskUsageReport{ScanID: newScanID(), StartedAt: started, FinishedAt: finished, IntervalNS: int64(interval),
		Entries: min(r.entries, proto.DiskMaxValue), SkippedMounts: min(r.skippedMounts, proto.DiskMaxValue), Spaces: []proto.DiskSpace{},
		Node: map[string]proto.DiskFigure{}}
	complete := r.complete
	for _, e := range d.order {
		for c := range e.cats {
			if !figOut(&e.cats[c], &d.wild[c]).Complete {
				complete = false
			}
		}
	}
	for c := range d.node {
		if !figOut(&d.node[c], nil).Complete {
			complete = false
		}
	}
	entries := append([]*diskEntry(nil), d.order...)
	total := func(e *diskEntry) int64 {
		var t int64
		for c := range e.cats {
			t = satAddDisk(t, e.cats[c].bytes)
		}
		return t
	}
	unattr := d.node[nodeUnattributed]
	if len(entries) > proto.DiskMaxSpaces {
		sort.SliceStable(entries, func(i, j int) bool { return total(entries[i]) > total(entries[j]) })
		for _, e := range entries[proto.DiskMaxSpaces:] {
			for c := range e.cats {
				f := figOut(&e.cats[c], &d.wild[c])
				unattr.bytes, unattr.files = satAddDisk(unattr.bytes, f.Bytes), satAddDisk(unattr.files, f.Files)
				unattr.incomplete = unattr.incomplete || !f.Complete
			}
		}
		entries = entries[:proto.DiskMaxSpaces]
	}
	for _, e := range entries {
		sp := proto.DiskSpace{SpaceID: e.spaceID, Workdir: e.workdir, Categories: make(map[string]proto.DiskFigure, nSpaceCats)}
		for c, name := range proto.DiskSpaceCategories {
			sp.Categories[name] = figOut(&e.cats[c], &d.wild[c])
		}
		rep.Spaces = append(rep.Spaces, sp)
	}
	for c, name := range proto.DiskNodeCategories {
		f := &d.node[c]
		if c == nodeUnattributed {
			f = &unattr
		}
		rep.Node[name] = figOut(f, nil)
	}
	rep.Complete = complete
	return rep
}
