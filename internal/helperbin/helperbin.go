//go:build unix

// Package helperbin is the versioned, root-owned directory of helper binaries (ADR-0127). Runs call back into
// spaceman-agent (launch, lease-guard, mcp-bridge, hook, statusline) through a path fixed at launch, so with an external
// runner host every run is launched with a copy of the agent's own binary that stays where it is after an upgrade, and
// that neither the agent nor a run can replace.
//
// The layout is <dir>/<version>-<sha256>/spaceman-agent. An entry is written once and never changed afterwards.
package helperbin

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
)

// Name is the file name of the binary in an entry.
const Name = "spaceman-agent"

// access(2) modes.
const (
	accessExecute = 1
	accessWrite   = 2
)

// ErrNotInstalled reports that the directory has no entry for the binary.
var ErrNotInstalled = errors.New("no helper entry for this binary (run `spaceman-agent install-helper` as root with this binary)")

// Binary identifies a spaceman-agent build.
type Binary struct {
	// Source is a path that reads the binary's content.
	Source  string
	Version string
	Digest  string // SHA-256 of the content, hex
}

var unsafeVersion = regexp.MustCompile(`[^A-Za-z0-9._+-]`)

// Path is where the directory keeps this binary.
func (b Binary) Path(dir string) string {
	return filepath.Join(dir, unsafeVersion.ReplaceAllString(b.Version, "_")+"-"+b.Digest, Name)
}

// running reads the running program's digest once.
var running = sync.OnceValues(func() (Binary, error) {
	// On Linux /proc/self/exe is the running image itself, also after the file it came from was replaced by an upgrade.
	src := "/proc/self/exe"
	if _, err := os.Stat(src); err != nil {
		if src, err = os.Executable(); err != nil {
			return Binary{}, err
		}
	}
	d, err := digest(src)
	return Binary{Source: src, Digest: d}, err
})

// Self identifies the running program.
func Self(version string) (Binary, error) {
	b, err := running()
	b.Version = version
	return b, err
}

func digest(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // the agent binary or a helper entry
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// rules say what makes a path trustworthy. Tests change them: they don't run as root.
type rules struct {
	owner    uint32
	top      string // the highest folder checked; "" checks up to the root
	writable func(string) bool
}

func defaultRules() rules {
	return rules{writable: func(p string) bool { return syscall.Access(p, accessWrite) == nil }}
}

// owned checks that path and every folder above it belong to root and that no group or other user may write them.
func (r rules) owned(path string) error {
	for p := path; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("%s: its owner can't be read", p)
		}
		if st.Uid != r.owner {
			return fmt.Errorf("%s is owned by user %d, not by root", p, st.Uid)
		}
		if info.Mode().Perm()&0o022 != 0 {
			return fmt.Errorf("%s is writable by its group or by everyone (mode %04o)", p, info.Mode().Perm())
		}
		if p == r.top || p == filepath.Dir(p) {
			return nil
		}
	}
}

// protected additionally checks that this process can't write path or a folder above it, so no run can either: runs have
// the agent's user. It covers what the mode bits don't say (ACLs, an agent that runs as root); a read-only mount passes.
func (r rules) protected(path string) error {
	if err := r.owned(path); err != nil {
		return err
	}
	for p := path; ; p = filepath.Dir(p) {
		if r.writable(p) {
			return fmt.Errorf("this process can write %s (don't run the agent as root)", p)
		}
		if p == r.top || p == filepath.Dir(p) {
			return nil
		}
	}
}

// Find returns the path to launch runs with: dir's entry for b, with symbolic links resolved. It refuses an entry that
// this process could write and one whose content is not b.
func Find(dir string, b Binary) (string, error) { return defaultRules().find(dir, b) }

func (r rules) find(dir string, b Binary) (string, error) {
	path, err := filepath.EvalSymlinks(b.Path(dir))
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("%s: %w", b.Path(dir), ErrNotInstalled)
	}
	if err != nil {
		return "", err
	}
	if err := r.protected(path); err != nil {
		return "", fmt.Errorf("helper %s is not safe to launch runs with: %w", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || syscall.Access(path, accessExecute) != nil {
		return "", fmt.Errorf("helper %s is not an executable file", path)
	}
	got, err := digest(path)
	if err != nil {
		return "", err
	}
	if got != b.Digest {
		return "", fmt.Errorf("helper %s is not this binary: its SHA-256 is %s", path, got)
	}
	return path, nil
}

// Install puts b into dir and returns the entry's path. An entry that is already there with the same content is kept.
// Other entries are never touched: live runs use them. It fails when the result would not be root's alone.
func Install(dir string, b Binary) (string, error) { return defaultRules().install(dir, b) }

func (r rules) install(dir string, b Binary) (string, error) {
	path := b.Path(dir)
	if err := mkdirAll(filepath.Dir(path)); err != nil {
		return "", err
	}
	if got, err := digest(path); err != nil || got != b.Digest {
		if err := copyBinary(path, b); err != nil {
			return "", err
		}
	}
	if err := os.Chmod(path, 0o755); err != nil { //nolint:gosec // runs of any user execute it
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	if err := r.owned(resolved); err != nil {
		return "", fmt.Errorf("installed %s, but the agent would refuse it: %w", path, err)
	}
	return path, nil
}

// mkdirAll is os.MkdirAll with mode 0755 whatever the umask; folders that exist keep theirs.
func mkdirAll(dir string) error {
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if parent := filepath.Dir(dir); parent != dir {
		if err := mkdirAll(parent); err != nil {
			return err
		}
	}
	if err := os.Mkdir(dir, 0o755); errors.Is(err, os.ErrExist) { //nolint:gosec // the agent's user reads it
		return nil
	} else if err != nil {
		return err
	}
	return os.Chmod(dir, 0o755) //nolint:gosec // the agent's user reads it
}

// copyBinary writes b to path atomically and checks what it wrote.
func copyBinary(path string, b Binary) error {
	src, err := os.Open(b.Source)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(filepath.Dir(path), ".install-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // fails after the rename
	_, err = io.Copy(tmp, src)
	if err = errors.Join(err, tmp.Chmod(0o755), tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	got, err := digest(tmp.Name())
	if err != nil {
		return err
	}
	if got != b.Digest {
		return fmt.Errorf("copy of %s has another SHA-256 than the binary", b.Source)
	}
	return os.Rename(tmp.Name(), path)
}
