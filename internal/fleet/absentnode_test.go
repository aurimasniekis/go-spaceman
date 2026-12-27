package fleet

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// restartCentral stands for a central that starts again on the same database: the hub's memory is gone, and nothing
// recorded the end of the node's connection.
func (e *nodeEnv) restartCentral() {
	e.t.Helper()
	e.svc.hub = newHub(e.svc)
	srv := httptest.NewServer(e.svc.hub)
	e.t.Cleanup(srv.Close)
	e.url = "ws" + strings.TrimPrefix(srv.URL, "http") + proto.ConnectPath
}

// leftRunning is a central start that finds runs a node was never seen to end: live ones and a finished one.
func leftRunning(t *testing.T) *nodeEnv {
	t.Helper()
	e := newNodeEnv(t)
	e.exec(`UPDATE nodes SET state = 'active'`) // it had connected before the stop
	for _, r := range []string{"run_running", "run_starting", "run_stopping", "run_pending", "run_exited"} {
		e.run(r, "spc_a", e.id, strings.TrimPrefix(r, "run_"), e.us(-time.Hour))
	}
	return e
}

func (e *nodeEnv) states() string {
	e.t.Helper()
	var s []string
	for _, r := range []string{"run_running", "run_starting", "run_stopping", "run_pending", "run_exited"} {
		s = append(s, e.observed(r).Observed)
	}
	return strings.Join(s, ",")
}

const (
	untouched = "running,starting,stopping,pending,exited"
	absent    = "unknown,unknown,unknown,unknown,exited"
)

// A node that never comes back after a central stop has its runs marked unknown when its grace ends, as after a
// disconnect (SM-NODE-005). A finished run stays as it is, and so does a run launched since the start.
func TestAbsentNodeRunsUnknownAfterGrace(t *testing.T) {
	e := leftRunning(t)
	finished := e.observed("run_exited").Version
	e.due(0) // the first round starts the wait
	e.run("run_new", "spc_a", e.id, "pending", nil)
	e.exec(`UPDATE runs SET created_at = ? WHERE id = 'run_new'`, e.us(time.Second))
	e.clk.Advance(e.grace - time.Second)
	e.due(0)
	if got := e.states(); got != untouched {
		t.Fatalf("within the grace: %s", got)
	}
	e.clk.Advance(time.Second)
	e.due(1)
	if got := e.states(); got != absent {
		t.Fatalf("after the grace: %s", got)
	}
	if got := e.observed("run_new").Observed; got != proto.RunPending {
		t.Fatalf("a run launched since the start is %s", got)
	}
	if v := e.observed("run_exited").Version; v != finished {
		t.Fatalf("the finished run changed: version %d, was %d", v, finished)
	}
}

// A node that reconnects within the grace keeps its runs as they are.
func TestReturningNodeKeepsItsRuns(t *testing.T) {
	e := leftRunning(t)
	e.due(0)
	e.clk.Advance(e.grace - time.Second)
	e.connect()
	e.clk.Advance(time.Hour)
	e.due(0)
	if got := e.states(); got != untouched {
		t.Fatalf("states %s", got)
	}
}

// A node that comes back after the grace reports its runs, and they are what it says again.
func TestLateNodeRunsComeBack(t *testing.T) {
	e := leftRunning(t)
	e.due(0)
	e.clk.Advance(e.grace)
	e.due(1)
	conn := e.connect()
	writeNode(t, conn, proto.TypeRunReport, proto.RunReport{RunID: "run_running", SpaceID: "spc_a", Generation: 1, State: proto.RunRunning})
	waitUntil(t, "the report", func() bool { return e.observed("run_running").Observed == proto.RunRunning })
}

// A central that restarts again waits anew from its own start, and changes nothing that is already unknown.
func TestAbsentNodeAfterTwoRestarts(t *testing.T) {
	e := leftRunning(t)
	e.due(0)
	e.clk.Advance(e.grace - time.Second)
	e.restartCentral()
	e.due(0)
	e.clk.Advance(e.grace - time.Second)
	e.due(0)
	if got := e.states(); got != untouched {
		t.Fatalf("within the second start's grace: %s", got)
	}
	e.clk.Advance(time.Second)
	e.due(1)
	if got := e.states(); got != absent {
		t.Fatalf("after it: %s", got)
	}
	v := e.observed("run_running").Version
	e.restartCentral()
	e.due(0)
	e.clk.Advance(e.grace)
	e.due(0) // reported once
	if got := e.observed("run_running").Version; got != v {
		t.Fatalf("version %d, was %d", got, v)
	}
}

// A node that is not reported (reported before the restart, or no longer active) still has its runs marked.
func TestAbsentUnreportedNodeRunsUnknown(t *testing.T) {
	for name, set := range map[string]string{
		"reported before": `UPDATE nodes SET offline_reported_at = 1`,
		"revoked":         `UPDATE nodes SET state = 'revoked'`,
	} {
		t.Run(name, func(t *testing.T) {
			e := leftRunning(t)
			e.exec(set)
			e.due(0)
			e.clk.Advance(e.grace)
			e.due(0)
			if got := e.states(); got != absent {
				t.Fatalf("states %s", got)
			}
		})
	}
}
