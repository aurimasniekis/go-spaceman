package hc

import "testing"

func TestParseCgroup(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"unified":         {"0::/system.slice/a.service\n", "/system.slice/a.service"},
		"hybrid":          {"2:cpu:/x\n1:name=systemd:/system.slice/a.service\n0::/\n", "/system.slice/a.service"},
		"root":            {"0::/\n", "/"},
		"colon in name":   {"0::/a:b\n", "/a:b"},
		"controller only": {"2:cpu:/x\n", ""},
		"empty":           {"", ""},
	} {
		got, err := parseCgroup([]byte(tc.in))
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc.want)
		}
	}
}

func TestInCgroup(t *testing.T) {
	for _, tc := range []struct {
		group, parent string
		want          bool
	}{
		{"/system.slice/r.service", "/system.slice/r.service", true},
		{"/system.slice/r.service/child", "/system.slice/r.service", true},
		{"/system.slice/r.service-2", "/system.slice/r.service", false},
		{"/user.slice/session-1.scope", "/system.slice/r.service", false},
		{"/system.slice", "/system.slice/r.service", false},
		{"/", "/", true},
		{"/init.scope", "/", true},
		{"/../other", "/", false},
		{"/..", "/", false},
	} {
		if got := inCgroup(tc.group, tc.parent); got != tc.want {
			t.Errorf("inCgroup(%q, %q) = %v", tc.group, tc.parent, got)
		}
	}
}
