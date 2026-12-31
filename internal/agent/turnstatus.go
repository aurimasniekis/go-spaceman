package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/runner"
)

// The status of a Claude Code run whose program reports none (ADR-0133). Claude Code asks the terminal once, at its start,
// whether it takes OSC 7501 and never reports a status when the answer comes later than 2 seconds. Its turn hooks
// (harness.TurnEvent) then stand in: a prompt starts a turn, and only Claude Code's own notification that it waits for
// input ends it. A Stop alone doesn't: another Stop hook may make the turn go on. As soon as the program reports a
// status, that one counts for the rest of the run.

// ToolHookTurn is the bridge tool of the turn hooks. Like the other hook tools it is served by the node agent itself.
const ToolHookTurn = "hook.turn"

// turnStateFile keeps a run's turn state in its run directory, so an agent restart doesn't lose it: Claude Code says only
// once per turn that it waits.
const turnStateFile = "turn-state.json"

// Variables so tests can shorten them.
var (
	// turnGrace is how long after the first hook the program may still report a status itself before the hooks count.
	turnGrace = 10 * time.Second
	// turnLost is how long after a stop the hooks' status holds without word that the program waits or works again. After
	// that the run has no status, which central tells people about.
	turnLost = 5 * time.Minute
)

const (
	// turnIdleMin is less than the minute Claude Code waits before it says that it is idle: such word sooner after a
	// prompt is about the turn before it.
	turnIdleMin = 30 * time.Second
	// turnCutLate is how long after a turn was cut off a tool call still counts as part of it: one sent just before an
	// interrupt may reach the agent just after it.
	turnCutLate = 5 * time.Second
	// turnIdleRetry is how long the idle hook tries to reach a node agent that restarts; Claude Code doesn't wait for it.
	// It does wait for the prompt hook, so that one tries only for turnPromptRetry.
	turnIdleRetry   = 25 * time.Second
	turnPromptRetry = 2 * time.Second
	turnRetryPause  = 500 * time.Millisecond
)

// turnState is what the turn hooks said about a run. It is read and written under the run's observe lock.
type turnState struct {
	Since time.Time `json:"since"` // the first hook
	// Used is set once the hooks gave the run its status, Native once the program reported one itself. Base is what the
	// hooks counted before that; the core's own count goes on from there.
	Used   bool   `json:"used,omitempty"`
	Native bool   `json:"native,omitempty"`
	Base   uint64 `json:"base,omitempty"`

	Turns  uint64    `json:"turns,omitempty"` // finished turns
	Open   bool      `json:"open,omitempty"`  // a turn runs, or ended and isn't counted yet
	Idle   bool      `json:"idle,omitempty"`  // it waits at its prompt
	Lost   bool      `json:"lost,omitempty"`  // it stopped, and never said that it waits
	Prompt time.Time `json:"prompt"`          // the last prompt, or the tool call that showed a turn whose prompt was missed
	Stop   time.Time `json:"stop"`            // a stop, or what may have cut the turn off, since the last prompt; zero: none
	Cut    time.Time `json:"cut"`             // what may have cut the turn off, until the turn goes on; zero: none
	// Failure is the class of the API error the turn stopped with; Background and Agents are as in harness.TurnEvent.
	Failure    string `json:"failure,omitempty"`
	Background bool   `json:"background,omitempty"`
	Agents     bool   `json:"agents,omitempty"`
}

// finish counts the open turn.
func (s *turnState) finish() {
	if s.Open {
		s.Turns, s.Open = s.Turns+1, false
	}
}

// resume is a turn that starts or goes on: nothing said about its end holds any more.
func (s *turnState) resume() {
	s.Open, s.Idle, s.Lost, s.Stop, s.Cut, s.Failure, s.Background, s.Agents = true, false, false, time.Time{}, time.Time{}, "", false, false
}

// goOn is the same turn going on after all. One whose status was given up was counted then; it is counted when it ends.
func (s *turnState) goOn() {
	if s.Lost {
		s.Turns--
	}
	s.resume()
}

// apply takes one hook event. failure is the class of a turn that stopped with an API error.
func (s *turnState) apply(ev harness.TurnEvent, failure string, now time.Time) {
	if s.Since.IsZero() {
		s.Since = now
	}
	switch ev.Event {
	case harness.TurnPrompt:
		if !s.Stop.IsZero() {
			s.finish()
		}
		s.Prompt = now
		s.resume()
	case harness.TurnStop:
		s.goOn()
		s.Stop, s.Failure, s.Background, s.Agents = now, failure, ev.Background, ev.Agents
	case harness.TurnIdle:
		if s.Stop.IsZero() && now.Sub(s.Prompt) < turnIdleMin {
			return
		}
		s.finish()
		s.Idle, s.Lost = true, false
	}
}

// report is the status the hooks give the run, in the words the program itself would use. A turn in progress has the kind
// proto.StatusKindHooks: nothing is typed into it, since the core can't check that no dialog is open.
func (s *turnState) report() (status, kind string) {
	switch {
	case s.Idle && s.Failure == "authentication_failed":
		return "blocked", proto.StatusKindAuth
	case s.Idle && s.Failure != "":
		return "error", ""
	case s.Idle && s.Background:
		return "working", proto.StatusKindBackground // as the program itself says it (ADR-0100)
	case s.Idle:
		return "done", ""
	case s.Lost:
		return "", ""
	}
	return "working", proto.StatusKindHooks
}

func (a *Agent) loadTurnState(runID string) (turnState, bool) {
	var s turnState
	b, err := os.ReadFile(filepath.Join(a.runDir(runID), turnStateFile)) //nolint:gosec // a fixed name in the run's own directory
	return s, err == nil && json.Unmarshal(b, &s) == nil
}

func (a *Agent) saveTurnState(runID string, s turnState) {
	if err := writeJSONFile(filepath.Join(a.runDir(runID), turnStateFile), s); err != nil {
		a.log.Warn("save the run's turn state", slog.String(obs.FieldRunID, runID), obs.Err(err))
	}
}

// turnIntake takes a turn hook from the bridge socket.
func (a *Agent) turnIntake(ctx context.Context, r runRow, req bridgeRequest) bridgeResponse {
	var ev harness.TurnEvent
	if json.Unmarshal(req.Args, &ev) != nil || !ev.Valid() {
		return bridgeResponse{Error: "bad turn data"}
	}
	a.turnEvent(ctx, r, ev, "")
	return bridgeResponse{OK: true}
}

// turnEvent records a hook event and, unless the program reports its status itself, looks at the run again.
func (a *Agent) turnEvent(ctx context.Context, r runRow, ev harness.TurnEvent, failure string) {
	if r.Harness != harness.KindClaude || r.Kind == proto.KindInquiry {
		return
	}
	unlock := a.observeLock(r.RunID)
	s, _ := a.loadTurnState(r.RunID)
	// A run from before the node's upgrade has the StopFailure hook only: without a turn hook nothing would end its turn.
	if s.Native || failure != "" && s.Since.IsZero() {
		unlock()
		return
	}
	s.apply(ev, failure, a.now())
	a.saveTurnState(r.RunID, s)
	unlock()
	if s.Used && ev.Event == harness.TurnPrompt {
		a.failureEnded(r.RunID, true) // also when the status stays working from one turn to the next
	}
	a.turnObserve(ctx, r.RunID)
}

// turnActivity notes a tool call of a run whose turn seemed over: it goes on, or another one started and its prompt hook
// didn't reach the agent. A call that reaches the agent right after the turn was cut off shows neither.
func (a *Agent) turnActivity(ctx context.Context, r runRow) {
	if r.Harness != harness.KindClaude || r.Kind == proto.KindInquiry {
		return
	}
	unlock := a.observeLock(r.RunID)
	s, ok := a.loadTurnState(r.RunID)
	ok = ok && !s.Native && (s.Idle || !s.Stop.IsZero() && a.now().Sub(s.Cut) >= turnCutLate)
	if ok {
		s.goOn()
		s.Prompt = a.now() // late word that the turn before ended is not about this one
		a.saveTurnState(r.RunID, s)
	}
	unlock()
	if ok {
		a.turnObserve(ctx, r.RunID)
	}
}

// turnCut notes that something at the given time may have cut the run's turn off: an interrupt, or the keys of an operator
// who had taken over. Claude Code runs no hook for that, so the turn counts as stopped: without a sign that it goes on, the
// status is given up after turnLost. A turn that started later is another one.
func (a *Agent) turnCut(ctx context.Context, runID string, at time.Time) {
	r, err := a.j.getRun(ctx, runID)
	if err != nil || ended(r.State) || r.Harness != harness.KindClaude || r.Kind == proto.KindInquiry {
		return
	}
	unlock := a.observeLock(runID)
	s, ok := a.loadTurnState(runID)
	ok = ok && !s.Native && s.Open && !s.Prompt.After(at)
	if ok {
		// What a Stop said about a background shell still holds. A background agent counts no more: the interrupt of a run
		// without a status is Ctrl+C, which stops it without a hook.
		s.Stop, s.Agents = a.now(), false
		s.Cut = s.Stop
		a.saveTurnState(runID, s)
	}
	unlock()
	if ok {
		a.turnObserve(ctx, runID)
	}
}

// turnObserve looks at a run again, in the background.
func (a *Agent) turnObserve(ctx context.Context, runID string) {
	ctx = context.WithoutCancel(ctx)
	a.goTrack(func() {
		r, err := a.j.getRun(ctx, runID)
		if err != nil || ended(r.State) || r.TerminalID == "" {
			return
		}
		if p, err := a.o.Runner.Get(ctx, r.TerminalID); err == nil {
			a.observeUnless(ctx, r, *p, false, func() bool { return a.turnNative(runID, p.Status) })
		}
	})
}

// turnNative reports whether a program reports its status itself, and notes it when st, the status a look found, is the
// first and the hooks never gave the run one. Such a run needs no look for its hooks: its status events are observed as they
// come, and a look may be older than the last one. The run's observe lock is held.
func (a *Agent) turnNative(runID string, st runner.Status) bool {
	s, ok := a.loadTurnState(runID)
	if ok && st.State != "" && !s.Used && !s.Native {
		s.Native = true
		a.saveTurnState(runID, s)
	}
	return s.Native
}

// turnStatus gives row the status and turn count of the hooks when its program reports none, and reports whether the turn
// it calls working has stopped. The run's observe lock is held; prev is the journal's row.
func (a *Agent) turnStatus(ctx context.Context, row *runRow, prev runRow, p runner.Process) (stopped bool) {
	if row.Harness != harness.KindClaude || row.Kind == proto.KindInquiry {
		return false
	}
	s, ok := a.loadTurnState(row.RunID)
	if !ok {
		return false
	}
	was, now, live := s, a.now(), p.State == runner.StateLive
	defer func() {
		if s != was {
			a.saveTurnState(row.RunID, s)
		}
	}()
	if p.Status.State != "" && !s.Native {
		s.Native = true
		if s.Used {
			if !s.Stop.IsZero() && p.Turn == 0 && p.Status.State != "working" {
				s.finish() // the core didn't see this turn end
			}
			s.Base = s.Turns
		}
	}
	if s.Native {
		row.Turn = s.Base + p.Turn
		return false
	}
	if wait := turnGrace - now.Sub(s.Since); live && !s.Used && wait > 0 {
		a.turnLookIn(ctx, row.RunID, wait)
		return false
	}
	s.Used = true
	// At an open usage limit Claude Code may wait for the reset instead of saying that it is idle.
	if live && !s.Idle && !s.Lost && !s.Stop.IsZero() && !s.Agents && prev.Limit.Kind == "" {
		if wait := turnLost - now.Sub(s.Stop); wait > 0 {
			a.turnLookIn(ctx, row.RunID, wait)
		} else {
			s.finish()
			s.Lost = true
		}
	}
	row.Status, row.StatusKind = s.report()
	row.Turn = s.Turns
	return !s.Stop.IsZero()
}

// turnLookIn looks at a run again after d. An agent that stops meanwhile drops it; the next one looks at every run.
func (a *Agent) turnLookIn(ctx context.Context, runID string, d time.Duration) {
	ctx = context.WithoutCancel(ctx)
	a.mu.Lock()
	defer a.mu.Unlock()
	if t := a.turnTimers[runID]; t != nil {
		t.Stop()
	}
	if a.turnTimers == nil {
		a.turnTimers = map[string]*time.Timer{}
	}
	a.turnTimers[runID] = time.AfterFunc(d+10*time.Millisecond, func() { a.turnObserve(ctx, runID) })
}

// turnInput reports whether the hooks give the run its status, and then whether it takes input: only at its prompt.
func (a *Agent) turnInput(r runRow) (byHooks, takes bool) {
	if r.Harness != harness.KindClaude {
		return false, false
	}
	defer a.observeLock(r.RunID)()
	s, ok := a.loadTurnState(r.RunID)
	if !ok || !s.Used || s.Native {
		return false, false
	}
	status, _ := s.report()
	return true, s.Idle && status != "blocked"
}

// turnPrompted reports whether the hooks said that the run got its prompt: it is past its startup dialogs.
func (a *Agent) turnPrompted(runID string) bool {
	s, ok := a.loadTurnState(runID)
	return ok && !s.Since.IsZero()
}

// TurnHook is the body of `spaceman-agent hook turn`: it reads the hook's input (bounded), keeps only the kind of event
// and sends it to the node agent. Like the other hooks it never fails and prints nothing.
func TurnHook(ctx context.Context, in io.Reader, socket, run, event string) {
	if in == nil || socket == "" || run == "" {
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(in, harness.MaxTurnInput))
	_, _ = io.Copy(io.Discard, in) // the rest of a long prompt, so that Claude Code can write it all
	ev, ok := harness.SanitizeTurnEvent(event, raw)
	if !ok {
		return
	}
	retry := map[string]time.Duration{harness.TurnPrompt: turnPromptRetry, harness.TurnIdle: turnIdleRetry}[event]
	for until := time.Now().Add(retry); ; {
		err := sendHook(ctx, socket, run, ToolHookTurn, ev)
		var refused hookError
		if err == nil || errors.As(err, &refused) || !time.Now().Before(until) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(turnRetryPause):
		}
	}
}
