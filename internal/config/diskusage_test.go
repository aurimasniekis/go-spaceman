package config

import (
	"strings"
	"testing"
	"time"
)

// ADR-0121: disk_usage defaults (hourly, 10 min budget, 20,000 entries/s) and its bounds; interval 0 turns it off.
func TestAgentDiskUsage(t *testing.T) {
	cfg, err := LoadAgent("", []string{"SPACEMAN_AGENT_CENTRAL_URL=https://c.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if d := cfg.DiskUsage; d.Interval.D() != time.Hour || d.Budget.D() != 10*time.Minute || d.MaxEntriesPerSecond != 20000 {
		t.Fatalf("defaults %+v", d)
	}
	file := writeFile(t, "central:\n  url: https://c.example.com\ndisk_usage:\n  interval: 0s\n")
	if cfg, err = LoadAgent(file, nil); err != nil || cfg.DiskUsage.Interval != 0 {
		t.Fatalf("interval 0 (off): %+v %v", cfg, err)
	}
	if cfg, err = LoadAgent("", []string{"SPACEMAN_AGENT_CENTRAL_URL=https://c.example.com", "SPACEMAN_AGENT_DISK_USAGE_INTERVAL=2h",
		"SPACEMAN_AGENT_DISK_USAGE_MAX_ENTRIES_PER_SECOND=0"}); err != nil || cfg.DiskUsage.Interval.D() != 2*time.Hour || cfg.DiskUsage.MaxEntriesPerSecond != 0 {
		t.Fatalf("from the environment: %+v %v", cfg, err)
	}
	for _, tc := range []struct {
		name string
		edit func(*DiskUsageConfig)
		want string
	}{
		{"interval too short", func(d *DiskUsageConfig) { d.Interval = Duration(5 * time.Minute) }, "disk_usage.interval must be within 10m0s..24h0m0s"},
		{"interval too long", func(d *DiskUsageConfig) { d.Interval = Duration(25 * time.Hour) }, "disk_usage.interval must be within"},
		{"budget too short", func(d *DiskUsageConfig) { d.Budget = Duration(time.Second) }, "disk_usage.budget must be within 1m0s..1h0m0s"},
		{"budget above interval", func(d *DiskUsageConfig) { d.Interval, d.Budget = Duration(15*time.Minute), Duration(20*time.Minute) }, "must be at most disk_usage.interval"},
		{"negative rate", func(d *DiskUsageConfig) { d.MaxEntriesPerSecond = -1 }, "disk_usage.max_entries_per_second must be within 0..10000000"},
		{"rate too high", func(d *DiskUsageConfig) { d.MaxEntriesPerSecond = MaxDiskEntriesPerSecond + 1 }, "max_entries_per_second"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultAgent()
			cfg.Central.URL = "https://spaceman.example.com"
			tc.edit(&cfg.DiskUsage)
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
	ok := DefaultAgent()
	ok.Central.URL = "https://spaceman.example.com"
	ok.DiskUsage = DiskUsageConfig{Interval: 0, Budget: Duration(time.Hour), MaxEntriesPerSecond: 0}
	if err := ok.Validate(); err != nil {
		t.Fatalf("off with a long budget: %v", err)
	}
}
