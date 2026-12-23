package config

import (
	"testing"
	"time"
)

// ADR-0126: instance_retention defaults to 24 h, 0 turns the prune off, and anything else is 1 h to 1 year.
func TestAgentInstanceRetention(t *testing.T) {
	base := "central:\n  url: https://c.example.com\n"
	cfg, err := LoadAgent(writeFile(t, base), nil)
	if err != nil || cfg.InstanceRetention.D() != 24*time.Hour {
		t.Fatalf("default %v %v", cfg, err)
	}
	for v, ok := range map[string]bool{"0s": true, "1h": true, "720h": true, "8760h": true, "59m": false, "8761h": false, "-1h": false} {
		cfg, err := LoadAgent(writeFile(t, base+"instance_retention: "+v+"\n"), nil)
		if (err == nil) != ok {
			t.Errorf("%s: %v", v, err)
		}
		if d, _ := time.ParseDuration(v); ok && err == nil && cfg.InstanceRetention.D() != d {
			t.Errorf("%s: got %s", v, cfg.InstanceRetention.D())
		}
	}
}
