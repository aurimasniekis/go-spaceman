//go:build unix

package helperbin

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testRules trusts the test's own user up to a temporary folder, and takes nothing as writable.
func testRules(t *testing.T) (rules, string, Binary) {
	t.Helper()
	top, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(top, 0o755); err != nil { //nolint:gosec // a test folder
		t.Fatal(err)
	}
	src := filepath.Join(top, "src")
	if err := os.WriteFile(src, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d, err := digest(src)
	if err != nil {
		t.Fatal(err)
	}
	r := rules{owner: uint32(os.Getuid()), top: top, writable: func(string) bool { return false }} //nolint:gosec // a uid
	return r, filepath.Join(top, "a", "helpers"), Binary{Source: src, Version: "v1.2.3/dirty", Digest: d}
}

func TestInstallAndFind(t *testing.T) {
	r, dir, b := testRules(t)
	if _, err := r.find(dir, b); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("find before install: %v", err)
	}
	path, err := r.install(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "v1.2.3_dirty-"+b.Digest, Name); path != want {
		t.Fatalf("installed %s, want %s", path, want)
	}
	before, err := os.Stat(path)
	if err != nil || before.Mode().Perm() != 0o755 {
		t.Fatalf("entry: %v %v", before, err)
	}
	if _, err := r.install(dir, b); err != nil {
		t.Fatal(err)
	}
	if after, _ := os.Stat(path); !os.SameFile(before, after) {
		t.Fatal("a second install replaced the entry")
	}
	// A stable link to the directory resolves to the entry itself.
	link := filepath.Join(r.top, "current")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if got, err := r.find(link, b); err != nil || got != path {
		t.Fatalf("find through a link: %s %v", got, err)
	}
	// Another build is another entry, and leaves this one alone.
	if _, err := r.find(dir, Binary{Version: b.Version, Digest: strings.Repeat("0", 64)}); !errors.Is(err, ErrNotInstalled) {
		t.Fatalf("another build: %v", err)
	}
}

func TestFindRefuses(t *testing.T) {
	for name, c := range map[string]struct {
		spoil func(t *testing.T, r *rules, path string)
		want  string
	}{
		"group writable file": {func(t *testing.T, _ *rules, path string) { chmod(t, path, 0o775) }, "writable by its group"},
		"world writable parent": {func(t *testing.T, r *rules, _ string) { chmod(t, filepath.Join(r.top, "a"), 0o757) },
			"writable by its group or by everyone"},
		"another owner": {func(_ *testing.T, r *rules, _ string) { r.owner++ }, "not by root"},
		"writable parent": {func(_ *testing.T, r *rules, _ string) {
			top := r.top
			r.writable = func(p string) bool { return p == top }
		}, "this process can write"},
		"not executable": {func(t *testing.T, _ *rules, path string) { chmod(t, path, 0o644) }, "not an executable"},
		"other content": {func(t *testing.T, _ *rules, path string) {
			if err := os.WriteFile(path, []byte("other"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "not this binary"},
	} {
		t.Run(name, func(t *testing.T) {
			r, dir, b := testRules(t)
			path, err := r.install(dir, b)
			if err != nil {
				t.Fatal(err)
			}
			c.spoil(t, &r, path)
			if got, err := r.find(dir, b); err == nil || got != "" || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("find = %q, %v; want an error with %q", got, err, c.want)
			}
		})
	}
}

// The real rules refuse what the current user installed, unless it is root's.
func TestFindRefusesTheUsersOwnEntry(t *testing.T) {
	_, dir, b := testRules(t)
	if _, err := Install(dir, b); os.Getuid() != 0 && err == nil {
		t.Fatal("Install accepted an entry that is not root's")
	}
	if _, err := Find(dir, b); err == nil {
		t.Fatal("Find accepted an entry this process can write")
	}
}

func TestInstallRepairsAnEntry(t *testing.T) {
	r, dir, b := testRules(t)
	path, err := r.install(dir, b)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("cut short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.install(dir, b); err != nil {
		t.Fatal(err)
	}
	if _, err := r.find(dir, b); err != nil {
		t.Fatal(err)
	}
}

func TestSelf(t *testing.T) {
	b, err := Self("v9")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if d, err := digest(exe); err != nil || d != b.Digest || b.Version != "v9" {
		t.Fatalf("Self = %+v, the executable's digest is %s (%v)", b, d, err)
	}
}

func chmod(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}
