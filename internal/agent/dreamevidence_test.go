package agent

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Finding a dream's evidence, and skipping what is too old (ADR-0027).

const week = 7 * 24 * time.Hour

// limitSinceLong sets the age limit as one that has held for longer than any transcript of a test is old.
func (e *ipEnv) limitSinceLong(age time.Duration) {
	e.a.o.DreamUnreadRetention = age
	e.a.dreamLimitSince.Store(1)
	e.a.dreamLimitSeen.Store(e.a.now().UnixMicro())
}

// transcript writes an instance's transcript that was last written age ago, and returns its path under instances/.
func (e *ipEnv) transcript(n int, file string, age time.Duration) string {
	e.Helper()
	rel := filepath.Join(ipID(n), "claude", "projects", "-w", file)
	full := filepath.Join(e.space, "instances", rel)
	write(e.T, filepath.Dir(full), filepath.Base(full), ipLog)
	at := e.a.now().Add(-age)
	if err := os.Chtimes(full, at, at); err != nil {
		e.Fatal(err)
	}
	return rel
}

func (e *ipEnv) evidence(maxFiles int) []string {
	e.Helper()
	files, err := e.a.dreamEvidence(context.Background(), ipSpace, e.space, proto.DreamSpec{ConfigID: "drm_1", TranscriptRoles: []string{"*"},
		MaxFiles: maxFiles, MaxBytes: 1 << 20})
	if err != nil {
		e.Fatal(err)
	}
	var out []string
	for _, f := range files {
		out = append(out, f.rel)
	}
	return out
}

// report runs a dream and commits it, and returns what DREAM.md and the commit say about skipped transcripts.
func (e *ipEnv) report(n int) (md, note string) {
	e.Helper()
	ctx := context.Background()
	run := e.run(ipID(900+n), proto.RunExited, time.Minute)
	dir, _, err := e.a.prepareDream(ctx, ipSpace, e.space, run, ipID(900+n), proto.DreamSpec{ConfigID: "drm_1", TranscriptRoles: []string{"*"},
		MaxFiles: 20, MaxBytes: 1 << 20})
	if err != nil {
		e.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "DREAM.md"))
	if err != nil {
		e.Fatal(err)
	}
	if note, err = e.a.dreamCommit(ctx, proto.Command{RunID: run, SpaceID: ipSpace, Generation: 1}); err != nil {
		e.Fatal(err)
	}
	return string(b), note
}

// With far more in the space than one dream looks at, the newest transcripts are still the ones offered.
func TestDreamEvidenceNewestFirst(t *testing.T) {
	prevWalk, prevInst := dreamWalkEntries, dreamInstanceEntries
	dreamWalkEntries, dreamInstanceEntries = 25, 10
	defer func() { dreamWalkEntries, dreamInstanceEntries = prevWalk, prevInst }()
	e := newIPEnv(t, 0)
	// 40 instances of 4 files each, instance n last active n hours ago.
	for n := 1; n <= 40; n++ {
		e.run(ipID(n), proto.RunExited, time.Duration(n)*time.Hour)
		for i := range 4 {
			e.transcript(n, strconv.Itoa(i)+".jsonl", time.Duration(n)*time.Hour+time.Duration(i)*time.Minute)
		}
	}
	// A long-lived instance: its run has not ended, however old its row is; its transcript is the newest of all.
	e.run(ipID(50), proto.RunRunning, 100*time.Hour)
	live := e.transcript(50, "live.jsonl", time.Minute)
	// An instance with far more in it than is looked at: its own transcript is at the top.
	e.run(ipID(51), proto.RunExited, 2*time.Minute)
	top := e.transcript(51, "top.jsonl", 2*time.Minute)
	for i := range 20 {
		e.transcript(51, filepath.Join("top", "subagents", strconv.Itoa(i)+".jsonl"), 200*time.Hour)
	}
	got := e.evidence(3)
	want := []string{live, top, filepath.Join(ipID(1), "claude", "projects", "-w", "0.jsonl")}
	if len(got) < 3 || strings.Join(got[:3], " ") != strings.Join(want, " ") {
		t.Fatalf("offered %v, want %v first", got, want)
	}
}

// An instance with nothing left to read is not walked again until its runs change.
func TestDreamEvidenceDoneInstances(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t, 0)
	run := e.run(ipID(1), proto.RunExited, 2*time.Hour)
	rel := e.transcript(1, "a.jsonl", 2*time.Hour)
	e.exec(`INSERT INTO dream_positions (config_id, path, offset, updated_at) VALUES ('drm_1', ?, ?, 0)`, rel, len(ipLog))
	if got := e.evidence(10); len(got) != 0 {
		t.Fatal(got)
	}
	added := e.transcript(1, "b.jsonl", time.Hour)
	if got := e.evidence(10); len(got) != 0 {
		t.Fatalf("walked again: %v", got)
	}
	e.exec(`UPDATE runs SET updated_at = updated_at + 1 WHERE run_id = ?`, run)
	if got := e.evidence(10); len(got) != 1 || got[0] != added {
		t.Fatal(got)
	}
}

// A transcript no dream has read for longer than the limit is skipped and counted once, by the next dream that reports.
func TestDreamSkipsOld(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t, proto.MinorInstancePrune)
	e.limitSinceLong(week)
	e.run(ipID(1), proto.RunExited, 9*24*time.Hour) // all of it old
	old1 := e.transcript(1, "a.jsonl", 9*24*time.Hour)
	e.run(ipID(2), proto.RunExited, time.Hour) // an old and a new one
	old2 := e.transcript(2, "old.jsonl", 8*24*time.Hour)
	fresh := e.transcript(2, "new.jsonl", time.Hour)
	// A dream that ends without committing leaves the count for the next one.
	dir, _, err := e.a.prepareDream(context.Background(), ipSpace, e.space, "run_lost", ipID(900), proto.DreamSpec{ConfigID: "drm_1",
		TranscriptRoles: []string{"*"}, MaxFiles: 20, MaxBytes: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	if got := folderTree(t, filepath.Join(dir, "evidence")); len(got) != 2 { // the role's folder and the new transcript
		t.Fatalf("evidence %v", got)
	}
	pos, err := e.a.j.dreamPositions(context.Background(), "drm_1")
	if err != nil || pos[old1] != int64(len(ipLog)) || pos[old2] != int64(len(ipLog)) || pos[fresh] != 0 {
		t.Fatalf("positions %v %v", pos, err)
	}
	const want = "Skipped unread: 2 transcript(s) older than 7 day(s)."
	if md, note := e.report(1); note != want || !strings.Contains(md, want) {
		t.Fatalf("note %q, DREAM.md %s", note, md)
	}
	if md, note := e.report(2); note != "" || strings.Contains(md, "Skipped") {
		t.Fatalf("counted again: %q", note)
	}
}

// Without a limit nothing is skipped, as before.
func TestDreamSkipsNothingWithoutLimit(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t, 0)
	e.run(ipID(1), proto.RunExited, 20*24*time.Hour)
	old := e.transcript(1, "a.jsonl", 20*24*time.Hour)
	if got := e.evidence(5); len(got) != 1 || got[0] != old {
		t.Fatal(got)
	}
}

// Old unread transcripts no longer hold a folder, and the dream still says how many went; newer unread ones hold it.
func TestInstancePruneSkipsOldUnread(t *testing.T) {
	t.Parallel()
	e, _ := newIREnv(t)
	e.limitSinceLong(week)
	old, recent := e.folder(ipID(1)), e.folder(ipID(2))
	for n, age := range map[int]time.Duration{1: 8 * 24 * time.Hour, 2: 6 * 24 * time.Hour} {
		e.run(ipID(n), proto.RunExited, age)
		e.transcript(n, ipSession+".jsonl", age)
	}
	p := e.a.pruneInstances(context.Background())
	e.want(p, 1, map[string]int{keepDream: 1})
	if !gone(old) || gone(recent) {
		t.Fatal("wrong folder")
	}
	// A folder held for a dream is let go once its transcript is too old, though nothing else changed.
	at := e.a.now().Add(-8 * 24 * time.Hour)
	if err := os.Chtimes(filepath.Join(recent, "claude", "projects", "-w", ipSession+".jsonl"), at, at); err != nil {
		t.Fatal(err)
	}
	e.want(e.a.pruneInstances(context.Background()), 1, nil)
	if !gone(recent) {
		t.Fatal("still held")
	}
	if _, note := e.report(1); note != "Skipped unread: 2 transcript(s) older than 7 day(s)." {
		t.Fatalf("note %q", note)
	}
}

// appliedAgo makes the journal say the age limit was first applied that long ago, and reads it as a start does.
func (e *ipEnv) appliedAgo(age time.Duration) {
	e.Helper()
	e.exec(`UPDATE dream_limit SET since = ?`, e.a.now().Add(-age).UnixMicro())
	e.a.noteDreamLimit(context.Background())
}

// The first start with a limit skips nothing, however old the backlog is: the age counts from then on. A restart keeps
// that moment.
func TestDreamLimitSparesTheBacklog(t *testing.T) {
	t.Parallel()
	e, _ := newIREnv(t)
	e.a.o.DreamUnreadRetention = week
	e.a.noteDreamLimit(context.Background())
	var dirs []string
	for n := 1; n <= 5; n++ {
		dirs = append(dirs, e.folder(ipID(n)))
		e.run(ipID(n), proto.RunExited, 8*24*time.Hour)
		e.transcript(n, ipSession+".jsonl", 8*24*time.Hour)
	}
	e.want(e.a.pruneInstances(context.Background()), 0, map[string]int{keepDream: 5})
	if got := e.evidence(20); len(got) != 5 {
		t.Fatalf("offered %v", got)
	}
	e.appliedAgo(6 * 24 * time.Hour)
	if got := e.evidence(20); len(got) != 5 {
		t.Fatalf("offered after six days %v", got)
	}
	e.want(e.a.pruneInstances(context.Background()), 0, map[string]int{keepDream: 5})
	for _, d := range dirs {
		if gone(d) {
			t.Fatal("deleted before the limit")
		}
	}
	e.appliedAgo(8 * 24 * time.Hour)
	if got := e.evidence(20); len(got) != 0 {
		t.Fatalf("offered after eight days %v", got)
	}
	e.want(e.a.pruneInstances(context.Background()), 5, nil)
}

// Turning the limit off forgets when it was first applied, so turning it on again starts the count anew.
func TestDreamLimitStartsAnew(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t, 0)
	old := 30 * 24 * time.Hour
	e.run(ipID(1), proto.RunExited, old)
	e.transcript(1, "a.jsonl", old)
	start := func(age time.Duration) {
		e.a.o.DreamUnreadRetention = age
		e.a.dreamLimitSince.Store(0) // as a new process
		e.a.noteDreamLimit(context.Background())
	}
	start(week)
	e.appliedAgo(old)
	if !e.a.expired(e.a.now().Add(-old), 0) {
		t.Fatal("a restart forgot the start")
	}
	start(0)
	start(week)
	if got := e.evidence(5); len(got) != 1 {
		t.Fatalf("offered %v", got)
	}
}

// Time the agent did not run does not count: after a gap of more than a day, or a clock that jumped ahead, the count
// starts anew. A shorter gap and a clock set back, but not to before the count's start, leave it.
func TestDreamLimitDoesNotCountTimeOff(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t, 0)
	e.a.o.DreamUnreadRetention = week
	clk := e.a.o.Clock.(*clock.Fake)
	ctx := context.Background()
	e.run(ipID(1), proto.RunExited, 30*24*time.Hour)
	e.transcript(1, "a.jsonl", 30*24*time.Hour)
	offered := func(when string, want int) {
		t.Helper()
		if got := e.evidence(5); len(got) != want {
			t.Fatalf("%s: offered %v", when, got)
		}
	}
	e.a.noteDreamLimit(ctx)
	first := e.a.dreamLimitSince.Load()
	for range 2 * 24 { // two days of running, noted every hour
		clk.Advance(time.Hour)
		e.a.noteDreamLimit(ctx)
	}
	clk.Advance(dreamLimitGap) // off for no more than a day
	e.a.noteDreamLimit(ctx)
	clk.Set(clk.Now().Add(-48 * time.Hour))
	e.a.noteDreamLimit(ctx)
	if got := e.a.dreamLimitSince.Load(); got != first {
		t.Fatalf("the count moved from %d to %d", first, got)
	}
	// Off for nine days: nothing is skipped before the next note, nor by the count it starts.
	clk.Set(time.UnixMicro(first).Add(3*24*time.Hour + 9*24*time.Hour))
	offered("before the note", 1)
	e.a.noteDreamLimit(ctx)
	if got := e.a.dreamLimitSince.Load(); got != clk.Now().UnixMicro() {
		t.Fatalf("since %d, want now", got)
	}
	offered("after the note", 1)
	for range 8 * 24 {
		clk.Advance(time.Hour)
		e.a.noteDreamLimit(ctx)
	}
	offered("after the limit of running time", 0)
}

// A clock that was once far ahead does not put the age limit off for that long: the count starts at the corrected time.
func TestDreamLimitAfterAClockFarAhead(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t, 0)
	e.a.o.DreamUnreadRetention = week
	clk := e.a.o.Clock.(*clock.Fake)
	ctx := context.Background()
	e.run(ipID(1), proto.RunExited, 30*24*time.Hour)
	e.transcript(1, "a.jsonl", 30*24*time.Hour)
	now := clk.Now()
	clk.Set(now.Add(365 * 24 * time.Hour))
	e.a.noteDreamLimit(ctx)
	clk.Set(now.Add(time.Hour))
	e.a.noteDreamLimit(ctx)
	if got := e.a.dreamLimitSince.Load(); got != clk.Now().UnixMicro() {
		t.Fatalf("since %d, want now", got)
	}
	for range 8 * 24 {
		clk.Advance(time.Hour)
		e.a.noteDreamLimit(ctx)
	}
	if got := e.evidence(5); len(got) != 0 {
		t.Fatalf("offered after the limit of running time %v", got)
	}
}

// One failed dream of a long schedule costs nothing: the limit covers two intervals and a day.
func TestDreamLimitSurvivesAFailedDream(t *testing.T) {
	t.Parallel()
	e := newIPEnv(t, 0)
	e.limitSinceLong(week)
	// A transcript a day since the last dream that committed, two weekly dreams ago; the one between failed.
	for n := 1; n <= 14; n++ {
		age := time.Duration(n) * 24 * time.Hour
		e.run(ipID(n), proto.RunExited, age)
		e.transcript(n, "a.jsonl", age)
	}
	files, err := e.a.dreamEvidence(context.Background(), ipSpace, e.space, proto.DreamSpec{ConfigID: "drm_1",
		TranscriptRoles: []string{"*"}, MaxFiles: 20, MaxBytes: 1 << 20, IntervalHours: 168})
	if err != nil || len(files) != 14 {
		t.Fatalf("offered %d, %v", len(files), err)
	}
}

// The limit is never shorter than two of the dream's intervals plus a day, so a weekly dream or a slower one misses
// nothing.
func TestDreamLimitCoversTheInterval(t *testing.T) {
	t.Parallel()
	e, _ := newIREnv(t)
	e.limitSinceLong(week)
	e.verdict = func(id string) *proto.InstanceVerdict {
		v := ipPrune(id, "drm_1")
		v.DreamIntervalHours = 168
		return v
	}
	age := week + 12*time.Hour
	dir := e.folder(ipID(1))
	e.run(ipID(1), proto.RunExited, age)
	e.transcript(1, ipSession+".jsonl", age)
	for _, c := range []struct {
		interval int64
		offered  int
	}{{0, 0}, {24, 0}, {168, 1}, {720, 1}} {
		files, err := e.a.dreamEvidence(context.Background(), ipSpace, e.space, proto.DreamSpec{ConfigID: "drm_" + strconv.FormatInt(c.interval, 10),
			TranscriptRoles: []string{"*"}, MaxFiles: 5, MaxBytes: 1 << 20, IntervalHours: c.interval})
		if err != nil || len(files) != c.offered {
			t.Errorf("every %d h: offered %v, %v", c.interval, files, err)
		}
	}
	for range 2 { // the second pass goes by what the first noted
		e.want(e.a.pruneInstances(context.Background()), 0, map[string]int{keepDream: 1})
	}
	if gone(dir) {
		t.Fatal("deleted")
	}
}
