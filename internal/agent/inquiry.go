package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/aurimasniekis/go-spaceman/internal/harness"
	"github.com/aurimasniekis/go-spaceman/internal/obs"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
)

// The node's side of an inquiry run (ADR-0130): what is left of its launch payload, its folders, the last check before its
// program starts, and what its log says about settings of the account's organisation once the program has ended.
//
// Its folders are <data_dir>/inquiries/<hash of the run ID>/{config,work,home}, apart from every space and every other
// instance (SM-INQ-019). They stay after the run, for its transcript and log, until retention removes them (INQ-12).

// Why an inquiry run failed. Central shows a run's error to everyone who may read the space, so an inquiry run reports
// one of these, or one of inquiryErrors, and never what a program or the system said (SM-INQ-015).
const (
	errInquiryPayload = "the launch asks for something an inquiry run may not have"
	errInquiryVersion = "this node has no Claude Code version that is confirmed for inquiries"
	errInquiryFolders = "the inquiry's folders could not be made the way its launch needs them"
	errInquiryLock    = "the locked settings of the inquiry could not be established on this node"
	errInquiryOther   = "the inquiry run failed on its node"
)

// inquiryErrors are the other texts an inquiry run may report: fixed ones of the ordinary launch and of the run's end.
var inquiryErrors = []string{errInquiryPayload, errInquiryVersion, errInquiryFolders, errInquiryLock, errInquiryOther,
	"no valid lease for this space and generation", "herdr-core is not reachable", "harness not installed on this node",
	"resolve the Claude Code version", "pinned Claude Code version", "find the helper binary", "lease guard unavailable", "build launch",
	errRestartedBeforeStart, errUnguarded, orphanError, proto.InquiryNoSource}

// noInquirySources is Agent.pinSources until INQ-6 provides the real one.
func noInquirySources(context.Context, string, string) error {
	return errors.New("this node can't fetch an inquiry's repositories yet")
}

// inquiryError returns msg when it is one of the fixed texts, and errInquiryOther for anything else.
func inquiryError(msg string) string {
	if msg == "" || slices.Contains(inquiryErrors, msg) {
		return msg
	}
	return errInquiryOther
}

// lockInquiry returns the launch payload of an inquiry run with only what the locked launch takes. Settings, skills,
// folders, a repository and a dream are dropped: they change nothing, whoever set them. What would make it another launch
// (another harness, a conversation to resume, a gateway, a version that isn't confirmed) refuses it.
func lockInquiry(p proto.LaunchPayload) (proto.LaunchPayload, error) {
	token := p.Secrets[harness.ClaudeOAuthTokenEnv]
	switch {
	case p.Harness != harness.KindClaude:
		return p, errors.New("inquiries run on Claude Code only")
	case p.Resume || p.SessionID != "":
		return p, errors.New("an inquiry never resumes a conversation")
	case p.Gateway != nil:
		return p, errors.New("an inquiry doesn't go through a gateway")
	case p.HarnessVersion != "" && !harness.ClaudeInquiryVersionOK(p.HarnessVersion):
		return p, errors.New("the Claude Code version is not confirmed for inquiries")
	case token == "":
		return p, errors.New("an inquiry needs the account's setup token")
	case p.RunToken == "":
		return p, errors.New("an inquiry needs a run token")
	}
	return proto.LaunchPayload{Harness: p.Harness, Kind: proto.KindInquiry, Role: proto.RoleInquiry, InstanceID: p.InstanceID, Prompt: p.Prompt,
		SystemText: p.SystemText, Model: p.Model, HarnessVersion: p.HarnessVersion, RecordingMaxBytes: p.RecordingMaxBytes,
		RunToken: p.RunToken, Secrets: map[string]string{harness.ClaudeOAuthTokenEnv: token}}, nil
}

// inquiryBinary resolves the installed Claude Code of a node that doesn't manage it to its real path, and returns that
// with its version, which must be a confirmed one.
func inquiryBinary(ctx context.Context, h harness.Harness, bin string) (path, version string, err error) {
	if path, err = exec.LookPath(bin); err != nil {
		return "", "", err
	}
	if path, err = filepath.Abs(path); err != nil {
		return "", "", err
	}
	if path, err = filepath.EvalSymlinks(path); err != nil {
		return "", "", err
	}
	info := h.Detect(ctx, path)
	if !info.Available || !harness.ClaudeInquiryVersionOK(info.Version) {
		return "", "", fmt.Errorf("the installed Claude Code is %q", info.Version)
	}
	return path, info.Version, nil
}

// inquiryDirs are the folders of one inquiry run (real paths).
type inquiryDirs struct {
	root, config, work, home string
	// started is set while the run's program may exist: the folders are then kept.
	started bool
}

// inquiryRoot is the folder of an inquiry run. Its name is a hash, so it tells nothing about the run, and is the same
// however the ID is written.
func (a *Agent) inquiryRoot(runID string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(runID)))
	return filepath.Join(a.o.DataDir, "inquiries", hex.EncodeToString(sum[:16]))
}

// makeInquiryDirs makes the run's folders. A folder that exists already is refused: Claude Code writes settings files into
// a configuration folder, so none is used twice.
func (a *Agent) makeInquiryDirs(runID string) (inquiryDirs, error) {
	base := filepath.Dir(a.inquiryRoot(runID))
	if err := os.Mkdir(base, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return inquiryDirs{}, err
	}
	if err := privateDir(base); err != nil {
		return inquiryDirs{}, err
	}
	real, err := filepath.EvalSymlinks(base)
	if err != nil {
		return inquiryDirs{}, err
	}
	if real, err = filepath.Abs(real); err != nil {
		return inquiryDirs{}, err
	}
	root := filepath.Join(real, filepath.Base(a.inquiryRoot(runID)))
	if pathsOverlap(realPath(filepath.Join(a.o.DataDir, "spaces")), root) {
		return inquiryDirs{}, errors.New("the folder is inside the spaces")
	}
	if err := neutralPath(root); err != nil {
		return inquiryDirs{}, err
	}
	if err := noRepository(root); err != nil {
		return inquiryDirs{}, err
	}
	d := inquiryDirs{root: root, config: filepath.Join(root, "config"), work: filepath.Join(root, "work"), home: filepath.Join(root, "home")}
	if err := os.Mkdir(root, 0o700); err != nil {
		return inquiryDirs{}, err // also when it exists: it is another launch's
	}
	for _, p := range []string{d.config, d.work, d.home} {
		if err := os.Mkdir(p, 0o700); err != nil {
			d.discard()
			return inquiryDirs{}, err
		}
	}
	return d, nil
}

// noRepository refuses a path that is part of a repository, whose files and history Claude Code would name. What can't be
// looked at counts as one.
func noRepository(path string) error {
	for p := path; ; p = filepath.Dir(p) {
		if _, err := os.Lstat(filepath.Join(p, ".git")); !errors.Is(err, fs.ErrNotExist) {
			return errors.New("the folder is inside a repository")
		}
		if p == filepath.Dir(p) {
			return nil
		}
	}
}

// discard removes the folders of a launch that started no program.
func (d *inquiryDirs) discard() {
	if d.root != "" && !d.started {
		_ = os.RemoveAll(d.root)
	}
}

// privateDir checks that path is a folder itself, not a link to one, that only its owner can enter.
func privateDir(path string) error {
	fi, err := os.Lstat(path)
	switch {
	case err != nil:
		return err
	case !fi.IsDir():
		return fmt.Errorf("%s is not a folder", path)
	case fi.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("%s is open to other users", path)
	}
	return nil
}

// neutralPath refuses a path that names a user or this host, which the model would be told (SM-INQ-006): one under the
// home folders, or with a part that is the user's or the host's name. The agent's own name is no secret, also where it is
// the user's.
func neutralPath(path string) error {
	for _, h := range []string{"/home", "/Users", "/root"} {
		if within(path, h) {
			return errors.New("the data folder is in a user's home folder")
		}
	}
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	u, err := user.Current()
	if err != nil {
		return err
	}
	short, _, _ := strings.Cut(host, ".")
	for part := range strings.SplitSeq(path, string(filepath.Separator)) {
		for _, name := range []string{host, short, u.Username} {
			if name != "" && strings.EqualFold(part, name) && part != "spaceman-agent" {
				return errors.New("the data folder's path names the user or the host")
			}
		}
	}
	return nil
}

// managedSettingsPaths are where Claude Code reads settings an administrator put on the machine, which no flag turns off.
func managedSettingsPaths() []string {
	paths := []string{"/etc/claude-code", "/Library/Application Support/ClaudeCode", "/Library/Managed Preferences/com.anthropic.claudecode.plist"}
	if u, err := user.Current(); err == nil {
		paths = append(paths, filepath.Join("/Library/Managed Preferences", u.Username, "com.anthropic.claudecode.plist"))
	}
	return paths
}

// write writes the launch's files, each of them new.
func (d *inquiryDirs) write(l harness.Launch) error {
	for path, content := range l.Files {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // a fixed name in the run's own folders
		if err != nil {
			return err
		}
		_, err = f.Write(content)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// verify checks, right before the program starts, that all the lock rests on is as the launch made it: no managed settings
// on the machine, no repository around the folders, the files as they were written, and nothing else in the run's folders.
// What can't be read refuses the launch like what is wrong.
func (d *inquiryDirs) verify(l harness.Launch, managed []string) error {
	for _, p := range managed {
		if _, err := os.Lstat(p); !errors.Is(err, fs.ErrNotExist) {
			return errors.New("the node has managed Claude Code settings, or it can't be told")
		}
	}
	if err := noRepository(d.root); err != nil { // one may have appeared while the launch waited
		return err
	}
	want := map[string][]string{d.root: {"config", "home", "work"}, d.config: nil, d.work: nil, d.home: nil}
	for path, content := range l.Files {
		fi, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("%s is not a file", path)
		}
		got, err := os.ReadFile(path) //nolint:gosec // a fixed name in the run's own folders
		if err != nil {
			return err
		}
		if !bytes.Equal(got, content) {
			return fmt.Errorf("%s has changed", path)
		}
		if dir := filepath.Dir(path); dir == d.config {
			want[dir] = append(want[dir], filepath.Base(path))
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(want)) {
		if err := privateDir(dir); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		slices.Sort(want[dir])
		if !slices.Equal(names, want[dir]) { // remote-settings.json among them
			return fmt.Errorf("%s holds something the launch did not put there", dir)
		}
	}
	return nil
}

// inquiryLogMax bounds the debug log that is read. A run lasts minutes and reads little, so a larger one is not its own.
const inquiryLogMax = 64 << 20

// checkInquirySettings reads what an inquiry run's log says about settings of the account's organisation and journals it,
// once: the program must have ended (SM-INQ-009). r is the journal's row. Callers hold the run's observe lock.
func (a *Agent) checkInquirySettings(ctx context.Context, r runRow) {
	if r.Kind != proto.KindInquiry || r.InquirySettings != "" {
		return
	}
	res := readInquirySettings(filepath.Join(a.inquiryRoot(r.RunID), "config", harness.ClaudeDebugLog))
	if err := a.j.setRunInquirySettings(ctx, r.RunID, res); err != nil {
		a.log.Error("journal an inquiry's settings check", slog.String(obs.FieldRunID, r.RunID), obs.Err(err))
	}
	if res != proto.InquirySettingsNone {
		a.log.Warn("the inquiry run does not count: its log does not say that the account has no organisation settings",
			slog.String(obs.FieldRunID, r.RunID), slog.String("settings", res)) // never a line of the log
	}
}

// readInquirySettings is the check itself. A log that is there but is no plain file, can't be read or is too large was not
// left that way by Claude Code.
func readInquirySettings(path string) string {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) //nolint:gosec // a fixed name in the run's own folder
	if errors.Is(err, fs.ErrNotExist) {
		return proto.InquirySettingsMissing
	}
	if err != nil {
		return proto.InquirySettingsUnexpected
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return proto.InquirySettingsUnexpected
	}
	b, err := io.ReadAll(io.LimitReader(f, inquiryLogMax+1))
	if err != nil || len(b) > inquiryLogMax {
		return proto.InquirySettingsUnexpected
	}
	return harness.ClaudeInquirySettings(string(b))
}

// setRunInquirySettings records an inquiry run's settings check. The first one stays.
func (j *Journal) setRunInquirySettings(ctx context.Context, runID, res string) error {
	return j.s.W().TxNamed(ctx, "journal.inquiry_settings", func(tx *store.Tx) error {
		_, err := tx.SQL.ExecContext(ctx, `UPDATE runs SET inquiry_settings = ? WHERE run_id = ? AND inquiry_settings = ''`, res, runID)
		return err
	})
}
