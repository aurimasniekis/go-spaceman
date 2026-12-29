package harness

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// ADR-0133: the turn hooks are added to every run, after the profile's own hooks of the same events, which stay. The
// profile's settings are not modified. (TestBuildClaudeInquiry has an inquiry run's exact settings: without them.)
func TestClaudeTurnHooksKeepProfileHooks(t *testing.T) {
	mine := func(cmd string) map[string]any {
		return map[string]any{"hooks": []any{map[string]any{"type": "command", "command": cmd}}}
	}
	cs := proto.ClaudeSettings{"hooks": map[string]any{"Stop": []any{mine("/bin/lint")}, "UserPromptSubmit": []any{mine("/bin/context")},
		"Notification": []any{mine("/bin/bell")}}}
	for range 2 { // building twice from the same profile adds nothing twice
		l, err := Claude{}.Build(ctxFor(proto.LaunchPayload{ClaudeSettings: cs}))
		if err != nil {
			t.Fatal(err)
		}
		h := l.OwnJSON["/data/spaces/spc_a/instances/ins_1/claude/settings.json"]["hooks"].(map[string]any)
		for event, cmd := range map[string]string{"Stop": "/bin/lint", "UserPromptSubmit": "/bin/context", "Notification": "/bin/bell"} {
			if want := []any{mine(cmd), spacemanHooks()[event].([]any)[0]}; !reflect.DeepEqual(h[event], want) {
				t.Errorf("%s: %v, want %v", event, h[event], want)
			}
		}
	}
	if n := len(cs["hooks"].(map[string]any)["Stop"].([]any)); n != 1 {
		t.Fatalf("the profile's settings were modified: %d Stop hooks", n)
	}
}

func TestSanitizeTurnEvent(t *testing.T) {
	long := `{"prompt":"` + strings.Repeat("x", 100) // cut off
	for _, c := range []struct {
		name, event, in string
		want            TurnEvent
		ok              bool
	}{
		{"prompt", TurnPrompt, `{"prompt":"SECRET"}`, TurnEvent{Event: TurnPrompt}, true},
		{"prompt too long to parse", TurnPrompt, long, TurnEvent{Event: TurnPrompt}, true},
		{"stop", TurnStop, `{"last_assistant_message":"SECRET","background_tasks":[]}`, TurnEvent{Event: TurnStop}, true},
		{"stop with a shell", TurnStop, `{"background_tasks":[{"type":"shell","command":"SECRET"}]}`, TurnEvent{Event: TurnStop, Background: true}, true},
		{"stop with an agent", TurnStop, `{"background_tasks":[{"type":"shell"},{"type":"subagent"}]}`, TurnEvent{Event: TurnStop, Background: true, Agents: true}, true},
		{"stop too long to parse", TurnStop, long, TurnEvent{Event: TurnStop, Agents: true}, true},
		{"idle", TurnIdle, `{"notification_type":"idle_prompt","message":"SECRET"}`, TurnEvent{Event: TurnIdle}, true},
		{"another notification", TurnIdle, `{"notification_type":"permission_prompt"}`, TurnEvent{}, false},
		{"idle, not JSON", TurnIdle, "x", TurnEvent{}, false},
		{"a sub-agent's", TurnStop, `{"agent_id":"a1"}`, TurnEvent{}, false},
		{"unknown event", "start", `{}`, TurnEvent{}, false},
	} {
		if got, ok := SanitizeTurnEvent(c.event, []byte(c.in)); got != c.want || ok != c.ok {
			t.Errorf("%s: %+v %v, want %+v %v", c.name, got, ok, c.want, c.ok)
		}
	}
}
