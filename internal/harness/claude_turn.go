package harness

import "encoding/json"

// The turn hooks (ADR-0133): Claude Code's own word on when a turn starts and ends, for a run whose program never reports
// a status through OSC 7501. Which of the three a hook is comes from its command line, not from its input.
const (
	TurnPrompt = "prompt" // UserPromptSubmit: a prompt was submitted, by whoever, also by Claude Code itself
	TurnStop   = "stop"   // Stop: the reply is complete; another Stop hook may still make the turn go on
	TurnIdle   = "idle"   // Notification idle_prompt: it waits at its prompt, a minute after the turn ended
)

// MaxTurnInput bounds how much of a turn hook's input is read.
const MaxTurnInput = maxHookInput

// claudeIdlePrompt is the notification type of TurnIdle.
const claudeIdlePrompt = "idle_prompt"

// TurnEvent is what SpaceMan keeps of a turn hook's input: no prompt, reply or command text.
type TurnEvent struct {
	Event string `json:"event"`
	// Background is set on a stop while background tasks still run, Agents while one of them is something other than a
	// shell (an agent, say): Claude Code may not say that it waits at its prompt before that one ends.
	Background bool `json:"background,omitempty"`
	Agents     bool `json:"agents,omitempty"`
}

// Valid reports whether e is one of the known events.
func (e TurnEvent) Valid() bool {
	return e.Event == TurnPrompt || e.Event == TurnStop || e.Event == TurnIdle
}

// SanitizeTurnEvent reads the input of the turn hook for event. ok is false when it is not that event of the main
// conversation. A prompt or a reply can make the input longer than what is read of it, so an input that doesn't parse
// still counts as a prompt or a stop.
func SanitizeTurnEvent(event string, raw []byte) (TurnEvent, bool) {
	e := TurnEvent{Event: event}
	if !e.Valid() {
		return TurnEvent{}, false
	}
	var in struct {
		AgentID          string `json:"agent_id"`
		NotificationType string `json:"notification_type"`
		BackgroundTasks  []struct {
			Type string `json:"type"`
		} `json:"background_tasks"`
	}
	if json.Unmarshal(raw, &in) != nil {
		e.Agents = event == TurnStop
		if event == TurnIdle {
			return TurnEvent{}, false
		}
		return e, true
	}
	if in.AgentID != "" || event == TurnIdle && in.NotificationType != claudeIdlePrompt {
		return TurnEvent{}, false
	}
	if event == TurnStop {
		for _, t := range in.BackgroundTasks {
			e.Background, e.Agents = true, e.Agents || t.Type != "shell"
		}
	}
	return e, true
}

// ClaudeTurnHookCommand is the shell command of SpaceMan's turn hook for event. It prints nothing and always exits 0: the
// output of a UserPromptSubmit hook would reach the model, and exit code 2 would block the prompt or the stop.
func ClaudeTurnHookCommand(c Context, event string) string {
	return shellQuote(c.AgentBinary) + " hook turn --event " + event + " --run " + shellQuote(c.RunID) + " --socket " + shellQuote(c.BridgeSocket) +
		" >/dev/null 2>&1 || true"
}

// addTurnHooks appends SpaceMan's turn hooks to the run's hooks, after the profile's own, once.
func addTurnHooks(own map[string]any, c Context) {
	addHook(own, "UserPromptSubmit", "", ClaudeTurnHookCommand(c, TurnPrompt), 5)
	addHook(own, "Stop", "", ClaudeTurnHookCommand(c, TurnStop), 5)
	// Nothing waits for this one, so it may take longer: it tries again while the node agent restarts.
	addHook(own, "Notification", claudeIdlePrompt, ClaudeTurnHookCommand(c, TurnIdle), 30)
}

// addHook appends a command hook for event to the run's hooks, unless it is there already. The profile's settings map is
// never modified: the hooks object is copied.
func addHook(own map[string]any, event, matcher, command string, timeout int) {
	hooks := map[string]any{}
	if cur, ok := own["hooks"].(map[string]any); ok {
		for k, v := range cur {
			hooks[k] = v
		}
	}
	var groups []any
	switch l := hooks[event].(type) {
	case []any:
		groups = append(groups, l...)
	case []map[string]any:
		for _, g := range l {
			groups = append(groups, g)
		}
	}
	own["hooks"] = hooks
	for _, g := range groups {
		if hasHookCommand(g, command) {
			return
		}
	}
	group := map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": timeout}}}
	if matcher != "" {
		group["matcher"] = matcher
	}
	hooks[event] = append(groups, group)
}
