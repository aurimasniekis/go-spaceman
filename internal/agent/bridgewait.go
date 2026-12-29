package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// Tool calls while the node agent restarts (ADR-0127). The bridge waits for the agent for up to bridgeRestartWait: it
// retries connecting, and retries a call the agent answered with codeRestarting. In both cases nothing was done yet, so
// a retry is safe. A call that was sent and lost its connection is never repeated. The StopFailure hook and the status
// line do not wait (sendHook).

const (
	// bridgeRestartWait bounds the bridge's wait, and how long after it starts to listen a new agent answers
	// codeRestarting while central has not welcomed it yet.
	bridgeRestartWait = 60 * time.Second
	// bridgeRetryFirst is the first pause between attempts; it doubles up to bridgeRetryMax.
	bridgeRetryFirst = 100 * time.Millisecond
	bridgeRetryMax   = time.Second
)

// codeRestarting marks an answer of an agent that is stopping or just started: it did nothing with the call.
const codeRestarting = "agent_restarting"

var restartingResponse = bridgeResponse{Error: "the SpaceMan node agent is restarting; retry later", Code: codeRestarting}

const callMayHaveRun = "the call may or may not have taken effect, check before retrying"

// callsCentral reports whether the agent needs central to serve the tool.
func callsCentral(tool string) bool {
	switch tool {
	case "whoami", "ping", ToolHookStopFailure, ToolHookTurn, ToolStatusLine:
		return false
	}
	return true
}

// CentralConnected reports whether central has welcomed the agent on its current connection, which is what forwarded
// tool calls need ("ping" answers with it). Central lists the node as connected earlier, when it registers the session.
func (a *Agent) CentralConnected() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connected
}

// starting reports that this agent only just started and central has not welcomed it yet. Later, an agent without
// central says at once that central is not reachable.
func (a *Agent) starting() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.connected && !a.welcomed && !a.bridgeSince.IsZero() && a.now().Sub(a.bridgeSince) < bridgeRestartWait
}

// callAgent sends one call to the node agent and returns its answer, waiting up to wait for an agent that is
// restarting.
func callAgent(ctx context.Context, socket string, req bridgeRequest, wait time.Duration) (bridgeResponse, error) {
	giveUp := time.Now().Add(wait)
	pause := bridgeRetryFirst
	for {
		var d net.Dialer
		c, err := d.DialContext(ctx, "unix", socket)
		if err != nil {
			// No socket, nobody listening on it, or its backlog full: the agent is away or coming back.
			if !errors.Is(err, syscall.ENOENT) && !errors.Is(err, syscall.ECONNREFUSED) && !errors.Is(err, syscall.EAGAIN) || wait <= 0 {
				return bridgeResponse{}, fmt.Errorf("the SpaceMan node agent is not reachable: %w", err)
			}
		} else {
			res, err := exchange(c, req)
			if err != nil || res.Code != codeRestarting || wait <= 0 {
				return res, err
			}
		}
		if time.Until(giveUp) < pause {
			return bridgeResponse{}, fmt.Errorf("the SpaceMan node agent or its connection to central did not come back within %s, so the call was not made; retry later", wait)
		}
		select {
		case <-ctx.Done():
			return bridgeResponse{}, fmt.Errorf("canceled while waiting for the SpaceMan node agent, so the call was not made: %w", ctx.Err())
		case <-time.After(pause):
		}
		pause = min(2*pause, bridgeRetryMax)
	}
}

// exchange writes the request on c, reads the answer and closes c.
func exchange(c net.Conn, req bridgeRequest) (bridgeResponse, error) {
	defer c.Close()
	deadline := bridgeTimeout
	if req.Tool == proto.ToolAttachmentSave || req.Tool == proto.ToolAttachmentUpload {
		deadline = saveTimeout
	}
	_ = c.SetDeadline(time.Now().Add(deadline + 5*time.Second))
	var res bridgeResponse
	err := json.NewEncoder(c).Encode(req)
	if err == nil {
		err = json.NewDecoder(bufio.NewReader(c)).Decode(&res)
	}
	if err != nil {
		return bridgeResponse{}, fmt.Errorf("lost the connection to the SpaceMan node agent before it answered; %s: %w", callMayHaveRun, err)
	}
	return res, nil
}
