// Package runner defines SpaceMan's process/terminal supervision interface (SM-RUN-001, SM-ARCH-003). The node agent
// talks only to this interface; internal/runner/hc implements it on herdr-core.
package runner

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Spec describes a terminal program to start.
type Spec struct {
	// Name is unique among live terminals and is the idempotency key of a launch: starting a Spec whose name is
	// already live returns ErrNameTaken (callers then adopt the existing process).
	Name   string
	Argv   []string
	Cwd    string
	Env    map[string]string // never secrets: runners may persist env (herdr-core does, ADR-0009)
	Labels map[string]string
	// Parent is the terminal whose program's end also ends this one (ADR-0017 lease guard). Empty means no parent.
	Parent string
}

// State is a process state.
type State string

// States.
const (
	StateLive     State = "live"
	StateFinished State = "finished"
)

// Status is the program-reported status (herdr-core OSC 7501; never inferred from screen text, SM-RUN-002).
type Status struct {
	State    string `json:"state,omitempty"` // idle, working, done, blocked, error
	App      string `json:"app,omitempty"`
	Kind     string `json:"kind,omitempty"` // permission, question, auth
	Message  string `json:"msg,omitempty"`
	Reported bool   `json:"reported"`
}

// KindBackground is the status kind SpaceMan gives a program that reports working although its turn has finished and
// it waits at its prompt while background tasks it started still run (Classify). It is not an OSC 7501 kind.
const KindBackground = proto.StatusKindBackground

// claudeBackgroundMsg is the message Claude Code reports with `working` after a completed turn while background
// shells or monitors still run ("1 shell still running", "2 shells, 1 monitor still running"; docs/contracts/harnesses.md).
// Only this count wording is trusted: the msg of a turn in progress is free text (a task summary), and a summary can
// end in " still running" too ("fork still running").
var claudeBackgroundMsg = regexp.MustCompile(`^\d+ (shell|monitor)s?(, \d+ (shell|monitor)s?)* still running$`)

// Classify returns s with Kind set to KindBackground when the program's own report says that its turn has finished and
// only background tasks are still running: Claude Code reports `working` then, not `done`. The program is at its prompt
// and takes input, so an idle-gated notice may be typed (SM-COMM-003); for everything else (idle stops, account
// switches, the watchdog) the run stays working. This reads the program-reported status message, never screen text.
func Classify(s Status) Status {
	if s.State == "working" && s.Kind == "" && s.App == "claude-code" && claudeBackgroundMsg.MatchString(s.Message) {
		s.Kind = KindBackground
	}
	return s
}

// TakesNotice reports whether an idle-gated notice may be typed for a program with this status: it is idle, done (a
// finished turn waiting for input), working only on background tasks after a finished turn (KindBackground), or Claude
// Code at error: its turn stopped with an API error and it waits at its prompt for a message to try again
// (docs/contracts/harnesses.md, "A turn that stops with an API error"; ADR-0128). A dialog is reported as blocked, never
// as error. What another harness's error means is not verified, so it takes nothing.
func (s Status) TakesNotice() bool {
	return s.State == "idle" || s.State == "done" || s.State == "working" && s.Kind == KindBackground ||
		s.State == "error" && s.Kind == "" && s.App == "claude-code"
}

// TakesQueuedNotice reports whether a notice may be typed while the program is in the middle of something: Claude Code
// reporting plain working (no kind) queues input typed during a turn and takes it at the next turn boundary
// (docs/contracts/harnesses.md, "Typed input during a turn"; ADR-0110). Never for a dialog (blocked, or any kind other
// than background, which TakesNotice already covers) and never for another harness, whose queueing is not verified.
// Accepted risk (ADR-0110): a permission prompt that opens between the core's status check and its Enter is answered.
func (s Status) TakesQueuedNotice() bool {
	return s.State == "working" && s.Kind == "" && s.App == "claude-code"
}

// Gate is how safe input is gated on the program's status (Runner.Send).
type Gate int

// Gates.
const (
	// GateNone types at once (an operator's forced input); herdr-core still refuses a blocked program.
	GateNone Gate = iota
	// GateIdle types only while the program takes a notice (Status.TakesNotice).
	GateIdle
	// GateQueued also types while a Claude Code program works with no kind (Status.TakesQueuedNotice, ADR-0110).
	GateQueued
	// GateUnreported types only while the program has reported no status at all. The caller knows from somewhere else that
	// the program waits at its prompt (Claude Code's hooks, ADR-0133).
	GateUnreported
)

// Accepts reports whether input gated by g may be typed for a program with this status. It is the one predicate of the
// gate: hc.Runner and the fake runner of the tests both decide with it.
func (s Status) Accepts(g Gate) bool {
	switch g {
	case GateNone:
		return s.State != "blocked"
	case GateQueued:
		return s.TakesNotice() || s.TakesQueuedNotice()
	case GateUnreported:
		return s.State == ""
	}
	return s.TakesNotice()
}

// Process is one supervised terminal.
type Process struct {
	// ID is the runner's permanent address of the terminal on its core (herdr-core "t7").
	ID        string            `json:"id"`
	Name      string            `json:"name"`
	CoreID    string            `json:"core_id"`
	PID       int               `json:"pid"`
	State     State             `json:"state"`
	Reason    string            `json:"reason,omitempty"`
	ExitCode  *int              `json:"exit_code,omitempty"`
	Signal    int               `json:"signal,omitempty"` // signal number that ended it, 0 if none
	Created   time.Time         `json:"created"`
	Finished  *time.Time        `json:"finished,omitempty"`
	Labels    map[string]string `json:"labels"`
	Status    Status            `json:"status"`
	Turn      uint64            `json:"turn"`
	Cols      int               `json:"cols"`
	Rows      int               `json:"rows"`
	Parent    string            `json:"parent,omitempty"`
	Argv      []string          `json:"argv,omitempty"`
	ScreenRaw string            `json:"-"`
}

// Identity is the tuple that identifies one process instance across restarts: herdr-core has no process start time,
// so (core, address, created, pid) is used (docs/contracts/herdr-core.md).
func (p Process) Identity() string {
	return p.CoreID + "/" + p.ID + "/" + p.Created.UTC().Format(time.RFC3339Nano)
}

// Errors.
var (
	ErrNameTaken = errors.New("runner: a live terminal already has this name")
	ErrNotFound  = errors.New("runner: terminal not found")
	ErrFinished  = errors.New("runner: terminal finished")
	ErrBusy      = errors.New("runner: terminal is not idle")
	// ErrUnavailable means the runner itself can't be reached (its core is restarting or gone). It says nothing about the
	// programs, which may well be running: never take it for ErrNotFound. The call may be repeated once the runner is
	// back, except when ErrUncertain is set too.
	ErrUnavailable = errors.New("runner: not reachable")
	// ErrUncertain comes with ErrUnavailable when the connection was lost after the call was sent: it may or may not have
	// taken effect.
	ErrUncertain = errors.New("runner: the call may or may not have taken effect")
)

// Versioned is implemented by runners that can say which version they talk to right now: it changes when the runner's
// core is upgraded and restarted under a live agent.
type Versioned interface{ Version() string }

// Placed is implemented by runners whose core can end up somewhere it shouldn't (ADR-0127).
type Placed interface {
	// Problem says what is wrong with where the core runs, "" when nothing is or it can't be told.
	Problem(ctx context.Context) string
	// Reconnected receives after a lost connection to the core was replaced, so the core may be another process.
	Reconnected() <-chan struct{}
}

// Stream is an attached terminal output stream. Frames arrive in order; there are no byte offsets, so a re-attach
// after any interruption starts with a fresh screen repaint (callers record a gap).
type Stream interface {
	// Next returns the next output chunk, or the close information when the terminal finished (io.EOF-like: ok false).
	Next(ctx context.Context) (data []byte, closed *CloseInfo, err error)
	// Resize changes the terminal size (only for interactive attaches).
	Resize(cols, rows int) error
	// Write sends input (only for interactive attaches; observers' input is discarded by the runner).
	Write(p []byte) error
	Close() error
}

// CloseInfo is the terminal end reported on a stream.
type CloseInfo struct {
	ExitCode *int   `json:"exit_code"`
	Reason   string `json:"reason"`
	Signal   *int   `json:"signal"`
	Finished int64  `json:"finished_ms"`
}

// Event is a runner change notification.
type Event struct {
	Seq  uint64
	Kind string // snapshot, created, lost, restarted, finished, removed, status, turn, title, labels, size, foreground, …
	// TerminalID is the terminal the event is about.
	TerminalID string
	// Process is set for "created" (the event carries the full terminal); other kinds carry partial Data.
	Process *Process
	// Data is the event's raw payload (e.g. finished: {exit_code, finished_ms, reason, signal}).
	Data []byte
	// Missed is set when the runner dropped events for this subscriber; Snapshot then holds the full state.
	Missed   bool
	Snapshot []Process
}

// Screen is implemented by runners that can read a terminal's visible screen and press named keys in it. The node agent
// uses it only to recognise interactive dialogs and to answer the known ones (ADR-0102): the screen text never decides a
// program's status, and keys are herdr-core key names (enter, esc, up, down, …), never free text.
type Screen interface {
	// ReadScreen returns the terminal's visible screen as text (no history).
	ReadScreen(ctx context.Context, id string) (string, error)
	// Keys presses named keys, encoded for the program's keyboard modes; the core holds them while a person types.
	Keys(ctx context.Context, id string, keys []string) error
}

// Runner supervises terminal programs.
type Runner interface {
	Start(ctx context.Context, s Spec) (*Process, error)
	Get(ctx context.Context, id string) (*Process, error)
	// List returns live terminals (and finished ones with all) whose labels include every given pair.
	List(ctx context.Context, labels map[string]string, all bool) ([]Process, error)
	Kill(ctx context.Context, id string) (*Process, error)
	// Interrupt asks the program to stop its current work (Esc for status-reporting programs, else Ctrl+C).
	Interrupt(ctx context.Context, id string) (outcome string, err error)
	// Send pastes text and presses Enter. With GateIdle it fails with ErrBusy unless the program takes a notice
	// (Status.TakesNotice); GateQueued also accepts Status.TakesQueuedNotice.
	Send(ctx context.Context, id, text string, gate Gate) error
	Remove(ctx context.Context, id string) error
	Attach(ctx context.Context, id string, observe bool, cols, rows int) (Stream, *Process, error)
	// Takeover opens an interactive attach for an operator's takeover (SM-UI-004): input written to the stream reaches
	// the program as keystrokes. It attaches at the terminal's current size, so the program's screen keeps its size,
	// and it uses a connection of its own, so Close detaches for certain (the core drops an attach with its connection).
	Takeover(ctx context.Context, id string) (Stream, *Process, error)
	// Subscribe streams change events; the first event is a snapshot.
	Subscribe(ctx context.Context, labels map[string]string) (<-chan Event, error)
	Close() error
}
