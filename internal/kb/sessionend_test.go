package kb

import (
	"context"
	"slices"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/changefeed"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
	"github.com/aurimasniekis/go-spaceman/internal/store/storetest"
)

// A session that closed tells the end check of event waits its instance may have ended (ADR-0123 §9.3); a
// session that sleeps, runs or failed (relaunched with the same instance) does not (a sleeping session wakes with its next request, so its waits stay).
func TestSessionStateCallsOnSessionEnded(t *testing.T) {
	t.Parallel()
	svc := New(storetest.Open(t), nil, changefeed.New(nil), nil, nil, nil, nil)
	var calls []string
	svc.OnSessionEnded = func(space, instance string) { calls = append(calls, space+"/"+instance) }
	sess := db.KbSession{ID: "kbs_1", KbID: "kbr_1", SpaceID: "spc_a", InstanceID: "ins_k"}
	for _, c := range []struct {
		state string
		told  bool
	}{{"new", false}, {"active", false}, {"sleeping", false}, {"failed", false}, {"closed", true}} {
		calls = nil
		svc.setState(context.Background(), sess, c.state, "", 0)
		if told := slices.Equal(calls, []string{"spc_a/ins_k"}); told != c.told || (!c.told && len(calls) != 0) {
			t.Errorf("state %s: calls %v, want told=%v", c.state, calls, c.told)
		}
	}
}
