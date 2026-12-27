package messages

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/agenttools"
	"github.com/aurimasniekis/go-spaceman/internal/apperr"
	"github.com/aurimasniekis/go-spaceman/internal/attachments"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/clock"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/human"
	"github.com/aurimasniekis/go-spaceman/internal/keyring"
	"github.com/aurimasniekis/go-spaceman/internal/keyring/keyringtest"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/queue"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

var op = audit.Actor{Type: audit.ActorUser, ID: "usr_op"}

// fakeQueue records notices instead of sending them to a node.
type fakeQueue struct {
	mu      sync.Mutex
	notices map[string][]string // run → texts
	working map[string][]bool   // run → each notice's working flag (ADR-0110)
	cmds    map[string][]string // run → each notice's command ID
	n       int
	// afterCommit, when set, runs in the queueing transaction's AfterCommit with the new command ID (the node's ack
	// landing right after the commit).
	afterCommit func(tx *store.Tx, cmd string)
	// failCommit leaves a deferred foreign key violation behind, so the queueing transaction fails at its commit.
	failCommit bool
}

func (q *fakeQueue) QueueNotice(_ context.Context, tx *store.Tx, runID, text string, working bool) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	defer func() {
		if q.afterCommit != nil {
			cmd := q.cmds[runID][len(q.cmds[runID])-1]
			hook := q.afterCommit
			tx.AfterCommit(func() { hook(tx, cmd) })
		}
	}()
	if q.failCommit {
		for _, stmt := range []string{`PRAGMA defer_foreign_keys = ON`,
			`INSERT INTO messages (id, space_id, from_kind, to_kind, kind, subject, created_at) VALUES ('msg_bad', 'spc_none', 'system', 'control', 'notification', 's', 0)`} {
			if _, err := tx.SQL.Exec(stmt); err != nil {
				return "", err
			}
		}
	}
	q.n++
	q.notices[runID] = append(q.notices[runID], text)
	if q.working == nil {
		q.working = map[string][]bool{}
	}
	q.working[runID] = append(q.working[runID], working)
	id := "cmd_" + runID + "_" + string(rune('a'+q.n))
	if q.cmds == nil {
		q.cmds = map[string][]string{}
	}
	q.cmds[runID] = append(q.cmds[runID], id)
	return id, nil
}

func (q *fakeQueue) KickRun(context.Context, string) {}

func (q *fakeQueue) count(run string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.notices[run])
}

type fx struct {
	t   *testing.T
	ctx context.Context
	s   *store.Store
	clk *clock.Fake
	svc *Service
	n   *Notifier
	q   *fakeQueue
	kr  *keyring.Keyring
}

const (
	ctrlRun = "run_01aaaaaaaaaaaaaaaaaaaaaaaa"
	wrkRun  = "run_01bbbbbbbbbbbbbbbbbbbbbbbb"
)

func newFx(t *testing.T, opts ...storetest.Option) *fx {
	t.Helper()
	clk := clock.NewFake(time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC))
	s := storetest.Open(t, append([]storetest.Option{storetest.WithClock(clk)}, opts...)...)
	kr := keyringtest.Load(t, s)
	svc := New(s, audit.NewWriter(kr), changefeed.New(nil))
	q := &fakeQueue{notices: map[string][]string{}}
	f := &fx{t: t, ctx: context.Background(), s: s, clk: clk, svc: svc, q: q, kr: kr}
	f.n = NewNotifier(svc, q, nil, clk)
	f.exec(
		`INSERT INTO nodes (id, name, state, created_at, created_by, updated_at) VALUES ('nod_1', 'n1', 'active', 0, 't', 0)`,
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_a', 'aaa', 'A', 'nod_1', 'active', 'a', 0, 't', 0)`,
		`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at)
		 VALUES ('`+ctrlRun+`', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_c', 'running', 'running', 'working', '{}', 0, 't', 0)`,
		`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at)
		 VALUES ('`+wrkRun+`', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'codex', 'ins_w', 'running', 'running', 'idle', '{}', 0, 't', 0)`,
	)
	return f
}

func (f *fx) exec(qs ...string) {
	f.t.Helper()
	must(f.t, f.s.W().TxNamed(f.ctx, "seed", func(tx *store.Tx) error {
		for _, q := range qs {
			if _, err := tx.SQL.ExecContext(f.ctx, q); err != nil {
				return err
			}
		}
		return nil
	}))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func code(t *testing.T, err error, want apperr.Code) {
	t.Helper()
	if apperr.CodeOf(err) != want {
		t.Fatalf("got %v (%s), want %s", err, apperr.CodeOf(err), want)
	}
}

var (
	ctrl = Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true}
	wrk  = Recipient{SpaceID: "spc_a", RunID: wrkRun, Role: "implementor"}
)

// SM-COMM-001/004: addressing, validation, dedup, replies resolve requests.
func TestSendFetchReply(t *testing.T) {
	f := newFx(t)
	opFrom := From{Kind: "operator", ID: "usr_op", Label: "Op"}
	for _, in := range []SendInput{
		{To: "everyone", Subject: "x"}, {To: "role:Bad Role", Subject: "x"}, {To: "run:nope", Subject: "x"}, {To: "control"},
		{To: "control", Subject: "x", Kind: "shout"}, {To: "control", Subject: "x", Kind: "reply"},
	} {
		_, _, err := f.svc.Send(f.ctx, op, "spc_a", opFrom, in)
		code(t, err, apperr.CodeInvalid)
	}
	_, _, err := f.svc.Send(f.ctx, op, "spc_a", opFrom, SendInput{To: "run:run_01cccccccccccccccccccccccc", Subject: "x"})
	code(t, err, apperr.CodeInvalid) // not a run of this space

	req, created, err := f.svc.Send(f.ctx, op, "spc_a", opFrom, SendInput{To: "control", Kind: "request", Subject: "Status?", CorrelationID: "c-1", DedupKey: "k"})
	must(t, err)
	again, created2, err := f.svc.Send(f.ctx, op, "spc_a", opFrom, SendInput{To: "control", Kind: "request", Subject: "Status?", DedupKey: "k"})
	must(t, err)
	if !created || created2 || again.ID != req.ID || req.State != Stored {
		t.Fatalf("dedup: %v %v %+v", created, created2, again)
	}
	_, _, err = f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: wrkRun}, SendInput{To: "role:implementor", Subject: "to my own role"})
	must(t, err)

	// The worker does not see control's mail, nor its own broadcast; control sees the request.
	in, err := f.svc.Fetch(f.ctx, wrk)
	must(t, err)
	if len(in.Messages) != 0 {
		t.Fatalf("worker inbox %+v", in.Messages)
	}
	in, err = f.svc.Fetch(f.ctx, ctrl)
	must(t, err)
	if len(in.Messages) != 1 || in.Messages[0].State != Available {
		t.Fatalf("control inbox %+v", in.Messages)
	}
	got, _ := f.svc.Get(f.ctx, "spc_a", req.ID)
	if got.State != Available || got.DeliveredVia != "mcp_fetch" {
		t.Fatalf("after fetch %+v", got)
	}
	// A reply from control resolves the request and keeps the correlation.
	rep, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: ctrlRun}, SendInput{To: "operators", Kind: "reply", Subject: "Re: Status?", ReplyTo: req.ID})
	must(t, err)
	got, _ = f.svc.Get(f.ctx, "spc_a", req.ID)
	if got.State != Resolved || rep.CorrelationID != "c-1" {
		t.Fatalf("reply %+v / %+v", got, rep)
	}
	_, _, err = f.svc.Send(f.ctx, op, "spc_a", opFrom, SendInput{To: "control", Kind: "reply", Subject: "x", ReplyTo: "msg_nope"})
	code(t, err, apperr.CodeInvalid)
	n, err := f.svc.OperatorPending(f.ctx, "spc_a")
	must(t, err)
	if n != 1 {
		t.Fatalf("operators pending %d", n)
	}
	l, err := f.svc.List(f.ctx, "spc_a", 0)
	must(t, err)
	if len(l) != 3 {
		t.Fatalf("list %d", len(l))
	}
	_, err = f.svc.Get(f.ctx, "spc_b", req.ID)
	code(t, err, apperr.CodeNotFound)
}

// SM-COMM-002: acknowledgement only by a recipient, explicitly; operators acknowledge only operator mail.
func TestAcknowledge(t *testing.T) {
	f := newFx(t)
	m, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "role:implementor", Subject: "Heads up"})
	must(t, err)
	code(t, f.svc.AckRun(f.ctx, op, ctrl, m.ID), apperr.CodeForbidden)
	must(t, f.svc.AckRun(f.ctx, op, wrk, m.ID))
	got, _ := f.svc.Get(f.ctx, "spc_a", m.ID)
	if got.State != Acknowledged || got.AcknowledgedBy != wrkRun || got.AvailableAt == nil {
		t.Fatalf("ack %+v", got)
	}
	code(t, f.svc.AckRun(f.ctx, op, wrk, m.ID), apperr.CodeConflict)
	code(t, f.svc.AckRun(f.ctx, op, wrk, "msg_nope"), apperr.CodeNotFound)
	_, err = f.svc.AckOperator(f.ctx, op, "spc_a", m.ID, 0)
	code(t, err, apperr.CodeForbidden)
	toOps, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: wrkRun}, SendInput{To: "operators", Subject: "Need a key"})
	must(t, err)
	acked, err := f.svc.AckOperator(f.ctx, op, "spc_a", toOps.ID, 0)
	must(t, err)
	if acked.State != Acknowledged {
		t.Fatalf("operator ack %+v", acked)
	}
	res, err := f.svc.Resolve(f.ctx, op, "spc_a", toOps.ID, "added", 0)
	must(t, err)
	if res.State != Resolved || res.Resolution != "added" {
		t.Fatalf("resolve %+v", res)
	}
	_, err = f.svc.Resolve(f.ctx, op, "spc_a", toOps.ID, "again", 0)
	code(t, err, apperr.CodeConflict)
	code(t, f.svc.AckRun(f.ctx, op, wrk, "hnt_nope"), apperr.CodeNotFound)
}

// A notice transaction that fails on SQLITE_BUSY runs again from the start. The first attempt queued a notice into a
// working turn (marking it in flight) and then failed to commit; another writer noticed the message meanwhile, so the
// attempt that commits has nothing to notice. The caller must not be told that a notice was sent, and no notice may be
// left in flight for a command that never committed.
func TestNotifyBusyRetryDropsStaleMark(t *testing.T) {
	var (
		f       *fx
		armed   bool // the faults start after the fixtures are written
		commits int
	)
	f = newFx(t,
		storetest.WithCommitFault(func() error {
			if !armed {
				return nil
			}
			commits++
			if commits == 1 {
				return store.ErrBusy
			}
			return nil
		}),
		storetest.WithBusyRetry(func() {
			if !armed {
				return
			}
			armed = false // the fixture write below is not a commit under test
			f.exec(fmt.Sprintf(`UPDATE messages SET noticed_at = %d WHERE state = 'stored'`, micros(f.clk.Now()).Int64))
			armed = true
		}),
	)
	_, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "role:implementor", Subject: "Hi", Body: "x"})
	must(t, err)
	armed = true
	runs, err := f.s.R().ListNoticeCandidates(f.ctx)
	must(t, err)
	var row db.ListNoticeCandidatesRow
	found := false
	for _, r := range runs {
		if r.ID == wrkRun {
			row, found = r, true
		}
	}
	if !found {
		t.Fatal("the implementor run is not a notice candidate")
	}
	sent, err := f.n.notify(f.ctx, row, f.clk.Now(), true)
	must(t, err)
	if commits != 2 {
		t.Fatalf("commit attempts %d, want the busy one and one retry", commits)
	}
	if sent != "" {
		t.Fatalf("notify reports command %q from the attempt that was rolled back", sent)
	}
	f.n.mu.Lock()
	_, inFlight := f.n.queued[wrkRun]
	f.n.mu.Unlock()
	if inFlight {
		t.Fatal("a notice is left in flight for the command of the rolled-back attempt")
	}
}

// SM-COMM-003: the notifier types a content-free notice into idle recipients only, throttles, retries later, and an
// accepted notice makes the items available. Human responses for the requester ride the same path.
func TestNotifier(t *testing.T) {
	f := newFx(t)
	m, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "role:implementor", Subject: "Secret plan", Body: "do X"})
	must(t, err)
	_, _, err = f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "control", Subject: "For control"})
	must(t, err)
	f.exec(`INSERT INTO human_actions (id, space_id, type, title, requester_kind, requester_run, rank, status, outcome, created_at, created_by, updated_at)
	        VALUES ('hum_1', 'spc_a', 'question', 'Which?', 'agent', '`+wrkRun+`', 1, 'resolved', 'answered', 0, 't', 0)`,
		`INSERT INTO human_notifications (id, action_id, space_id, target_run, kind, created_at) VALUES ('hnt_1', 'hum_1', 'spc_a', '`+wrkRun+`', 'resolved', 0)`)

	must(t, f.n.Sweep(f.ctx))
	if f.q.count(wrkRun) != 1 || f.q.count(ctrlRun) != 0 { // control is working: no notice
		t.Fatalf("notices %+v", f.q.notices)
	}
	text := f.q.notices[wrkRun][0]
	if !strings.Contains(text, "1 new message and 1 human response") || strings.Contains(text, "Secret plan") || strings.Contains(text, "do X") {
		t.Fatalf("notice text %q", text)
	}
	// Throttled within a minute, and nothing is due before the retry interval.
	must(t, f.n.Sweep(f.ctx))
	f.clk.Advance(2 * time.Minute)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(wrkRun) != 1 {
		t.Fatalf("re-noticed too early: %d", f.q.count(wrkRun))
	}
	// A refused notice changes nothing; an accepted one makes the items available.
	cmd := ""
	must(t, f.s.W().TxNamed(f.ctx, "q", func(tx *store.Tx) error {
		row, err := tx.Q.GetMessage(f.ctx, m.ID)
		cmd = row.NoticeCommand
		return err
	}))
	ack := func(result string) {
		must(t, f.s.W().TxNamed(f.ctx, "ack", func(tx *store.Tx) error { return f.n.OnCommandAck(f.ctx, tx, cmd, result, "") }))
	}
	ack(proto.AckRejected)
	if got, _ := f.svc.Get(f.ctx, "spc_a", m.ID); got.State != Stored {
		t.Fatalf("after refusal %+v", got)
	}
	// The refused items are due again at once (the next idle report retries), not after the retry interval.
	must(t, f.s.W().TxNamed(f.ctx, "q", func(tx *store.Tx) error {
		row, err := tx.Q.GetMessage(f.ctx, m.ID)
		if err == nil && (row.NoticedAt.Valid || !due(row.NoticedAt, f.clk.Now())) {
			t.Fatalf("a refused notice is not due again: %+v", row.NoticedAt)
		}
		return err
	}))
	ack(proto.AckAccepted)
	if got, _ := f.svc.Get(f.ctx, "spc_a", m.ID); got.State != Available || got.DeliveredVia != "terminal_notice" {
		t.Fatalf("after acceptance %+v", got)
	}
	// After the retry interval, control (now idle) gets its notice; the worker has nothing new due.
	f.exec(`UPDATE runs SET status = 'done' WHERE id = '` + ctrlRun + `'`)
	f.clk.Advance(5 * time.Minute)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != 1 {
		t.Fatalf("control notices %d", f.q.count(ctrlRun))
	}
	// The worker reads and acknowledges the human response through its tools.
	in, err := f.svc.Fetch(f.ctx, wrk)
	must(t, err)
	if len(in.Human) != 1 || in.Human[0].Outcome != "answered" {
		t.Fatalf("human responses %+v", in.Human)
	}
	must(t, f.svc.AckRun(f.ctx, op, wrk, "hnt_1"))
	if in, _ := f.svc.Fetch(f.ctx, wrk); len(in.Human) != 0 {
		t.Fatalf("acknowledged response still listed: %+v", in.Human)
	}
	f.n.Kick()
	f.n.Kick() // never blocks
}

// SM-COMM-003: a message an earlier control saw but never acknowledged (its notice was typed, then the run ended, for
// example because its account was refused) is noticed once to the control that replaces it; a refused notice is tried
// again, and nothing is noticed twice to the same run.
func TestNotifierNewRunInheritsUnacknowledged(t *testing.T) {
	f := newFx(t)
	f.exec(`UPDATE runs SET status = 'idle' WHERE id = '` + ctrlRun + `'`)
	m, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "system", Label: "SpaceMan"}, SendInput{To: "control", Kind: "notification", Subject: "New inbox item"})
	must(t, err)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != 1 {
		t.Fatalf("first control notices %d", f.q.count(ctrlRun))
	}
	noticeCmd := func() (cmd string) {
		must(t, f.s.W().TxNamed(f.ctx, "q", func(tx *store.Tx) error {
			row, err := tx.Q.GetMessage(f.ctx, m.ID)
			cmd = row.NoticeCommand
			return err
		}))
		return cmd
	}
	ack := func(cmd, result string) {
		must(t, f.s.W().TxNamed(f.ctx, "ack", func(tx *store.Tx) error { return f.n.OnCommandAck(f.ctx, tx, cmd, result, "") }))
	}
	ack(noticeCmd(), proto.AckAccepted)
	if got, _ := f.svc.Get(f.ctx, "spc_a", m.ID); got.State != Available {
		t.Fatalf("after acceptance %+v", got)
	}

	// The first control ends without reading it; a new one starts later and is idle at its prompt.
	f.clk.Advance(10 * time.Second)
	const ctrl2 = "run_01cccccccccccccccccccccccc"
	at := f.clk.Now().UnixMicro()
	f.exec(`UPDATE runs SET desired = 'stopped', observed = 'exited' WHERE id = '`+ctrlRun+`'`,
		fmt.Sprintf(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at, started_at)
		 VALUES ('%s', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_c2', 'running', 'running', 'idle', '{}', %d, 't', %d, %d)`, ctrl2, at, at, at))
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrl2) != 1 || !strings.Contains(f.q.notices[ctrl2][0], "1 new message") {
		t.Fatalf("new control notices %+v", f.q.notices)
	}
	// A refused notice is tried again at the next sweep.
	ack(noticeCmd(), proto.AckRejected)
	f.clk.Advance(2 * time.Minute)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrl2) != 2 {
		t.Fatalf("refused notice not retried: %d", f.q.count(ctrl2))
	}
	// Once typed into this run, it is not noticed to it again, however long it stays unacknowledged.
	ack(noticeCmd(), proto.AckAccepted)
	f.clk.Advance(30 * time.Minute)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrl2) != 2 {
		t.Fatalf("noticed twice to the same run: %d", f.q.count(ctrl2))
	}
}

// The messaging tools enforce sender and recipient identity from the run credential.
func TestToolsAttachmentIDs(t *testing.T) {
	f := newFx(t)
	f.exec(`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_b', 'bbb', 'B', 'nod_1', 'active', 'b', 0, 't', 0)`)
	att := attachments.New(f.s, attachments.NewLocal(t.TempDir()), audit.NewWriter(f.kr), attachments.Options{MaxBytes: 1 << 20, QuotaBytes: 8 << 20, Clock: f.clk})
	up := func(space, name string) *attachments.Attachment {
		a, err := att.Upload(f.ctx, audit.System, space, name, strings.NewReader("content of "+name))
		must(t, err)
		return a
	}
	mine, other := up("spc_a", "a.txt"), up("spc_b", "b.txt")
	r := agenttools.New(agenttools.Deps{Extra: []func(*agenttools.Registry){Tools(f.svc)}})
	pc := &fleet.RunPrincipal{RunID: ctrlRun, SpaceID: "spc_a", Kind: "control", Role: "control"}
	pw := &fleet.RunPrincipal{RunID: wrkRun, SpaceID: "spc_a", Kind: "worker", Role: "implementor"}
	call := func(p *fleet.RunPrincipal, tool string, args any, out any) error {
		b, _ := json.Marshal(args)
		raw, err := r.Dispatch(f.ctx, p, tool, b)
		if err == nil && out != nil {
			must(t, json.Unmarshal(raw, out))
		}
		return err
	}
	var sent, rep Message
	must(t, call(pw, "spaceman_message_send", map[string]any{"to": "control", "subject": "see", "request": true,
		"attachment_ids": []string{attachments.URIScheme + mine.ID}}, &sent))
	got, err := f.svc.Get(f.ctx, "spc_a", sent.ID)
	must(t, err)
	if len(got.Attachments) != 1 || got.Attachments[0].ID != mine.ID {
		t.Fatalf("sent attachments %+v", got.Attachments)
	}
	must(t, call(pc, "spaceman_message_reply", map[string]any{"view": "full", "message_id": sent.ID, "body": "ok", "attachment_ids": []string{mine.ID}}, &rep))
	got, err = f.svc.Get(f.ctx, "spc_a", rep.ID)
	must(t, err)
	if len(got.Attachments) != 1 {
		t.Fatalf("reply attachments %+v", got.Attachments)
	}
	var inbox Inbox
	must(t, call(pw, "spaceman_messages", nil, &inbox))
	if len(inbox.Messages) != 1 || len(inbox.Messages[0].Attachments) != 1 || inbox.Messages[0].Attachments[0].ID != mine.ID {
		t.Fatalf("spaceman_messages attachments %+v", inbox)
	}
	code(t, call(pc, "spaceman_message_reply", map[string]any{"message_id": sent.ID, "body": "x", "attachment_ids": []string{other.ID}}, nil), apperr.CodeInvalid)
	code(t, call(pw, "spaceman_message_send", map[string]any{"to": "control", "subject": "x", "attachment_ids": []string{other.ID}}, nil), apperr.CodeInvalid)
	many := make([]string, 21)
	for i := range many {
		many[i] = mine.ID
	}
	code(t, call(pw, "spaceman_message_send", map[string]any{"to": "control", "subject": "x", "attachment_ids": many}, nil), apperr.CodeInvalid)
}

// A run cannot unhide a file only a response it may not read refers to by attaching it to a message: the refusal reads as an
// unknown attachment's.
func TestToolsRefuseHiddenAttachment(t *testing.T) {
	f := newFx(t)
	att := attachments.New(f.s, attachments.NewLocal(t.TempDir()), audit.NewWriter(f.kr), attachments.Options{MaxBytes: 1 << 20, QuotaBytes: 8 << 20, Clock: f.clk})
	hum := human.New(f.s, audit.NewWriter(f.kr), changefeed.New(nil), f.clk)
	a, err := att.Upload(f.ctx, audit.System, "spc_a", "secret.txt", strings.NewReader("secret"))
	must(t, err)
	act, _, err := hum.Create(f.ctx, audit.System, "spc_a", human.CreateInput{Type: human.TypeQuestion, Title: "Which?",
		Requester: human.Requester{Kind: "agent", ID: "ins_w", Role: "implementor", Run: wrkRun, Label: "w"}})
	must(t, err)
	_, err = hum.Respond(f.ctx, audit.System, "spc_a", act.ID, 0, human.RespondInput{Outcome: "answered", Response: human.Response{Answer: "x"}, AttachmentIDs: []string{a.ID}})
	must(t, err)

	r := agenttools.New(agenttools.Deps{Human: hum, Attachments: att, Queue: queue.New(f.s, audit.NewWriter(f.kr), changefeed.New(nil)),
		Extra: []func(*agenttools.Registry){Tools(f.svc)}})
	stranger := &fleet.RunPrincipal{RunID: "run_01cccccccccccccccccccccccc", SpaceID: "spc_a", Kind: "worker", Role: "implementor", InstanceID: "ins_x"}
	send := func(p *fleet.RunPrincipal, id string) error {
		b, _ := json.Marshal(map[string]any{"to": "control", "subject": "x", "attachment_ids": []string{id}})
		_, err := r.Dispatch(f.ctx, p, "spaceman_message_send", b)
		return err
	}
	err = send(stranger, a.ID)
	code(t, err, apperr.CodeInvalid)
	if want := send(stranger, "att_missing"); strings.ReplaceAll(err.Error(), a.ID, "X") != strings.ReplaceAll(want.Error(), "att_missing", "X") {
		t.Fatalf("hidden refusal %q differs from unknown %q", err, want)
	}
	wrkP := &fleet.RunPrincipal{RunID: wrkRun, SpaceID: "spc_a", Kind: "worker", Role: "implementor", InstanceID: "ins_w"}

	// message_reply: the stranger is a recipient (its role), so only the attachment check can refuse it.
	orig, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: ctrlRun}, SendInput{To: "role:implementor", Subject: "Status?"})
	must(t, err)
	reply := func(p *fleet.RunPrincipal, id string) error {
		b, _ := json.Marshal(map[string]any{"message_id": orig.ID, "body": "x", "attachment_ids": []string{id}})
		_, err := r.Dispatch(f.ctx, p, "spaceman_message_reply", b)
		return err
	}
	code(t, reply(stranger, a.ID), apperr.CodeInvalid)
	if strings.ReplaceAll(reply(stranger, a.ID).Error(), a.ID, "X") != strings.ReplaceAll(reply(stranger, "att_missing").Error(), "att_missing", "X") {
		t.Fatal("message_reply: hidden refusal differs from an unknown attachment's")
	}
	must(t, reply(wrkP, a.ID)) // the requester reads it, so it may reply with it

	// task_create is control's, and control sees every file: the spaceman:// form of an attachment reaches the task only
	// through RunAttachmentIDs, so a hidden file is accepted for control and must be on the task.
	ctrlP := &fleet.RunPrincipal{RunID: ctrlRun, SpaceID: "spc_a", Kind: "control", Role: "control", InstanceID: "ins_c"}
	call := func(p *fleet.RunPrincipal, tool string, args map[string]any, out any) error {
		b, _ := json.Marshal(args)
		raw, err := r.Dispatch(f.ctx, p, tool, b)
		if err == nil && out != nil {
			must(t, json.Unmarshal(raw, out))
		}
		return err
	}
	var task queue.Task
	must(t, call(ctrlP, "spaceman_task_create", map[string]any{"view": "full", "title": "With a hidden file", "attachment_ids": []string{attachments.URIScheme + a.ID}}, &task))
	var got queue.Task
	must(t, call(ctrlP, "spaceman_task_get", map[string]any{"task_id": task.ID}, &got))
	if len(got.Attachments) != 1 || got.Attachments[0].ID != a.ID {
		t.Fatalf("task attachments %+v", got.Attachments)
	}

	// A comment's file is hidden from a run its action is unrelated to. Once the comment is deleted, its reference is
	// orphaned, and the file stays hidden.
	c, err := att.Upload(f.ctx, audit.System, "spc_a", "note.txt", strings.NewReader("note"))
	must(t, err)
	_, err = hum.Comment(f.ctx, audit.System, "spc_a", act.ID, human.CommentInput{Body: "see the file", AttachmentIDs: []string{c.ID}})
	must(t, err)
	code(t, send(stranger, c.ID), apperr.CodeInvalid)
	must(t, f.s.W().TxNamed(f.ctx, "orphan-comment", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(f.ctx, `DELETE FROM human_comments WHERE action_id = ?`, act.ID)
		return err
	}))
	if hidden, err := hum.AttachmentHidden(f.ctx, "spc_a", human.Viewer{RunID: "run_01cccccccccccccccccccccccc", InstanceID: "ins_x"}, c.ID); err != nil || !hidden {
		t.Fatalf("a file left with a deleted comment's orphaned reference: hidden %v, %v", hidden, err)
	}
	code(t, send(stranger, c.ID), apperr.CodeInvalid)
	// The requester may still attach it (a file's own references never hide it from its requester).
	must(t, send(wrkP, a.ID))
}

// spaceman_messages returns the first unacknowledged messages, marks only those delivered, and has no cursor: acknowledging
// what was handled and calling again reaches the rest, however many there are.
func TestMessagesToolPagesByAcknowledging(t *testing.T) {
	f := newFx(t)
	r := agenttools.New(agenttools.Deps{Extra: []func(*agenttools.Registry){Tools(f.svc)}})
	pc := &fleet.RunPrincipal{RunID: ctrlRun, SpaceID: "spc_a", Kind: "control", Role: "control"}
	pw := &fleet.RunPrincipal{RunID: wrkRun, SpaceID: "spc_a", Kind: "worker", Role: "implementor"}
	call := func(p *fleet.RunPrincipal, tool string, args any, out any) error {
		b, _ := json.Marshal(args)
		raw, err := r.Dispatch(f.ctx, p, tool, b)
		if err == nil && out != nil {
			must(t, json.Unmarshal(raw, out))
		}
		return err
	}
	type page struct {
		Messages []map[string]any `json:"messages"`
		More     bool             `json:"more"`
		Cursor   string           `json:"next_cursor"`
	}
	var empty page
	must(t, call(pc, "spaceman_messages", map[string]any{"fields": []string{"body", "state"}}, &empty)) // known fields, no rows
	if len(empty.Messages) != 0 || empty.More {
		t.Fatalf("empty inbox %+v", empty)
	}
	sent := map[string]bool{}
	for i := range 5 {
		var m Message
		must(t, call(pw, "spaceman_message_send", map[string]any{"view": "full", "to": "control", "subject": fmt.Sprintf("m%d", i)}, &m))
		sent[m.ID] = true
	}
	seen := map[string]bool{}
	for round, want := range []int{2, 2, 1} {
		var pg page
		must(t, call(pc, "spaceman_messages", map[string]any{"limit": 2}, &pg))
		if len(pg.Messages) != want || pg.More != (round < 2) || pg.Cursor != "" {
			t.Fatalf("round %d: %d messages, more %v, cursor %q", round, len(pg.Messages), pg.More, pg.Cursor)
		}
		for _, m := range pg.Messages {
			id := m["id"].(string)
			if seen[id] || !sent[id] {
				t.Fatalf("round %d: %s repeated or foreign", round, id)
			}
			seen[id] = true
		}
		// Only the returned messages count as delivered; the rest are still waiting to be noticed.
		stored := 0
		for id := range sent {
			if got, _ := f.svc.Get(f.ctx, "spc_a", id); got.State == Stored {
				stored++
			}
		}
		if stored != 5-len(seen) {
			t.Fatalf("round %d: %d stored, want %d", round, stored, 5-len(seen))
		}
		for _, m := range pg.Messages {
			must(t, call(pc, "spaceman_message_ack", map[string]any{"id": m["id"]}, nil))
		}
	}
	code(t, call(pc, "spaceman_messages", map[string]any{"limit": -1}, nil), apperr.CodeInvalid)
	code(t, call(pc, "spaceman_messages", map[string]any{"fields": []string{"nope"}}, nil), apperr.CodeInvalid)
}

func TestTools(t *testing.T) {
	f := newFx(t)
	r := agenttools.New(agenttools.Deps{Extra: []func(*agenttools.Registry){Tools(f.svc)}})
	pc := &fleet.RunPrincipal{RunID: ctrlRun, SpaceID: "spc_a", Kind: "control", Role: "control"}
	pw := &fleet.RunPrincipal{RunID: wrkRun, SpaceID: "spc_a", Kind: "worker", Role: "implementor"}
	call := func(p *fleet.RunPrincipal, tool string, args any, out any) error {
		b, _ := json.Marshal(args)
		raw, err := r.Dispatch(f.ctx, p, tool, b)
		if err == nil && out != nil {
			must(t, json.Unmarshal(raw, out))
		}
		return err
	}
	var req Message
	must(t, call(pw, "spaceman_message_send", map[string]any{"view": "full", "to": "control", "subject": "Can I touch the schema?", "request": true}, &req))
	if req.FromKind != "run" || req.FromID != wrkRun || req.Kind != "request" {
		t.Fatalf("sent %+v", req)
	}
	var in Inbox
	must(t, call(pc, "spaceman_messages", nil, &in))
	if len(in.Messages) != 1 {
		t.Fatalf("control inbox %+v", in)
	}
	code(t, call(pw, "spaceman_message_ack", map[string]any{"id": req.ID}, nil), apperr.CodeForbidden)
	must(t, call(pc, "spaceman_message_ack", map[string]any{"id": req.ID}, nil))
	var rep Message
	must(t, call(pc, "spaceman_message_reply", map[string]any{"view": "full", "message_id": req.ID, "body": "Yes, behind a flag."}, &rep))
	if rep.ToKind != "run" || rep.ToID != wrkRun {
		t.Fatalf("reply %+v", rep)
	}
	if got, _ := f.svc.Get(f.ctx, "spc_a", req.ID); got.State != Resolved {
		t.Fatalf("request not resolved: %+v", got)
	}
	must(t, call(pw, "spaceman_messages", nil, &in))
	if len(in.Messages) != 1 || in.Messages[0].Body != "Yes, behind a flag." {
		t.Fatalf("worker inbox %+v", in)
	}
	var other Message
	must(t, call(pc, "spaceman_message_send", map[string]any{"view": "full", "to": "operators", "subject": "FYI"}, &other))
	code(t, call(pw, "spaceman_message_resolve", map[string]any{"message_id": other.ID}, nil), apperr.CodeForbidden)
	// Security review SR-L05: a run that is not a recipient cannot reply to (and so resolve) another's request.
	var opsReq Message
	must(t, call(pc, "spaceman_message_send", map[string]any{"view": "full", "to": "operators", "subject": "May I deploy?", "request": true}, &opsReq))
	code(t, call(pw, "spaceman_message_reply", map[string]any{"message_id": opsReq.ID, "body": "sure"}, nil), apperr.CodeForbidden)
	if got, _ := f.svc.Get(f.ctx, "spc_a", opsReq.ID); got.State == Resolved {
		t.Fatal("a non-recipient's reply resolved the request")
	}
	must(t, call(pc, "spaceman_message_resolve", map[string]any{"message_id": other.ID, "resolution": "obsolete"}, nil))
	sys, _, err := f.svc.Send(f.ctx, audit.System, "spc_a", From{Kind: "system"}, SendInput{To: "control", Kind: "notification", Subject: "New inbox item"})
	must(t, err)
	code(t, call(pc, "spaceman_message_reply", map[string]any{"message_id": sys.ID, "body": "ok"}, nil), apperr.CodeInvalid)
}

// SM-HUM-009: a human response reaches only its target: the run it is routed to, or the space's control. Another run of
// the same role, a run of another role, and control of another space never see it, cannot acknowledge it, and get no
// notice for it. With wake off it is not typed into the terminal but can still be read.
func TestHumanResponsesReachOnlyTheirTarget(t *testing.T) {
	f := newFx(t)
	const (
		peerRun  = "run_01cccccccccccccccccccccccc"
		otherRun = "run_01dddddddddddddddddddddddd"
		farCtrl  = "run_01eeeeeeeeeeeeeeeeeeeeeeee"
	)
	f.exec(
		`INSERT INTO spaces (id, slug, name, node_id, state, workdir, created_at, created_by, updated_at) VALUES ('spc_b', 'bbb', 'B', 'nod_1', 'active', 'b', 0, 't', 0)`,
		`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at)
		 VALUES ('`+peerRun+`', 'spc_a', 'nod_1', 1, 'worker', 'implementor', 'codex', 'ins_p', 'running', 'running', 'idle', '{}', 0, 't', 0)`,
		`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at)
		 VALUES ('`+otherRun+`', 'spc_a', 'nod_1', 1, 'worker', 'reviewer', 'codex', 'ins_o', 'running', 'running', 'idle', '{}', 0, 't', 0)`,
		`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at)
		 VALUES ('`+farCtrl+`', 'spc_b', 'nod_1', 1, 'control', 'control', 'codex', 'ins_f', 'running', 'running', 'idle', '{}', 0, 't', 0)`,
		`UPDATE runs SET status = 'idle' WHERE id = '`+ctrlRun+`'`,
		`INSERT INTO human_actions (id, space_id, type, title, requester_kind, requester_run, requester_role, rank, status, outcome, created_at, created_by, updated_at)
		 VALUES ('hum_1', 'spc_a', 'question', 'Which?', 'agent', '`+wrkRun+`', 'implementor', 1, 'resolved', 'answered', 0, 't', 0)`,
		`INSERT INTO human_actions (id, space_id, type, title, requester_kind, requester_run, requester_role, rank, status, outcome, created_at, created_by, updated_at)
		 VALUES ('hum_2', 'spc_a', 'question', 'Gone?', 'agent', 'run_gone', 'implementor', 2, 'resolved', 'answered', 0, 't', 0)`,
		`INSERT INTO human_actions (id, space_id, type, title, requester_kind, requester_run, requester_role, rank, status, outcome, created_at, created_by, updated_at)
		 VALUES ('hum_3', 'spc_a', 'todo', 'Quiet', 'agent', '`+otherRun+`', 'reviewer', 3, 'resolved', 'completed', 0, 't', 0)`,
		`INSERT INTO human_notifications (id, action_id, space_id, target_kind, target_run, kind, created_at) VALUES ('hnt_1', 'hum_1', 'spc_a', 'run', '`+wrkRun+`', 'resolved', 0)`,
		`INSERT INTO human_notifications (id, action_id, space_id, target_kind, target_run, original_run, routed_from, route_reason, kind, created_at)
		 VALUES ('hnt_2', 'hum_2', 'spc_a', 'control', '', 'run_gone', 'run:run_gone', 'requester_ended', 'resolved', 0)`,
		`INSERT INTO human_notifications (id, action_id, space_id, target_kind, target_run, wake, kind, created_at) VALUES ('hnt_3', 'hum_3', 'spc_a', 'run', '`+otherRun+`', 0, 'resolved', 0)`,
		`INSERT INTO human_notifications (id, action_id, space_id, target_kind, target_run, kind, created_at) VALUES ('hnt_4', 'hum_1', 'spc_a', 'operators', '', 'resolved', 0)`,
	)
	ids := func(rc Recipient) (out []string) {
		in, err := f.svc.Fetch(f.ctx, rc)
		must(t, err)
		for _, h := range in.Human {
			out = append(out, h.ID)
		}
		return out
	}
	peer := Recipient{SpaceID: "spc_a", RunID: peerRun, Role: "implementor"}
	other := Recipient{SpaceID: "spc_a", RunID: otherRun, Role: "reviewer"}
	far := Recipient{SpaceID: "spc_b", RunID: farCtrl, Role: "control", Control: true}

	must(t, f.n.Sweep(f.ctx))
	if f.q.count(wrkRun) != 1 || f.q.count(ctrlRun) != 1 || f.q.count(peerRun) != 0 || f.q.count(otherRun) != 0 || f.q.count(farCtrl) != 0 {
		t.Fatalf("notices %+v", f.q.notices)
	}
	for name, c := range map[string]struct {
		rc   Recipient
		want string
	}{"requester": {wrk, "hnt_1"}, "control": {ctrl, "hnt_2"}, "same role": {peer, ""}, "quiet target": {other, "hnt_3"}, "other space control": {far, ""}} {
		if got := strings.Join(ids(c.rc), ","); got != c.want {
			t.Errorf("%s sees %q, want %q", name, got, c.want)
		}
	}
	in, _ := f.svc.Fetch(f.ctx, ctrl)
	if h := in.Human[0]; h.OriginalRun != "run_gone" || h.RouteReason != "requester_ended" || h.RequesterRole != "implementor" {
		t.Fatalf("provenance %+v", h)
	}
	code(t, f.svc.AckRun(f.ctx, op, peer, "hnt_1"), apperr.CodeNotFound)
	code(t, f.svc.AckRun(f.ctx, op, far, "hnt_2"), apperr.CodeNotFound)
	code(t, f.svc.AckRun(f.ctx, op, ctrl, "hnt_4"), apperr.CodeNotFound) // undeliverable: for people, not agents
	must(t, f.svc.AckRun(f.ctx, op, ctrl, "hnt_2"))
	must(t, f.svc.AckRun(f.ctx, op, wrk, "hnt_1"))
}

// ADR-0056: the sweep asks for control in an active space with an unseen control item and no live control; Waiting
// reports what a run has not been shown yet.
func TestControlWantedAndWaiting(t *testing.T) {
	f := newFx(t)
	var wanted []string
	f.n.ControlWanted = func(_ context.Context, spaceID string) { wanted = append(wanted, spaceID) }
	m, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "system", Label: "SpaceMan"}, SendInput{To: "control", Kind: "notification", Subject: "New task"})
	must(t, err)
	if w, err := f.svc.Waiting(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true}, time.Time{}); err != nil || !w {
		t.Fatalf("stored message not waiting: %v %v", w, err)
	}
	if w, _ := f.svc.Waiting(f.ctx, Recipient{SpaceID: "spc_a", RunID: wrkRun, Role: "implementor", Control: false}, time.Time{}); w {
		t.Fatal("a control message waits for a worker")
	}
	must(t, f.n.Sweep(f.ctx))
	if len(wanted) != 0 {
		t.Fatalf("control asked for while one is live: %v", wanted)
	}
	// No live control: the sweep asks for one; a paused space does not.
	f.exec(`UPDATE runs SET desired = 'stopped', observed = 'exited' WHERE id = '` + ctrlRun + `'`)
	must(t, f.n.Sweep(f.ctx))
	if len(wanted) != 1 || wanted[0] != "spc_a" {
		t.Fatalf("wanted %v", wanted)
	}
	f.exec(`UPDATE spaces SET state = 'paused' WHERE id = 'spc_a'`)
	must(t, f.n.Sweep(f.ctx))
	if len(wanted) != 1 {
		t.Fatalf("control asked for in a paused space: %v", wanted)
	}
	// Once seen (available), it no longer waits and no longer asks for control.
	f.exec(`UPDATE spaces SET state = 'active' WHERE id = 'spc_a'`, `UPDATE messages SET state = 'available' WHERE id = '`+m.ID+`'`)
	must(t, f.n.Sweep(f.ctx))
	if w, _ := f.svc.Waiting(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true}, time.Time{}); w || len(wanted) != 1 {
		t.Fatalf("a seen message: waiting %v, wanted %v", w, wanted)
	}
	// A human response that wakes control and was never noticed waits too.
	f.exec(`INSERT INTO human_actions (id, space_id, type, title, requester_kind, requester_run, rank, status, outcome, created_at, created_by, updated_at)
	        VALUES ('hum_2', 'spc_a', 'question', 'Which?', 'agent', '`+ctrlRun+`', 1, 'resolved', 'answered', 0, 't', 0)`,
		`INSERT INTO human_notifications (id, action_id, space_id, target_kind, kind, created_at) VALUES ('hnt_2', 'hum_2', 'spc_a', 'control', 'resolved', 0)`)
	if w, _ := f.svc.Waiting(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true}, time.Time{}); !w {
		t.Fatal("an unnoticed human response does not wait")
	}
	must(t, f.n.Sweep(f.ctx))
	if len(wanted) != 2 {
		t.Fatalf("a human response did not ask for control: %v", wanted)
	}
}

// Waiting uses the notifier's predicate: a human response fetched before it was noticed, or whose notice was rejected
// after it was delivered, has been shown and does not wait; a pending one that is due (never noticed, or its notice was
// refused) does, and one noticed a moment ago does not.
func TestWaitingHumanResponseFollowsNoticePredicate(t *testing.T) {
	f := newFx(t)
	f.exec(`INSERT INTO human_actions (id, space_id, type, title, requester_kind, requester_run, rank, status, outcome, created_at, created_by, updated_at)
	        VALUES ('hum_w', 'spc_a', 'question', 'Which?', 'agent', '`+ctrlRun+`', 1, 'resolved', 'answered', 0, 't', 0)`,
		`INSERT INTO human_notifications (id, action_id, space_id, target_kind, kind, created_at) VALUES ('hnt_w', 'hum_w', 'spc_a', 'control', 'resolved', 0)`)
	waiting := func(label string, want bool) {
		t.Helper()
		if w, err := f.svc.Waiting(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true}, time.Time{}); err != nil || w != want {
			t.Fatalf("%s: waiting %v (%v), want %v", label, w, err, want)
		}
	}
	waiting("never noticed", true)
	nowMicros := f.clk.Now().UnixMicro()
	f.exec(fmt.Sprintf(`UPDATE human_notifications SET notice_command = 'cmd_1', noticed_at = %d WHERE id = 'hnt_w'`, nowMicros))
	waiting("noticed a moment ago", false)
	f.exec(`UPDATE human_notifications SET noticed_at = NULL WHERE id = 'hnt_w'`)
	waiting("refused notice cleared", true)
	// Fetched before it was noticed: delivered with no notice time.
	if _, err := f.svc.Fetch(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true}); err != nil {
		t.Fatal(err)
	}
	waiting("fetched before noticed", false)
	// A late reject of a notice for an item that was already delivered clears its notice time again.
	f.exec(`UPDATE human_notifications SET notice_command = 'cmd_2', noticed_at = NULL WHERE id = 'hnt_w'`)
	waiting("late reject", false)
	// The inherit case: a run that started after the response was fetched, and never saw it, still waits for it.
	since := f.clk.Now().Add(time.Hour)
	if w, err := f.svc.Waiting(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true}, since); err != nil || !w {
		t.Fatalf("inherited by a later run: waiting %v (%v), want true", w, err)
	}
	f.exec(fmt.Sprintf(`UPDATE human_notifications SET noticed_at = %d WHERE id = 'hnt_w'`, since.UnixMicro()+1))
	if w, err := f.svc.Waiting(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true}, since); err != nil || w {
		t.Fatalf("inherited and noticed by that run: waiting %v (%v), want false", w, err)
	}
}

// A version on AckOperator and Resolve is the If-Match of the API: a stale one is a precondition failure that changes
// nothing, the current one is honoured, and zero (no header) behaves as before.
func TestOperatorActionsHonourVersion(t *testing.T) {
	f := newFx(t)
	m, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: wrkRun}, SendInput{To: "operators", Subject: "Need a key"})
	must(t, err)
	cur, err := f.svc.Get(f.ctx, "spc_a", m.ID)
	must(t, err)
	_, err = f.svc.AckOperator(f.ctx, op, "spc_a", m.ID, cur.Version+1)
	code(t, err, apperr.CodePrecondition)
	_, err = f.svc.Resolve(f.ctx, op, "spc_a", m.ID, "x", cur.Version+1)
	code(t, err, apperr.CodePrecondition)
	if got, _ := f.svc.Get(f.ctx, "spc_a", m.ID); got.State != cur.State || got.Version != cur.Version {
		t.Fatalf("a refused change moved the message: %+v", got)
	}
	acked, err := f.svc.AckOperator(f.ctx, op, "spc_a", m.ID, cur.Version)
	must(t, err)
	if acked.Version != cur.Version+1 {
		t.Fatalf("ack did not bump the version: %d, want %d", acked.Version, cur.Version+1)
	}
	_, err = f.svc.Resolve(f.ctx, op, "spc_a", m.ID, "x", cur.Version) // stale after the ack bumped it
	code(t, err, apperr.CodePrecondition)
	res, err := f.svc.Resolve(f.ctx, op, "spc_a", m.ID, "done", acked.Version)
	must(t, err)
	if res.State != Resolved {
		t.Fatalf("resolve %+v", res)
	}
}

// ADR-0079 decision 3: a run waiting for its usage limit to reset gets no notices (typing would start a turn that fails
// at once); its items stay stored and are noticed once the limit clears. A refusal from the queue (the limit arrived
// after the candidates were read) is skipped quietly.
func TestNotifierHoldsNoticesForLimitWaitingRun(t *testing.T) {
	f := newFx(t)
	f.exec(`UPDATE runs SET limit_kind = 'five_hour', limit_since = 1 WHERE id = '` + wrkRun + `'`)
	m, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "role:implementor", Subject: "Next step"})
	must(t, err)
	must(t, f.n.Sweep(f.ctx))
	f.clk.Advance(10 * time.Minute)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(wrkRun) != 0 {
		t.Fatalf("a limit-waiting run was noticed: %+v", f.q.notices)
	}
	if got, _ := f.svc.Get(f.ctx, "spc_a", m.ID); got.State != Stored {
		t.Fatalf("held message %+v", got)
	}
	f.exec(`UPDATE runs SET limit_kind = '', limit_since = NULL WHERE id = '` + wrkRun + `'`)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(wrkRun) != 1 {
		t.Fatalf("after the clear: %+v", f.q.notices)
	}
}

// SM-COMM-003, ADR-0100: a control that reports working only because background tasks it started still run after its
// turn finished (status kind background) sits at its prompt and is noticed; one in the middle of a turn is not.
func TestNotifierNoticesRunWaitingOnBackgroundTasks(t *testing.T) {
	f := newFx(t)
	f.exec(`UPDATE runs SET status = 'working', status_kind = '' WHERE id = '` + ctrlRun + `'`)
	m, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: wrkRun}, SendInput{To: "control", Subject: "Ready for review"})
	must(t, err)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != 0 {
		t.Fatalf("control in the middle of a turn was noticed: %+v", f.q.notices)
	}
	f.exec(`UPDATE runs SET status_kind = 'background' WHERE id = '` + ctrlRun + `'`)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != 1 {
		t.Fatalf("control waiting on background tasks: %+v", f.q.notices)
	}
	if got, _ := f.svc.Get(f.ctx, "spc_a", m.ID); got.State != Stored {
		t.Fatalf("noticed message %+v (available only once the node accepts the notice)", got)
	}
	// Any other kind of a working run (a blocked-style kind a program sent with working) is no candidate.
	f.exec(`UPDATE runs SET status_kind = 'permission' WHERE id = '` + ctrlRun + `'`)
	f.clk.Advance(10 * time.Minute)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != 1 {
		t.Fatalf("a working run with kind permission was noticed: %+v", f.q.notices)
	}
}

// ADR-0110: with notice_while_working on, a Claude Code run in the middle of a turn (working, no kind) is noticed with
// the working flag (the node queues the notice into the turn). While the node has not answered it (no ack here), no
// other notice goes out until its turn advances, it is at its prompt again or it fetches its messages (ADR-0119: the
// answer releases it too). Off, another harness or a kind: no notice.
func TestNotifierQueuesIntoWorkingClaudeTurn(t *testing.T) {
	f := newFx(t)
	on := false
	f.n.WhileWorking = func(_ context.Context, spaceID string) bool { return on && spaceID == "spc_a" }
	f.exec(`UPDATE runs SET status = 'working', status_kind = '', harness = 'claude-code', turn = 3 WHERE id = '` + ctrlRun + `'`)
	send := func(subject string) {
		t.Helper()
		_, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: wrkRun}, SendInput{To: "control", Subject: subject})
		must(t, err)
	}
	sweep := func() { t.Helper(); f.clk.Advance(10 * time.Minute); must(t, f.n.Sweep(f.ctx)) }
	send("one")
	sweep()
	if f.q.count(ctrlRun) != 0 {
		t.Fatalf("noticed with notice_while_working off: %+v", f.q.notices)
	}
	on = true
	sweep()
	if f.q.count(ctrlRun) != 1 || !f.q.working[ctrlRun][0] {
		t.Fatalf("working Claude Code run with the switch on: %+v %+v", f.q.notices, f.q.working)
	}
	// One unanswered: neither the retry of the stored message nor a new message adds a second queued notice.
	send("two")
	sweep()
	sweep()
	if f.q.count(ctrlRun) != 1 {
		t.Fatalf("a second notice was queued into the same turn: %+v", f.q.notices)
	}
	// A later turn: the queued notice was taken; one more may go.
	f.exec(`UPDATE runs SET turn = 4 WHERE id = '` + ctrlRun + `'`)
	sweep()
	if f.q.count(ctrlRun) != 2 {
		t.Fatalf("no notice after the turn advanced: %+v", f.q.notices)
	}
	sweep()
	if f.q.count(ctrlRun) != 2 {
		t.Fatalf("a second notice in turn 4: %+v", f.q.notices)
	}
	// A fetch reads them: the next message gets a notice in the same turn.
	_, err := f.svc.Fetch(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Control: true})
	must(t, err)
	send("three")
	sweep()
	if f.q.count(ctrlRun) != 3 {
		t.Fatalf("no notice after a fetch: %+v", f.q.notices)
	}
	// At its prompt again: an ordinary notice, without the working flag.
	f.exec(`UPDATE runs SET status = 'done', turn = 5 WHERE id = '` + ctrlRun + `'`)
	sweep()
	if n := f.q.count(ctrlRun); n != 4 || f.q.working[ctrlRun][3] {
		t.Fatalf("done run: %+v %+v", f.q.notices, f.q.working)
	}
	// Other harnesses and kinds are never typed into while working.
	for _, set := range []string{"harness = 'codex', status = 'working', status_kind = '', turn = 6",
		"harness = 'claude-code', status = 'working', status_kind = 'permission', turn = 7",
		"harness = 'claude-code', status = 'blocked', status_kind = 'permission', turn = 8",
		"harness = 'claude-code', status = 'blocked', status_kind = 'dialog', turn = 9",
		"harness = 'claude-code', status = '', status_kind = '', turn = 10"} {
		f.exec(`UPDATE runs SET ` + set + ` WHERE id = '` + ctrlRun + `'`)
		send("x " + set)
		sweep()
		if f.q.count(ctrlRun) != 4 {
			t.Fatalf("noticed with %s: %+v", set, f.q.notices)
		}
	}
}

// ADR-0119 (amends ADR-0110): the one-notice-per-turn mark held back every later notice for the rest of a long turn. A
// notice the node refused (the program turned blocked, or herdr-core's if: working refused it) was never sent again
// in that turn, and once a notice was accepted, messages that arrived afterwards were not announced until the turn
// ended or the run fetched. Now the mark lasts only until the node answers: a refused notice is sent again, and each new
// batch gets its own notice, still at most one per run per minute and never while one waits for the node's answer.
func TestNotifierQueuesEachNewBatchIntoAWorkingTurn(t *testing.T) {
	f := newFx(t)
	f.n.WhileWorking = func(context.Context, string) bool { return true }
	f.exec(`UPDATE runs SET status = 'working', status_kind = '', harness = 'claude-code', turn = 3 WHERE id = '` + ctrlRun + `'`)
	send := func(subject string) {
		t.Helper()
		_, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: wrkRun}, SendInput{To: "control", Subject: subject})
		must(t, err)
	}
	sweepAfter := func(d time.Duration) { t.Helper(); f.clk.Advance(d); must(t, f.n.Sweep(f.ctx)) }
	ack := func(result string) {
		t.Helper()
		cmds := f.q.cmds[ctrlRun]
		cmd := cmds[len(cmds)-1]
		must(t, f.s.W().TxNamed(f.ctx, "ack", func(tx *store.Tx) error { return f.n.OnCommandAck(f.ctx, tx, cmd, result, "") }))
	}
	want := func(n int, why string) {
		t.Helper()
		if got := f.q.count(ctrlRun); got != n {
			t.Fatalf("%s: %d notices, want %d: %+v", why, got, n, f.q.notices)
		}
	}
	send("one")
	sweepAfter(0)
	want(1, "first batch")
	// While the node has not answered, nothing else goes out, even for a new message.
	send("two")
	sweepAfter(2 * time.Minute)
	want(1, "a notice still waits for the node")
	// The node refused it (still the same turn): the items are noticed again.
	ack(proto.AckRejected)
	sweepAfter(0)
	want(2, "after a refused notice, same turn")
	if !f.q.working[ctrlRun][1] || !strings.Contains(f.q.notices[ctrlRun][1], "2 new messages") {
		t.Fatalf("retry %q working %v", f.q.notices[ctrlRun][1], f.q.working[ctrlRun])
	}
	// Accepted: the announced items are not noticed again in the turn...
	ack(proto.AckAccepted)
	sweepAfter(2 * time.Minute)
	want(2, "nothing new after an accepted notice")
	// ...but a new batch is, in the same turn, after the minute.
	send("three")
	sweepAfter(0)
	want(3, "a new batch in the same turn")
	if !strings.HasPrefix(f.q.notices[ctrlRun][2], noticePrefix+" 1 new message ") {
		t.Fatalf("new batch notice %q", f.q.notices[ctrlRun][2])
	}
	ack(proto.AckAccepted)
	send("four")
	sweepAfter(20 * time.Second)
	want(3, "rate limit: one notice per run per minute")
	sweepAfter(41 * time.Second)
	want(4, "the next batch after the minute")
	// Never into a dialog: a blocked run or a kind gets nothing, whatever waits.
	ack(proto.AckAccepted)
	f.exec(`UPDATE runs SET status = 'blocked', status_kind = 'permission' WHERE id = '` + ctrlRun + `'`)
	send("five")
	sweepAfter(2 * time.Minute)
	want(4, "blocked at a permission prompt")
}

// The node's ack can land right after the commit that queued the notice, before Sweep returns: the one-outstanding mark
// must already be set (inside the transaction), or it would hold an answered command for the rest of the turn.
func TestNotifierAckInAfterCommitDoesNotLeaveMark(t *testing.T) {
	f := newFx(t)
	f.n.WhileWorking = func(context.Context, string) bool { return true }
	f.exec(`UPDATE runs SET status = 'working', status_kind = '', harness = 'claude-code', turn = 3 WHERE id = '` + ctrlRun + `'`)
	f.q.afterCommit = func(_ *store.Tx, cmd string) {
		must(t, f.s.W().TxNamed(f.ctx, "ack", func(tx *store.Tx) error { return f.n.OnCommandAck(f.ctx, tx, cmd, proto.AckRejected, "busy") }))
	}
	_, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: wrkRun}, SendInput{To: "control", Subject: "one"})
	must(t, err)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != 1 {
		t.Fatalf("first notice: %+v", f.q.notices)
	}
	f.n.mu.Lock()
	left := len(f.n.queued)
	f.n.mu.Unlock()
	if left != 0 {
		t.Fatalf("an answered notice left its mark: %+v", f.n.queued)
	}
	// Refused: the same items are noticed again after the minute.
	f.clk.Advance(2 * time.Minute)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != 2 {
		t.Fatalf("refused notice not retried: %+v", f.q.notices)
	}
}

// ADR-0119: a message that arrives after a notice was typed into a working turn and accepted gets a notice of its own
// in the same turn (the run had not fetched: before, nothing more went out until the turn ended).
func TestNotifierNoticesANewBatchAfterAnAcceptedNotice(t *testing.T) {
	f := newFx(t)
	f.n.WhileWorking = func(context.Context, string) bool { return true }
	f.exec(`UPDATE runs SET status = 'working', status_kind = '', harness = 'claude-code', turn = 3 WHERE id = '` + ctrlRun + `'`)
	for i, subject := range []string{"first", "second"} {
		_, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: wrkRun}, SendInput{To: "control", Subject: subject})
		must(t, err)
		f.clk.Advance(2 * time.Minute)
		must(t, f.n.Sweep(f.ctx))
		if got := f.q.count(ctrlRun); got != i+1 {
			t.Fatalf("after %q: %d notices, want %d", subject, got, i+1)
		}
		cmd := f.q.cmds[ctrlRun][i]
		must(t, f.s.W().TxNamed(f.ctx, "ack", func(tx *store.Tx) error { return f.n.OnCommandAck(f.ctx, tx, cmd, proto.AckAccepted, "") }))
	}
}

func TestNotifierSkipsLimitRefusal(t *testing.T) {
	f := newFx(t)
	q := &refusingQueue{}
	f.n = NewNotifier(f.svc, q, nil, f.clk)
	_, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "role:implementor", Subject: "Next step"})
	must(t, err)
	must(t, f.n.Sweep(f.ctx))
	if q.calls != 1 {
		t.Fatalf("queue calls %d", q.calls)
	}
}

type refusingQueue struct{ calls int }

func (q *refusingQueue) QueueNotice(context.Context, *store.Tx, string, string, bool) (string, error) {
	q.calls++
	return "", fleet.ErrLimitWaiting
}

func (q *refusingQueue) KickRun(context.Context, string) {}

// ADR-0079 decision 11: SpaceMan's notification to control is written in the caller's transaction, once per key.
func TestNotifyControlTxOncePerKey(t *testing.T) {
	f := newFx(t)
	kicks := 0
	f.svc.Kick = func() { kicks++ }
	send := func() bool {
		var sent bool
		must(t, f.s.W().TxNamed(f.ctx, "notify", func(tx *store.Tx) error {
			var err error
			sent, err = f.svc.NotifyControlTx(f.ctx, tx, "spc_a", "usage-limit:k", "Limited", "body")
			return err
		}))
		return sent
	}
	if !send() || send() {
		t.Fatal("want exactly one send per key")
	}
	if kicks != 1 {
		t.Fatalf("kicks %d", kicks)
	}
	in, err := f.svc.Fetch(f.ctx, ctrl)
	must(t, err)
	if len(in.Messages) != 1 || in.Messages[0].Subject != "Limited" || in.Messages[0].FromKind != "system" {
		t.Fatalf("control inbox %+v", in.Messages)
	}
	// A failed transaction leaves nothing behind.
	err = f.s.W().TxNamed(f.ctx, "notify", func(tx *store.Tx) error {
		if _, err := f.svc.NotifyControlTx(f.ctx, tx, "spc_a", "usage-limit:rolled-back", "X", ""); err != nil {
			return err
		}
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("want the error")
	}
	var told bool
	must(t, f.s.W().TxNamed(f.ctx, "q", func(tx *store.Tx) error {
		told, err = f.svc.ControlNotifiedTx(f.ctx, tx, "spc_a", "usage-limit:rolled-back")
		return err
	}))
	if told || kicks != 1 {
		t.Fatalf("rolled-back notice: told %v, kicks %d", told, kicks)
	}
}

// Unacknowledged skips what the run itself sent (the sentBy skip) and keeps mail from others.
func TestUnacknowledgedSkipsOwnMessages(t *testing.T) {
	f := newFx(t)
	own := From{Kind: "run", ID: ctrlRun}
	_, _, err := f.svc.Send(f.ctx, op, "spc_a", own, SendInput{To: "control", Subject: "to myself"})
	must(t, err)
	got, err := f.svc.Unacknowledged(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true})
	must(t, err)
	if len(got) != 0 {
		t.Fatalf("control's own message to control counted: %v", got)
	}
	_, _, err = f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: wrkRun}, SendInput{To: "control", Subject: "from a worker"})
	must(t, err)
	got, err = f.svc.Unacknowledged(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true})
	must(t, err)
	if len(got) != 1 {
		t.Fatalf("the worker's message: %v", got)
	}
}

// FromRunToControl (the worker hand-back watchdog, ADR-0099) reports a run's newest message to control and whether one
// of them is still open: not acknowledged, or a request not resolved. Messages to others and from others don't count.
func TestFromRunToControl(t *testing.T) {
	f := newFx(t)
	check := func(wantAt time.Time, wantOpen bool) {
		t.Helper()
		at, open, err := f.svc.FromRunToControl(f.ctx, "spc_a", wrkRun)
		must(t, err)
		if !at.Equal(wantAt) || open != wantOpen {
			t.Fatalf("got %v open=%v, want %v open=%v", at, open, wantAt, wantOpen)
		}
	}
	check(time.Time{}, false)
	worker := From{Kind: "run", ID: wrkRun}
	_, _, err := f.svc.Send(f.ctx, op, "spc_a", worker, SendInput{To: "operators", Subject: "not control"})
	must(t, err)
	_, _, err = f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: ctrlRun}, SendInput{To: "control", Subject: "someone else"})
	must(t, err)
	check(time.Time{}, false)

	f.clk.Advance(time.Minute)
	started, _, err := f.svc.Send(f.ctx, op, "spc_a", worker, SendInput{To: "control", Subject: "started"})
	must(t, err)
	t1 := f.clk.Now()
	check(t1, true)
	must(t, f.svc.AckRun(f.ctx, op, ctrl, started.ID))
	check(t1, false)

	f.clk.Advance(time.Minute)
	q, _, err := f.svc.Send(f.ctx, op, "spc_a", worker, SendInput{To: "control", Kind: "request", Subject: "Which branch?"})
	must(t, err)
	t2 := f.clk.Now()
	must(t, f.svc.AckRun(f.ctx, op, ctrl, q.ID))
	check(t2, true) // read, not answered
	_, _, err = f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: ctrlRun}, SendInput{To: "run:" + wrkRun, Kind: "reply", Subject: "main", ReplyTo: q.ID})
	must(t, err)
	check(t2, false)

	// A reply to a control run's request counts as a message to control.
	ask, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "run", ID: ctrlRun}, SendInput{To: "run:" + wrkRun, Kind: "request", Subject: "Status?"})
	must(t, err)
	f.clk.Advance(time.Minute)
	_, _, err = f.svc.Send(f.ctx, op, "spc_a", worker, SendInput{To: "run:" + ctrlRun, Kind: "reply", Subject: "Half done", ReplyTo: ask.ID})
	must(t, err)
	check(f.clk.Now(), true)
}

// A human response is re-noticed on the retry timer only while it is pending (not yet delivered). Once delivered
// (its notice accepted or the response fetched) and not acknowledged, the retry timer leaves it alone, because the run has read it and a repeated notice
// would be a phantom; a new control run that started after it was delivered is noticed once (and noticed again if that notice is refused), and then not again.
func TestHumanNoticeRetryOnlyWhilePending(t *testing.T) {
	f := newFx(t)
	f.exec(
		`UPDATE runs SET status = 'idle' WHERE id = '`+ctrlRun+`'`,
		`INSERT INTO human_actions (id, space_id, type, title, requester_kind, requester_run, requester_role, rank, status, outcome, created_at, created_by, updated_at)
		 VALUES ('hum_1', 'spc_a', 'question', 'Which?', 'agent', '`+wrkRun+`', 'implementor', 1, 'resolved', 'answered', 0, 't', 0)`,
		`INSERT INTO human_notifications (id, action_id, space_id, target_kind, target_run, kind, created_at) VALUES ('hnt_1', 'hum_1', 'spc_a', 'control', '', 'resolved', 0)`,
	)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != 1 {
		t.Fatalf("first notice %d", f.q.count(ctrlRun))
	}
	// Pending (not delivered): noticed again once the retry interval passes.
	f.clk.Advance(6 * time.Minute)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != 2 {
		t.Fatalf("pending not re-noticed: %d", f.q.count(ctrlRun))
	}
	// Fetched by the run, so delivered, still unacknowledged. No more notices on the timer.
	in, err := f.svc.Fetch(f.ctx, Recipient{SpaceID: "spc_a", RunID: ctrlRun, Role: "control", Control: true})
	must(t, err)
	if len(in.Human) != 1 {
		t.Fatalf("fetch %+v", in.Human)
	}
	for range 4 {
		f.clk.Advance(6 * time.Minute)
		must(t, f.n.Sweep(f.ctx))
	}
	if f.q.count(ctrlRun) != 2 {
		t.Fatalf("delivered human response re-noticed: %d", f.q.count(ctrlRun))
	}

	// The control run ends; a new one starts later and never saw it: noticed once, then not again.
	const ctrl2 = "run_01cccccccccccccccccccccccc"
	at := f.clk.Now().UnixMicro()
	f.exec(`UPDATE runs SET desired = 'stopped', observed = 'exited' WHERE id = '`+ctrlRun+`'`,
		fmt.Sprintf(`INSERT INTO runs (id, space_id, node_id, generation, kind, role, harness, instance_id, desired, observed, status, launch_json, created_at, created_by, updated_at, started_at)
		 VALUES ('%s', 'spc_a', 'nod_1', 1, 'control', 'control', 'claude-code', 'ins_c2', 'running', 'running', 'idle', '{}', %d, 't', %d, %d)`, ctrl2, at, at, at))
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrl2) != 1 || !strings.Contains(f.q.notices[ctrl2][0], "1 human response") {
		t.Fatalf("inheriting run notices %+v", f.q.notices)
	}
	// A refused inherit notice is tried again at the next sweep.
	noticeCmd := func() (cmd string) {
		must(t, f.s.W().TxNamed(f.ctx, "q", func(tx *store.Tx) error {
			ns, err := tx.Q.ListHumanNotificationsFor(f.ctx, db.ListHumanNotificationsForParams{SpaceID: "spc_a", RunID: ctrl2, IsControl: 1, Lim: 10})
			if err == nil && len(ns) == 1 {
				cmd = ns[0].NoticeCommand
			}
			return err
		}))
		return cmd
	}
	ack := func(cmd, result string) {
		must(t, f.s.W().TxNamed(f.ctx, "ack", func(tx *store.Tx) error { return f.n.OnCommandAck(f.ctx, tx, cmd, result, "") }))
	}
	ack(noticeCmd(), proto.AckRejected)
	f.clk.Advance(2 * time.Minute)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrl2) != 2 {
		t.Fatalf("refused inherit notice not retried: %d", f.q.count(ctrl2))
	}
	ack(noticeCmd(), proto.AckAccepted)
	for range 3 {
		f.clk.Advance(6 * time.Minute)
		must(t, f.n.Sweep(f.ctx))
	}
	if f.q.count(ctrl2) != 2 {
		t.Fatalf("inheriting run noticed twice: %d", f.q.count(ctrl2))
	}
}

// ADR-0128: a Claude Code run whose turn stopped with an API error is at its prompt, so a message wakes it; another
// harness's error is no candidate. A node that refuses such input is tried a few times soon and then at a slow pace, not
// every minute: the refusals may have a passing cause.
func TestNotifierNoticesRunStoppedAtError(t *testing.T) {
	f := newFx(t)
	ack := func(result string) {
		t.Helper()
		cmds := f.q.cmds[ctrlRun]
		must(t, f.s.W().TxNamed(f.ctx, "ack", func(tx *store.Tx) error {
			return f.n.OnCommandAck(f.ctx, tx, cmds[len(cmds)-1], result, proto.RefusedBusy)
		}))
	}
	f.exec(`UPDATE runs SET status = 'error', turn = 4 WHERE id = '`+ctrlRun+`'`, `UPDATE runs SET status = 'error' WHERE id = '`+wrkRun+`'`)
	_, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "control", Subject: "Continue"})
	must(t, err)
	_, _, err = f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "role:implementor", Subject: "Next"})
	must(t, err)
	for want := 1; want <= errorNoticeMax; want++ {
		must(t, f.n.Sweep(f.ctx))
		if f.q.count(ctrlRun) != want || f.q.working[ctrlRun][want-1] {
			t.Fatalf("notice %d: %+v", want, f.q.notices)
		}
		ack(proto.AckRejected)
		f.clk.Advance(noticeEvery)
		must(t, f.n.Sweep(f.ctx))
		if f.q.count(ctrlRun) != want {
			t.Fatalf("a refused notice was repeated within a minute: %+v", f.q.notices)
		}
		f.clk.Advance(noticeRetry)
	}
	// From here on the latest refusal is noticeEvery+noticeRetry old.
	f.clk.Advance(errorNoticeSlow - noticeEvery - noticeRetry - time.Second)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != errorNoticeMax || f.q.count(wrkRun) != 0 {
		t.Fatalf("notices after the bound: %+v", f.q.notices)
	}
	f.clk.Advance(time.Second)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != errorNoticeMax+1 {
		t.Fatalf("no notice at the slow pace: %+v", f.q.notices)
	}
	// The slow pace holds while the node has not answered, also with something new waiting.
	_, _, err = f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "control", Subject: "Again"})
	must(t, err)
	f.clk.Advance(noticeRetry)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != errorNoticeMax+1 {
		t.Fatalf("a second notice within the slow pace: %+v", f.q.notices)
	}
	ack(proto.AckRejected)
	f.clk.Advance(errorNoticeSlow)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != errorNoticeMax+2 {
		t.Fatalf("the slow pace stopped: %+v", f.q.notices)
	}
	// The next stopped turn starts over, and an accepted notice makes the messages available.
	ack(proto.AckRejected)
	f.clk.Advance(noticeEvery)
	f.exec(`UPDATE runs SET turn = 5 WHERE id = '` + ctrlRun + `'`)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != errorNoticeMax+3 {
		t.Fatalf("no notice at the next turn: %+v", f.q.notices)
	}
	ack(proto.AckAccepted)
	f.clk.Advance(time.Hour)
	must(t, f.n.Sweep(f.ctx))
	if f.q.count(ctrlRun) != errorNoticeMax+3 {
		t.Fatalf("an accepted notice was repeated: %+v", f.q.notices)
	}
}

// A refusal while a restarted agent had not read the screen yet is no failed delivery: a run stopped at an error is
// noticed again a minute later, however often that happened.
func TestNotifierUnreadRefusalIsNotCounted(t *testing.T) {
	f := newFx(t)
	f.exec(`UPDATE runs SET status = 'error', turn = 4 WHERE id = '` + ctrlRun + `'`)
	_, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "control", Subject: "Continue"})
	must(t, err)
	for want := 1; want <= errorNoticeMax+2; want++ {
		must(t, f.n.Sweep(f.ctx))
		if f.q.count(ctrlRun) != want {
			t.Fatalf("notice %d not given a minute after the refusal: %+v", want, f.q.notices)
		}
		cmds := f.q.cmds[ctrlRun]
		must(t, f.s.W().TxNamed(f.ctx, "ack", func(tx *store.Tx) error {
			return f.n.OnCommandAck(f.ctx, tx, cmds[len(cmds)-1], proto.AckRejected, proto.RefusedUnread)
		}))
		f.clk.Advance(noticeEvery)
	}
}

// A notice whose transaction fails to commit was not given: after errorNoticeMax refusals the next one doesn't wait out
// another slow interval for it.
func TestNotifierFailedCommitDoesNotDelayErrorNotice(t *testing.T) {
	f := newFx(t)
	f.exec(`UPDATE runs SET status = 'error', turn = 4 WHERE id = '` + ctrlRun + `'`)
	_, _, err := f.svc.Send(f.ctx, op, "spc_a", From{Kind: "operator", ID: "usr_op"}, SendInput{To: "control", Subject: "Continue"})
	must(t, err)
	for range errorNoticeMax {
		must(t, f.n.Sweep(f.ctx))
		cmds := f.q.cmds[ctrlRun]
		must(t, f.s.W().TxNamed(f.ctx, "ack", func(tx *store.Tx) error {
			return f.n.OnCommandAck(f.ctx, tx, cmds[len(cmds)-1], proto.AckRejected, proto.RefusedBusy)
		}))
		f.clk.Advance(noticeEvery + noticeRetry)
	}
	f.clk.Advance(errorNoticeSlow)
	f.q.failCommit = true
	must(t, f.n.Sweep(f.ctx))
	f.q.failCommit = false
	f.clk.Advance(time.Second)
	must(t, f.n.Sweep(f.ctx))
	// The failed attempt and the one after it both reached the queue.
	if got := f.q.count(ctrlRun); got != errorNoticeMax+2 {
		t.Fatalf("%d notices queued, want %d: a failed commit delayed the next one", got, errorNoticeMax+2)
	}
}
