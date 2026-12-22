//go:build unix

package helperbin

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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
	r := defaultRules()
	r.owner = uint32(os.Getuid()) //nolint:gosec // a uid
	r.top = top
	r.writable = func(string) bool { return false }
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
	if _, err := Install(dir, b); os.Getuid() != 0 {
		if err == nil {
			t.Fatal("Install accepted a folder that is not root's")
		}
		if _, err := os.Lstat(filepath.Dir(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the refused install left something: %v", err)
		}
	}
	if _, err := Find(dir, b); err == nil {
		t.Fatal("Find accepted an entry this process can write")
	}
}

// The other tests replace these rules, so they are checked on their own.
func TestDefaultRules(t *testing.T) {
	r := defaultRules()
	if r.owner != 0 || r.top != "" {
		t.Fatalf("owner %d, top %q; want root's files up to the root", r.owner, r.top)
	}
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if uid, ok := r.uid(info); !ok || int(uid) != os.Getuid() {
		t.Fatalf("uid = %d, %v; want %d", uid, ok, os.Getuid())
	}
	if !r.writable(path) {
		t.Fatal("a file this process just created is not writable")
	}
	if os.Getuid() == 0 {
		return // root can write everything, and owns the file
	}
	if err := r.ownedInfo(path, info); err == nil || !strings.Contains(err.Error(), "not by root") {
		t.Fatalf("a file of this user passes as root's: %v", err)
	}
	chmod(t, path, 0o400)
	if r.writable(path) {
		t.Fatal("a read-only file is writable")
	}
}

// A run that can write a folder above the entry must not make install, which runs as root, change another file.
func TestInstallRefusesAFolderOthersCanWrite(t *testing.T) {
	for name, attack := range map[string]func(t *testing.T, entry, victim string, b Binary){
		// The victim has the binary's content, so the entry looks installed.
		"link to a file": func(t *testing.T, entry, victim string, b Binary) {
			data, err := os.ReadFile(b.Source)
			if err != nil {
				t.Fatal(err)
			}
			if err := errors.Join(os.WriteFile(victim, data, 0o600), os.Symlink(victim, entry)); err != nil {
				t.Fatal(err)
			}
		},
		// The entry is swapped for a link after its content was read.
		"swapped entry": func(t *testing.T, entry, victim string, b Binary) {
			data, err := os.ReadFile(b.Source)
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(entry, 0o600); err != nil {
				t.Fatal(err)
			}
			stop, done := make(chan struct{}), make(chan struct{})
			go func() {
				defer close(done)
				for {
					// Without a reader this fails at once, so the test ends also when install never reads the entry.
					w, err := os.OpenFile(entry, os.O_WRONLY|syscall.O_NONBLOCK, 0)
					if err == nil {
						_, err = w.Write(data)
						if err = errors.Join(err, os.Remove(entry), os.Symlink(victim, entry), w.Close()); err != nil {
							t.Errorf("swap the entry: %v", err)
						}
						return
					}
					select {
					case <-stop:
						return
					case <-time.After(time.Millisecond):
					}
				}
			}()
			t.Cleanup(func() { close(stop); <-done })
		},
		"nothing there yet": nil,
	} {
		t.Run(name, func(t *testing.T) {
			r, dir, b := testRules(t)
			parent, victim, entry := filepath.Dir(dir), filepath.Join(r.top, "victim"), b.Path(dir)
			if err := os.WriteFile(victim, []byte("secret"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(parent, 0o700); err != nil {
				t.Fatal(err)
			}
			if attack != nil {
				if err := os.MkdirAll(filepath.Dir(entry), 0o755); err != nil { //nolint:gosec // a test folder
					t.Fatal(err)
				}
				attack(t, entry, victim, b)
			}
			chmod(t, parent, 0o777)

			_, err := r.install(dir, b)
			if info, serr := os.Stat(victim); serr != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("install changed another file: %v %v", info, serr)
			}
			if err == nil || !strings.Contains(err.Error(), parent+" is writable by its group or by everyone") {
				t.Errorf("install = %v; want a refusal that names %s", err, parent)
			}
			if attack == nil {
				if left, err := os.ReadDir(parent); err != nil || len(left) != 0 {
					t.Errorf("the refused install left %v (%v)", left, err)
				}
			}
		})
	}
}

// Folders that install creates are 0755 whatever the umask: under 077 a plain mkdir would leave them unreadable to the
// agent's user. Removing the chmod makes this test fail.
func TestInstallCreatesFoldersWithTheRightModeUnderAnyUmask(t *testing.T) {
	r, dir, b := testRules(t)
	old := unix.Umask(0o077)
	t.Cleanup(func() { unix.Umask(old) })
	if _, err := r.install(dir, b); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{filepath.Join(r.top, "a"), dir} {
		if info, err := os.Stat(folder); err != nil || info.Mode().Perm() != 0o755 {
			t.Fatalf("created folder %s: %v %v; want mode 0755 under umask 077", folder, info, err)
		}
	}
}

// fill checks the copy's owner too: a file system that maps root to another user must not give the entry away.
func TestInstallChecksTheCopysOwner(t *testing.T) {
	r, dir, b := testRules(t)
	uid := r.uid
	r.uid = func(info os.FileInfo) (uint32, bool) {
		id, ok := uid(info)
		if strings.HasPrefix(info.Name(), ".install-") {
			id++
		}
		return id, ok
	}
	if _, err := r.install(dir, b); err == nil || !strings.Contains(err.Error(), "is owned by user") {
		t.Fatalf("install = %v; want the copy's owner refused", err)
	}
	if _, err := os.Lstat(b.Path(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the entry exists after a refused copy: %v", err)
	}
	if left, err := os.ReadDir(filepath.Dir(b.Path(dir))); err != nil || len(left) != 0 {
		t.Fatalf("the refused copy left %v (%v)", left, err)
	}
}

// A copy that fails its checks is removed again, so the entry's folder never keeps a partial binary.
func TestInstallRemovesItsCopyOnFailure(t *testing.T) {
	r, dir, b := testRules(t)
	b.Digest = strings.Repeat("0", 64)
	if _, err := r.install(dir, b); err == nil || !strings.Contains(err.Error(), "another SHA-256") {
		t.Fatalf("install = %v; want the copy refused", err)
	}
	if left, err := os.ReadDir(filepath.Dir(b.Path(dir))); err != nil || len(left) != 0 {
		t.Fatalf("the failed copy left %v (%v)", left, err)
	}
}

func TestInstallRefusesALinkedFolder(t *testing.T) {
	r, dir, b := testRules(t)
	target := filepath.Join(r.top, "target")
	if err := errors.Join(os.Mkdir(target, 0o700), os.Symlink(target, filepath.Dir(dir))); err != nil {
		t.Fatal(err)
	}
	if _, err := r.install(dir, b); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("install through a linked folder: %v", err)
	}
	if left, err := os.ReadDir(target); err != nil || len(left) != 0 {
		t.Fatalf("the refused install left %v (%v)", left, err)
	}
}

func TestInstallRefusesAnotherOwnersFolder(t *testing.T) {
	r, dir, b := testRules(t)
	r.owner++
	if _, err := r.install(dir, b); err == nil || !strings.Contains(err.Error(), "chown root") ||
		!strings.Contains(err.Error(), "runner.helpers_dir") || !strings.Contains(err.Error(), "--dir") ||
		!strings.Contains(err.Error(), "data directory") {
		t.Fatalf("install = %v; want a refusal that says how to fix it", err)
	}
	if _, err := os.Lstat(filepath.Dir(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the refused install left something: %v", err)
	}
}

func TestInstallRepairsAnEntry(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, r *rules, path string){
		"other content": func(t *testing.T, _ *rules, path string) {
			if err := os.WriteFile(path, []byte("cut short"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"group writable": func(t *testing.T, _ *rules, path string) { chmod(t, path, 0o775) },
		"not executable": func(t *testing.T, _ *rules, path string) { chmod(t, path, 0o644) },
		"setuid":         func(t *testing.T, _ *rules, path string) { chmod(t, path, 0o755|os.ModeSetuid) },
		// Only root can give a file away, so the rule reports another owner for this one file.
		"another owner": func(t *testing.T, r *rules, path string) {
			spoiled, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			uid := r.uid
			r.uid = func(info os.FileInfo) (uint32, bool) {
				id, ok := uid(info)
				if os.SameFile(info, spoiled) {
					id++
				}
				return id, ok
			}
		},
		"link": func(t *testing.T, r *rules, path string) {
			victim := filepath.Join(r.top, "victim")
			if err := errors.Join(os.Rename(path, victim), os.Chmod(victim, 0o600), os.Symlink(victim, path)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if info, err := os.Stat(victim); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("install changed the link's target: %v %v", info, err)
				}
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, dir, b := testRules(t)
			path, err := r.install(dir, b)
			if err != nil {
				t.Fatal(err)
			}
			spoil(t, &r, path)
			if _, err := r.install(dir, b); err != nil {
				t.Fatal(err)
			}
			if got, err := r.find(dir, b); err != nil || got != path {
				t.Fatalf("find after the repair: %s %v", got, err)
			}
			if info, err := os.Lstat(path); err != nil || info.Mode() != 0o755 {
				t.Fatalf("repaired entry: %v %v", info, err)
			}
			if left, err := os.ReadDir(filepath.Dir(path)); err != nil || len(left) != 1 {
				t.Fatalf("the entry's folder holds %v (%v)", left, err)
			}
		})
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
