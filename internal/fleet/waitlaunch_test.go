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
