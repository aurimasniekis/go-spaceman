package fleet

import (
	"maps"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// ADR-0125: a wait's resume carries the model and settings the parked run's launch chose, never what they resolved to.
func TestWaitLaunchCarriesOnlyOverrides(t *testing.T) {
	for _, c := range []struct {
		name, spec, model string
		settings          map[string]string
	}{
		{"resolved from the role and profile", `{"model":"old","settings":{"permission_mode":"plan"}}`, "", nil},
		{"chosen at launch", `{"model":"old","model_override":"old","settings":{"permission_mode":"plan","x":"y"},"settings_override":{"permission_mode":"plan"}}`,
			"old", map[string]string{"permission_mode": "plan"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			in, err := waitLaunch(db.LimitWait{LaunchJson: c.spec, SessionID: "s"}, false)
			if err != nil || in.Model != c.model || !maps.Equal(in.Settings, c.settings) {
				t.Fatalf("resume with model %q settings %v (%v)", in.Model, in.Settings, err)
			}
		})
	}
}

// A run that a wait started fresh carries the prompt it had before, followed by a note; WithoutFreshNote gives the prompt back.
func TestWithoutFreshNote(t *testing.T) {
	for _, w := range []db.LimitWait{{}, {Cause: WaitCauseRestart}, {Cause: WaitCausePlannedRestart}, {Cause: WaitCauseSwitchBack},
		{SwitchToAccountID: "acc_2"}, {SwitchToAccountID: "acc_2", Cause: WaitCauseSwitchBack}} {
		w.LaunchJson = `{"prompt":"be control"}`
		in, err := waitLaunch(w, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := WithoutFreshNote(in.Prompt); in.Prompt == "be control" || got != "be control" {
			t.Errorf("cause %q: %q from %q", w.Cause, got, in.Prompt)
		}
	}
}
