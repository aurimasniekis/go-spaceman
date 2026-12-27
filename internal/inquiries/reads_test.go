package inquiries_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/inquiries"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

var (
	commitA = strings.Repeat("a", 40)
	commitB = strings.Repeat("b", 40)
)

// reading is a running inquiry of a space with the repositories rep_1, which it may read, and rep_2.
func reading(t *testing.T, change func(*inquiries.Settings)) (*fx, inquiries.Ref) {
	t.Helper()
	f := newFx(t)
	f.repository("rep_1")
	f.repository("rep_2")
	f.configure(space, func(s *inquiries.Settings) {
		s.DeniedPaths = []string{"private"}
		s.Repositories = []inquiries.Repository{{RepositoryID: "rep_1", Branch: "main", PublicLabel: "app", SummaryPaths: []string{"conf"}}}
		if change != nil {
			change(s)
		}
	})
	return f, f.start(f.ask(alice, "k").ID)
}

func (f *fx) node(run, op string, change func(*proto.InquiryCall)) (proto.InquiryReply, error) {
	f.t.Helper()
	c := proto.InquiryCall{RunID: run, Op: op}
	if change != nil {
		change(&c)
	}
	return f.svc.NodeCall(f.ctx, run, c)
}

func (f *fx) pinTo(run, repository, commit string) error {
	f.t.Helper()
	_, err := f.node(run, proto.InquiryPin, func(c *proto.InquiryCall) {
		c.Pins = []proto.InquiryRev{{RepositoryID: repository, Commit: commit}}
	})
	return err
}

func (f *fx) scopeOf(run string) *proto.InquiryScope {
	f.t.Helper()
	r, err := f.node(run, proto.InquiryScopeOp, nil)
	must(f.t, err)
	return r.Scope
}

// readOne records a read of one file under the settings of now.
func (f *fx) readOne(run string, change func(*proto.InquiryReads)) (int64, error) {
	f.t.Helper()
	rec := proto.InquiryReads{RepositoryID: "rep_1", Commit: commitA, Kind: proto.ReadFile, Items: []proto.InquiryRead{{Path: "docs/a.md", BlobID: commitB, LineFrom: 1, LineTo: 3, Bytes: 100}}}
	set, err := f.svc.GetSettings(f.ctx, space)
	must(f.t, err)
	rec.Version = set.Version
	if change != nil {
		change(&rec)
	}
	r, err := f.node(run, proto.InquiryRecord, func(c *proto.InquiryCall) { c.Record = &rec })
	return r.ReadID, err
}

// SM-INQ-010: an inquiry is pinned once, to repositories it may read, and a second run keeps the commits.
func TestPins(t *testing.T) {
	t.Parallel()
	f, ref := reading(t, nil)
	src := func(run string) proto.InquirySource {
		t.Helper()
		r, err := f.node(run, proto.InquirySources, nil)
		must(t, err)
		if len(r.Sources) != 1 {
			t.Fatalf("sources %+v", r.Sources)
		}
		return r.Sources[0]
	}
	if s := src(ref.RunID); s.Repository.ID != "rep_1" || s.Branch != "main" || s.Commit != "" {
		t.Fatalf("source %+v", s)
	}
	if n := len(f.scopeOf(ref.RunID).Repositories); n != 0 {
		t.Fatalf("%d repositories to read before they are pinned", n)
	}
	wantCode(t, f.pinTo(ref.RunID, "rep_2", commitA), apperr.CodeConflict)
	wantCode(t, f.pinTo(ref.RunID, "rep_1", "main"), apperr.CodeInvalid)
	must(t, f.pinTo(ref.RunID, "rep_1", commitA))
	must(t, f.pinTo(ref.RunID, "rep_1", commitA))
	wantCode(t, f.pinTo(ref.RunID, "rep_1", commitB), apperr.CodeConflict)

	if id, err := f.readOne(ref.RunID, nil); err != nil || id != 1000 {
		t.Fatalf("first read %d, %v", id, err)
	}
	must(t, f.svc.Finish(f.ctx, ref, inquiries.RunDied))
	again := f.start(ref.InquiryID)
	if again.RunID == ref.RunID {
		t.Fatal("no second run")
	}
	if s := src(again.RunID); s.Commit != commitA {
		t.Fatalf("the second run's source %+v", s)
	}
	// Its reads go on where the first one's ended, against the same limits.
	sc := f.scopeOf(again.RunID)
	if def := inquiries.DefaultLimits(); sc.ReadsLeft != def.Reads-1 || sc.BytesLeft != def.ReadBytes-100 {
		t.Fatalf("scope %+v", sc)
	}
	if id, err := f.readOne(again.RunID, nil); err != nil || id != 2000 {
		t.Fatalf("second run's read %d, %v", id, err)
	}
	// The first run has no say any more, and neither has one that never was.
	for _, run := range []string{ref.RunID, "run_other", ""} {
		for _, op := range []string{proto.InquirySources, proto.InquiryPin, proto.InquiryScopeOp, proto.InquiryRecord} {
			_, err := f.node(run, op, func(c *proto.InquiryCall) { c.Record = &proto.InquiryReads{} })
			wantCode(t, err, apperr.CodeForbidden)
		}
	}
	if _, err := f.node(again.RunID, "other", nil); apperr.CodeOf(err) != apperr.CodeInvalid {
		t.Fatalf("an unknown operation: %v", err)
	}
}

// SM-INQ-012: central records only what the inquiry may read now, checked again whatever the node found.
func TestRecordedReads(t *testing.T) {
	t.Parallel()
	f, ref := reading(t, nil)
	_, err := f.readOne(ref.RunID, nil)
	wantCode(t, err, apperr.CodeForbidden) // nothing is pinned
	must(t, f.pinTo(ref.RunID, "rep_1", commitA))
	item := func(change func(*proto.InquiryRead)) func(*proto.InquiryReads) {
		return func(r *proto.InquiryReads) { change(&r.Items[0]) }
	}
	path := func(p string) func(*proto.InquiryReads) {
		return item(func(i *proto.InquiryRead) { i.Path = p })
	}
	for name, tc := range map[string]struct {
		change func(*proto.InquiryReads)
		code   apperr.Code
	}{
		"other repository":   {func(r *proto.InquiryReads) { r.RepositoryID = "rep_2" }, apperr.CodeConflict},
		"other settings":     {func(r *proto.InquiryReads) { r.Version-- }, apperr.CodeConflict},
		"other commit":       {func(r *proto.InquiryReads) { r.Commit = commitB }, apperr.CodeForbidden},
		"no commit":          {func(r *proto.InquiryReads) { r.Commit = "" }, apperr.CodeForbidden},
		"other kind":         {func(r *proto.InquiryReads) { r.Kind = "x" }, apperr.CodeInvalid},
		"a file without one": {func(r *proto.InquiryReads) { r.Items = nil }, apperr.CodeInvalid},
		"a listing with one": {func(r *proto.InquiryReads) { r.Kind = proto.ReadListing }, apperr.CodeInvalid},
		"above the level":    {path("main.go"), apperr.CodeForbidden}, // asked for documentation
		"denied":             {path("docs/Private/a.md"), apperr.CodeForbidden},
		"always denied":      {path("docs/.env"), apperr.CodeForbidden},
		"parent":             {path("docs/../README.md"), apperr.CodeForbidden},
		"no blob":            {item(func(i *proto.InquiryRead) { i.BlobID = "" }), apperr.CodeInvalid},
		"lines":              {item(func(i *proto.InquiryRead) { i.LineFrom = 4 }), apperr.CodeInvalid},
		"no first line":      {item(func(i *proto.InquiryRead) { i.LineFrom = 0 }), apperr.CodeInvalid},
		"negative bytes":     {item(func(i *proto.InquiryRead) { i.Bytes = -1 }), apperr.CodeInvalid},
		"one bad of two": {func(r *proto.InquiryReads) {
			r.Kind = proto.ReadSearch
			r.Items = append(r.Items, proto.InquiryRead{Path: "docs/private/x.md", BlobID: commitB, LineFrom: 1, LineTo: 1})
		}, apperr.CodeForbidden},
	} {
		if _, err := f.readOne(ref.RunID, tc.change); apperr.CodeOf(err) != tc.code {
			t.Errorf("%s: %v, want %s", name, err, tc.code)
		}
	}
	if n := f.count("inquiry_reads"); n != 0 {
		t.Fatalf("%d refused reads were recorded", n)
	}
	// A search numbers its lines; one without a hit and a listing count and can't be cited.
	for i, change := range []func(*proto.InquiryReads){
		func(r *proto.InquiryReads) { r.Kind, r.Items = proto.ReadSearch, append(r.Items, r.Items[0]) },
		func(r *proto.InquiryReads) { r.Kind, r.Items = proto.ReadSearch, nil },
		func(r *proto.InquiryReads) { r.Kind, r.Items, r.Bytes = proto.ReadListing, nil, 50 },
		path("conf/app.yaml"),
	} {
		if id, err := f.readOne(ref.RunID, change); err != nil || id != int64(i+1)*1000 {
			t.Errorf("read %d: %d, %v", i, id, err)
		}
	}
	if n := f.count("inquiry_reads WHERE path = ''"); n != 2 || f.count("inquiry_reads") != 5 {
		t.Errorf("%d reads without a path of %d", n, f.count("inquiry_reads"))
	}
	if left := inquiries.DefaultLimits().Reads - f.scopeOf(ref.RunID).ReadsLeft; left != 4 {
		t.Errorf("%d reads counted, want 4", left)
	}
	// Narrowed or withdrawn: nothing more.
	f.configure(space, func(s *inquiries.Settings) { s.DeniedPaths = append(s.DeniedPaths, "docs") })
	if _, err := f.readOne(ref.RunID, nil); apperr.CodeOf(err) != apperr.CodeForbidden {
		t.Errorf("after narrowing: %v", err)
	}
}

// SM-INQ-013, SM-INQ-017: the limits hold also when reads arrive at once.
func TestReadLimits(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*inquiries.Limits){
		"reads": func(l *inquiries.Limits) { l.Reads = 3 },
		"bytes": func(l *inquiries.Limits) { l.ReadBytes = 399 },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, ref := reading(t, func(s *inquiries.Settings) { set(&s.Limits) })
			must(t, f.pinTo(ref.RunID, "rep_1", commitA))
			var wg sync.WaitGroup
			var mu sync.Mutex
			got := map[int64]bool{}
			for range 8 {
				wg.Go(func() {
					id, err := f.readOne(ref.RunID, nil)
					mu.Lock()
					defer mu.Unlock()
					if err == nil {
						got[id] = true
					} else if apperr.CodeOf(err) != apperr.CodeRateLimited {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if len(got) != 3 || f.count("inquiry_reads") != 3 {
				t.Errorf("recorded %s, want 3", fmt.Sprint(got))
			}
		})
	}
}

// SM-INQ-011: settings with a path entry that can't be read are refused, not ignored.
func TestSettingsPathEntries(t *testing.T) {
	t.Parallel()
	f := newFx(t)
	f.repository("rep_1")
	for _, e := range []string{"../x", "a/**", "-x", "a//b", "[a]"} {
		for _, listed := range []bool{true, false} {
			set, err := f.svc.GetSettings(f.ctx, space)
			must(t, err)
			r := inquiries.Repository{RepositoryID: "rep_1", Branch: "main", PublicLabel: "app"}
			if listed {
				r.SummaryPaths = []string{e}
			} else {
				set.DeniedPaths = []string{e}
			}
			set.Repositories = []inquiries.Repository{r}
			_, err = f.svc.SetSettings(f.ctx, admin, set)
			wantCode(t, err, apperr.CodeInvalid)
		}
	}
}
