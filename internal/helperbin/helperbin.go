//go:build unix

// Package helperbin is the versioned, root-owned directory of helper binaries (ADR-0127). Runs call back into
// spaceman-agent (launch, lease-guard, mcp-bridge, hook, statusline) through a path fixed at launch, so with an external
// runner host every run is launched with a copy of the agent's own binary that stays where it is after an upgrade, and
// that neither the agent nor a run can replace.
//
// The layout is <dir>/<version>-<sha256>/spaceman-agent. An entry is written once and never changed afterwards,
// unless Install finds it damaged.
package helperbin

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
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
	return digestOf(f)
}

func digestOf(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// rules say what makes a path trustworthy. Tests change them: they don't run as root.
type rules struct {
	owner    uint32
	top      string // the highest folder checked; "" checks up to the root
	writable func(string) bool
	uid      func(os.FileInfo) (uint32, bool)
}

func defaultRules() rules {
	return rules{
		writable: func(p string) bool { return syscall.Access(p, accessWrite) == nil },
		uid: func(info os.FileInfo) (uint32, bool) {
			st, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				return 0, false
			}
			return st.Uid, true
		},
	}
}

// ownedInfo checks that p, which info describes, belongs to root and that no group or other user may write it.
func (r rules) ownedInfo(p string, info os.FileInfo) error {
	uid, ok := r.uid(info)
	if !ok {
		return fmt.Errorf("%s: its owner can't be read", p)
	}
	if uid != r.owner {
		return fmt.Errorf("%s is owned by user %d, not by root", p, uid)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is writable by its group or by everyone (mode %04o)", p, info.Mode().Perm())
	}
	return nil
}

// owned checks path and every folder above it with ownedInfo.
func (r rules) owned(path string) error {
	for p := path; ; p = filepath.Dir(p) {
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if err := r.ownedInfo(p, info); err != nil {
			return err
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

// Install puts b into dir and returns the entry's path. An entry that is already there and good is kept; one with other
// content, another owner or another mode is replaced. Other entries are never touched: live runs use them.
//
// It runs as root, so it writes nothing before every existing folder on the way is known to be root's alone, and it
// refuses symbolic links there. Everything is opened relative to a folder that was checked, never again by its full path:
// nobody but root can swap an entry of such a folder.
func Install(dir string, b Binary) (string, error) { return defaultRules().install(dir, b) }

func (r rules) install(dir string, b Binary) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	path := b.Path(dir)
	folder, err := r.openFolder(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer folder.Close()
	if r.good(folder, b) {
		return path, nil
	}
	if err := r.copyBinary(folder, b); err != nil {
		return "", fmt.Errorf("install %s: %w", path, err)
	}
	return path, nil
}

// openFolder opens dir one folder at a time from the top, and checks each before it goes on. Missing folders are created
// with mode 0755 whatever the umask; folders that exist keep theirs.
func (r rules) openFolder(dir string) (*os.File, error) {
	top := r.top
	if top == "" {
		top = "/"
	}
	rel, err := filepath.Rel(top, dir)
	if err != nil {
		return nil, err
	}
	folder, err := openAt(nil, top, unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	if err := r.checkFolder(folder); err != nil {
		return nil, errors.Join(err, folder.Close())
	}
	for name := range strings.SplitSeq(rel, "/") {
		next, err := r.enter(folder, name)
		_ = folder.Close() // only read
		if err != nil {
			return nil, err
		}
		folder = next
	}
	return folder, nil
}

// enter opens the folder name in parent, which was checked, and creates it when it is missing.
func (r rules) enter(parent *os.File, name string) (*os.File, error) {
	path := filepath.Join(parent.Name(), name)
	created := false
	folder, err := openAt(parent, name, unix.O_DIRECTORY, 0)
	if errors.Is(err, os.ErrNotExist) {
		err = unix.Mkdirat(int(parent.Fd()), name, 0o755)
		if created = err == nil; err != nil && !errors.Is(err, os.ErrExist) {
			return nil, &os.PathError{Op: "mkdir", Path: path, Err: err}
		}
		folder, err = openAt(parent, name, unix.O_DIRECTORY, 0)
	}
	if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
		return nil, fmt.Errorf("refusing to install: %s is a symbolic link or not a folder; name the real folder", path)
	}
	if err != nil {
		return nil, err
	}
	if created {
		err = folder.Chmod(0o755)
	}
	if err == nil {
		err = r.checkFolder(folder)
	}
	if err != nil {
		return nil, errors.Join(err, folder.Close())
	}
	return folder, nil
}

func (r rules) checkFolder(folder *os.File) error {
	info, err := folder.Stat()
	if err != nil {
		return err
	}
	if err := r.ownedInfo(folder.Name(), info); err != nil {
		return fmt.Errorf("refusing to install: %w. Use the real folder in runner.helpers_dir (not a symbolic link) that only root "+
			"can write, and pass the same path to `install-helper --dir`: the agent only looks in runner.helpers_dir. "+
			"For a folder that nothing else uses, as root run `chown root` and `chmod go-w` on %s; "+
			"never on the agent's own data directory, which the agent and its runs need", err, folder.Name())
	}
	return nil
}

// good says whether folder's entry can stay: a regular file of root's with mode 0755 and b's content.
func (r rules) good(folder *os.File, b Binary) bool {
	f, err := openAt(folder, Name, unix.O_NONBLOCK, 0) // doesn't wait for the writer of a named pipe
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode() != 0o755 || r.ownedInfo(f.Name(), info) != nil {
		return false
	}
	got, err := digestOf(f)
	return err == nil && got == b.Digest
}

// copyBinary writes b to folder's entry atomically and checks what it wrote.
func (r rules) copyBinary(folder *os.File, b Binary) (err error) {
	src, err := os.Open(b.Source)
	if err != nil {
		return err
	}
	defer src.Close()
	name := ".install-" + rand.Text()
	tmp, err := openAt(folder, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	dirFD := int(folder.Fd())
	defer func() {
		if err != nil {
			_ = unix.Unlinkat(dirFD, name, 0)
		}
	}()
	if err := errors.Join(r.fill(tmp, src, b), tmp.Close()); err != nil {
		return err
	}
	if err := unix.Renameat(dirFD, name, dirFD, Name); err != nil {
		return &os.LinkError{Op: "rename", Old: tmp.Name(), New: filepath.Join(folder.Name(), Name), Err: err}
	}
	return nil
}

func (r rules) fill(tmp, src *os.File, b Binary) error {
	if _, err := io.Copy(tmp, src); err != nil {
		return err
	}
	if err := errors.Join(tmp.Chmod(0o755), tmp.Sync()); err != nil {
		return err
	}
	info, err := tmp.Stat()
	if err != nil {
		return err
	}
	if err := r.ownedInfo(tmp.Name(), info); err != nil { // a file system that maps root to another user
		return err
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	got, err := digestOf(tmp)
	if err != nil {
		return err
	}
	if got != b.Digest {
		return fmt.Errorf("copy of %s has another SHA-256 than the binary", b.Source)
	}
	return nil
}

// openAt opens name in folder (nil: name is a full path) and never follows a symbolic link in its last part.
func openAt(folder *os.File, name string, flags int, perm uint32) (*os.File, error) {
	at, path := unix.AT_FDCWD, name
	if folder != nil {
		at, path = int(folder.Fd()), filepath.Join(folder.Name(), name)
	}
	fd, err := unix.Openat(at, name, flags|unix.O_NOFOLLOW|unix.O_CLOEXEC, perm)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}
