package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// nestedEnv is a space folder with the pushed repositories app and lib.
type nestedEnv struct {
	g                  *projectGit
	space, app, origin string
}

func newNestedEnv(t *testing.T) *nestedEnv {
	t.Helper()
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	root := realPath(t.TempDir())
	e := &nestedEnv{g: g, space: filepath.Join(root, "space"), origin: filepath.Join(root, "origin")}
	e.app = filepath.Join(e.space, "app")
	for _, name := range []string{"app", "lib"} {
		bare, dir := filepath.Join(e.origin, name+".git"), filepath.Join(e.space, name)
		gitRun(t, root, "init", "-q", "--bare", "-b", "main", bare)
		gitRun(t, root, "clone", "-q", bare, dir)
		gitRun(t, dir, "checkout", "-q", "-b", "main")
		writeFile(t, filepath.Join(dir, "README.md"), name+"\n")
		writeFile(t, filepath.Join(dir, "docs", "a", "f.md"), "f\n")
		e.commit(t, dir)
		gitRun(t, dir, "push", "-q", "-u", "origin", "main")
	}
	return e
}

// commit commits everything in dir and returns the commit.
func (e *nestedEnv) commit(t *testing.T, dir string) string {
	t.Helper()
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-q", "-m", "work")
	return gitRun(t, dir, "rev-parse", "HEAD")
}

// clone clones lib to dir with an unpushed commit, which it returns, a stash and an uncommitted file.
func (e *nestedEnv) clone(t *testing.T, dir string, args ...string) string {
	t.Helper()
	gitRun(t, e.space, append(append([]string{"clone", "-q"}, args...), filepath.Join(e.origin, "lib.git"), dir)...)
	return e.work(t, dir)
}

func (e *nestedEnv) work(t *testing.T, dir string) string {
	t.Helper()
	writeFile(t, filepath.Join(dir, "README.md"), "stashed\n")
	gitRun(t, dir, "stash", "push", "-q")
	writeFile(t, filepath.Join(dir, "work.txt"), "unpushed\n")
	head := e.commit(t, dir)
	writeFile(t, filepath.Join(dir, "README.md"), "uncommitted\n")
	return head
}

// kept fails unless what work made is in dir.
func (e *nestedEnv) kept(t *testing.T, dir, head string) {
	t.Helper()
	if got := gitRun(t, dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("commit %s, want %s", got, head)
	}
	if got := gitRun(t, dir, "stash", "list", "--format=%H"); got == "" || strings.Contains(got, "\n") {
		t.Fatalf("stashes: %q", got)
	}
	if got := readFile(t, filepath.Join(dir, "README.md")); got != "uncommitted\n" {
		t.Fatalf("uncommitted file: %q", got)
	}
}

// check inspects the space folder and returns app's report and every other error.
func (e *nestedEnv) check(t *testing.T) (proto.RepoCheck, []string) {
	t.Helper()
	repos, _, _, errs := e.g.inspectSpace(context.Background(), e.space)
	i := slices.IndexFunc(repos, func(r proto.RepoCheck) bool { return r.Path == "app" })
	if i < 0 {
		t.Fatalf("app is not reported: %+v %v", repos, errs)
	}
	for j, r := range repos {
		if j == i {
			continue
		}
		if r.Error != "" {
			errs = append(errs, r.Path+": "+r.Error)
		}
		for _, n := range r.Nested {
			errs = append(errs, n.Path+": "+n.WayOut)
		}
		for _, w := range r.Worktrees {
			if w.Error != "" {
				errs = append(errs, w.Path+": "+w.Error)
			}
		}
	}
	return repos[i], errs
}

func (e *nestedEnv) export(t *testing.T) error {
	t.Helper()
	out := filepath.Join(t.TempDir(), "b")
	_, err := e.g.exportRepo(context.Background(), e.space, "app", out)
	if _, serr := os.Lstat(out); err != nil && !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("a refused export wrote a bundle (%v)", serr)
	}
	return err
}

// passes fails unless the whole space can be relocated and app exported.
func (e *nestedEnv) passes(t *testing.T) proto.RepoCheck {
	t.Helper()
	rc, errs := e.check(t)
	if rc.Error != "" || len(rc.Nested) > 0 || len(errs) > 0 {
		t.Fatalf("must pass: %q %+v %q", rc.Error, rc.Nested, errs)
	}
	for _, w := range rc.Worktrees {
		if w.Error != "" {
			t.Fatalf("worktree %s must pass: %s", w.Path, w.Error)
		}
	}
	if err := e.export(t); err != nil {
		t.Fatal(err)
	}
	return rc
}

func nestedPaths(rc proto.RepoCheck) []string {
	var p []string
	for _, n := range rc.Nested {
		p = append(p, n.Path)
	}
	return p
}

// blocked fails unless the check names path, as a nested repository or a worktree, and the export refuses by that name.
// It returns the text that says how to go on.
func (e *nestedEnv) blocked(t *testing.T, path string) string {
	t.Helper()
	rc, _ := e.check(t)
	var texts []string
	for _, n := range rc.Nested {
		if n.Path == path {
			texts = append(texts, n.WayOut)
		}
	}
	for _, w := range rc.Worktrees {
		if w.Path == path && w.Error != "" {
			texts = append(texts, w.Error)
		}
	}
	if len(texts) != 1 {
		t.Fatalf("%s must be named once: %q %+v %+v", path, rc.Error, rc.Nested, rc.Worktrees)
	}
	if err := e.export(t); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("the export must refuse and name %s: %v", path, err)
	}
	return texts[0]
}

// noCommand fails when a way out has a command that moves something or changes a worktree's links.
func noCommand(t *testing.T, text string) {
	t.Helper()
	for _, c := range []string{"mv ", "worktree move", "worktree repair", "<a new folder"} {
		if strings.Contains(text, c) {
			t.Fatalf("the text must not have %q: %q", c, text)
		}
	}
}

// follow runs the first command of a way out as printed, with to as the new folder.
func follow(t *testing.T, dir, text, to string) {
	t.Helper()
	i := strings.IndexByte(text, '"')
	if i < 0 {
		t.Fatalf("no command: %q", text)
	}
	cmd, _, _ := strings.Cut(text[i+1:], "\"")
	sh(t, dir, strings.ReplaceAll(cmd, newInside, shellQuote(to)))
}

// A Git repository inside a work tree is a commit pointer to git: a relocation would carry none of its files. The check
// names it and the export refuses, and git never runs anything its configuration names.
func TestRelocationRefusesNestedRepositories(t *testing.T) {
	e := newNestedEnv(t)
	app, wt := e.app, filepath.Join(e.space, "worktrees", "wt")
	gitRun(t, app, "worktree", "add", "-q", "-b", "wt", wt)

	// Unpushed and uncommitted work, and configuration that would run a program.
	tool := filepath.Join(app, "tool")
	e.clone(t, tool)
	ran := filepath.Join(t.TempDir(), "ran")
	writeFile(t, filepath.Join(tool, ".git", "info", "attributes"), "* filter=x\n")
	for _, k := range []string{"filter.x.clean", "filter.x.smudge", "core.fsmonitor"} {
		gitRun(t, tool, "config", k, "touch '"+ran+"'; cat")
	}
	// No commit yet, deeper in an untracked folder.
	gitRun(t, e.space, "init", "-q", filepath.Join(app, "scratch", "deep", "new"))
	writeFile(t, filepath.Join(app, "scratch", "deep", "new", "a"), "a\n")
	// Above the folder of the only files git lists, which are tracked: the files are carried, the history is not.
	gitRun(t, e.space, "init", "-q", filepath.Join(app, "docs"))
	// In a linked worktree.
	gitRun(t, e.space, "init", "-q", filepath.Join(wt, "sub"))
	// Ignored folders stay behind like every ignored file; the report's fixed sentence says so.
	writeFile(t, filepath.Join(app, ".gitignore"), "/ignored/\n")
	gitRun(t, e.space, "init", "-q", filepath.Join(app, "ignored"))
	// The repository's own worktree inside its folder is carried as a worktree, not named here.
	gitRun(t, app, "worktree", "add", "-q", "-b", "inside", filepath.Join(app, "inside"), "main")

	rc, errs := e.check(t)
	if len(errs) > 0 || rc.Error != "" {
		t.Fatalf("inspect: %v %q", errs, rc.Error)
	}
	if want := []string{"app/docs", "app/scratch/deep/new", "app/tool", "worktrees/wt/sub"}; !slices.Equal(nestedPaths(rc), want) {
		t.Fatalf("nested %q; want %q", nestedPaths(rc), want)
	}
	if !strings.Contains(rc.Nested[0].WayOut, "count as deleted") || strings.Contains(rc.Nested[2].WayOut, "count as deleted") {
		t.Fatalf("only the folder with tracked files says what a move does to them: %+v", rc.Nested)
	}
	if err := e.export(t); err == nil || !strings.Contains(err.Error(), "app/tool") {
		t.Fatalf("the export must refuse and name the repository: %v", err)
	}
	if _, serr := os.Lstat(ran); !errors.Is(serr, fs.ErrNotExist) {
		t.Fatalf("the nested repository's program ran (%v)", serr)
	}
}

// A nested clone that was added to the index, committed or not, is a gitlink without a .gitmodules.
func TestRelocationRefusesAddedClone(t *testing.T) {
	e := newNestedEnv(t)
	e.clone(t, filepath.Join(e.app, "tool"))
	refused := func(when string) {
		t.Helper()
		rc, _ := e.check(t)
		if !strings.Contains(rc.Error, "submodule tool ") {
			t.Fatalf("%s: the check must name it: %q", when, rc.Error)
		}
		if err := e.export(t); err == nil || !strings.Contains(err.Error(), "submodule tool ") {
			t.Fatalf("%s: the export must refuse and name it: %v", when, err)
		}
	}
	gitRun(t, e.app, "add", "tool")
	refused("added")
	gitRun(t, e.app, "commit", "-q", "-m", "tool")
	gitRun(t, e.app, "push", "-q")
	refused("pushed")
	gitRun(t, e.app, "rm", "-q", "--cached", "tool")
	refused("removed from the index")
}

// What is at the folder of a worktree that was deleted without "git worktree remove" is not that worktree, though git
// still lists it. A text's command, run as printed, lets the relocation go on and loses nothing.
func TestRelocationRefusesTakenWorktreeFolder(t *testing.T) {
	for name, tc := range map[string]struct {
		at      string // the worktree's folder in the space
		ignored bool
		arrange func(t *testing.T, e *nestedEnv, wt string) string // returns the commit of what is there now
		stays   bool                                               // the command does not move the folder
		none    bool                                               // there is no command
		want    string
	}{
		"clone": {at: "worktrees/wt", arrange: func(t *testing.T, e *nestedEnv, wt string) string {
			removeAll(t, wt)
			return e.clone(t, wt)
		}, want: "another Git repository"},
		"clone in an ignored folder": {at: "app/wts/wt", ignored: true, arrange: func(t *testing.T, e *nestedEnv, wt string) string {
			removeAll(t, wt)
			return e.clone(t, wt)
		}, want: "another Git repository"},
		"clone in a folder that is not ignored": {at: "app/wts/wt", arrange: func(t *testing.T, e *nestedEnv, wt string) string {
			removeAll(t, wt)
			return e.clone(t, wt)
		}, want: "another Git repository"},
		"worktree of a sibling": {at: "app/wts/wt", ignored: true, arrange: func(t *testing.T, e *nestedEnv, wt string) string {
			removeAll(t, wt)
			gitRun(t, filepath.Join(e.space, "lib"), "worktree", "add", "-q", "-b", "sib", wt)
			return e.work(t, wt)
		}, none: true, want: "It is a worktree of the repository with the Git folder"},
		"another worktree of the repository": {at: "worktrees/wt", none: true, arrange: func(t *testing.T, e *nestedEnv, wt string) string {
			removeAll(t, wt)
			from := wt + "-from"
			gitRun(t, e.app, "worktree", "add", "-q", "-b", "from", from)
			adm := gitRun(t, from, "rev-parse", "--absolute-git-dir")
			if err := os.Rename(from, wt); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(adm, "gitdir"), wt+"/.git\n")
			return e.work(t, wt)
		}, want: "two entries"},
		"the worktree with a broken link": {at: "worktrees/wt", stays: true, arrange: func(t *testing.T, e *nestedEnv, wt string) string {
			head := e.work(t, wt)
			writeFile(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(e.app, ".git", "worktrees", "no")+"\n")
			return head
		}, want: "do not name each other"},
		"the worktree with an entry that names no .git": {at: "worktrees/wt", stays: true, arrange: func(t *testing.T, e *nestedEnv, wt string) string {
			head := e.work(t, wt)
			writeFile(t, filepath.Join(gitRun(t, wt, "rev-parse", "--absolute-git-dir"), "gitdir"), wt+"\n")
			return head
		}, want: "do not name each other"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newNestedEnv(t)
			if tc.ignored {
				writeFile(t, filepath.Join(e.app, ".gitignore"), "/wts/\n")
				e.commit(t, e.app)
				gitRun(t, e.app, "push", "-q")
			}
			wt := filepath.Join(e.space, filepath.FromSlash(tc.at))
			gitRun(t, e.app, "worktree", "add", "-q", "-b", "wt", wt)
			head := tc.arrange(t, e, wt)
			text := e.blocked(t, tc.at)
			if !strings.Contains(text, tc.want) {
				t.Fatalf("want %q: %q", tc.want, text)
			}
			if tc.none {
				noCommand(t, text)
				return
			}
			to := filepath.Join(e.space, "own folder")
			follow(t, e.space, text, to)
			if tc.stays {
				to = wt
			}
			e.kept(t, to, head)
			e.passes(t)
		})
	}
}

// A locked worktree whose folder is gone blocks with SpaceMan's own way out.
func TestRelocationLockedMissingWorktree(t *testing.T) {
	e := newNestedEnv(t)
	wt := filepath.Join(e.space, "worktrees", "wt")
	gitRun(t, e.app, "worktree", "add", "-q", "-b", "wt", wt)
	gitRun(t, e.app, "worktree", "lock", wt)
	removeAll(t, wt)
	text := e.blocked(t, "worktrees/wt")
	if !strings.Contains(text, "is locked") {
		t.Fatalf("text %q", text)
	}
	follow(t, e.space, text, "")
	e.passes(t)
}

// The one command that moves something, run as printed: nothing of the repository is lost, and it is carried.
func TestNestedWayOutMove(t *testing.T) {
	e := newNestedEnv(t)
	tool := filepath.Join(e.app, "it's a tool")
	e.clone(t, tool)
	gitRun(t, tool, "checkout", "-q", "--detach")
	gitRun(t, tool, "commit", "-q", "--allow-empty", "-m", "on no branch")
	head := gitRun(t, tool, "rev-parse", "HEAD")
	text := e.blocked(t, "app/it's a tool")
	if !strings.Contains(text, "(\"mv "+shellQuote(tool)+" "+newInside+"\")") {
		t.Fatalf("want a plain mv: %q", text)
	}
	own := filepath.Join(e.space, "own folder")
	follow(t, e.space, text, own)
	e.kept(t, own, head)
	e.passes(t)
	e.kept(t, filepath.Join(e.restored(t, "own folder"), "own folder"), head)
}

// A tracked folder can be a file or a symbolic link by now. Neither is a nested repository, wherever the link leads.
func TestReplacedTrackedFolderIsNotNested(t *testing.T) {
	e := newNestedEnv(t)
	docs := filepath.Join(e.app, "docs")
	removeAll(t, docs)
	writeFile(t, docs, "a file now\n")
	if rc := e.passes(t); rc.Dirty == 0 {
		t.Fatalf("the change must be reported: %+v", rc)
	}
	removeAll(t, docs)
	if err := os.Symlink(filepath.Join("..", "lib"), docs); err != nil {
		t.Fatal(err)
	}
	e.passes(t)
}

// detached gives the repository at dir a worktree at wt with a commit on no branch, which it returns, and an uncommitted
// file.
func (e *nestedEnv) detached(t *testing.T, dir, wt string) string {
	t.Helper()
	gitRun(t, dir, "worktree", "add", "-q", "--detach", wt)
	return e.detachedWork(t, wt)
}

func (e *nestedEnv) detachedWork(t *testing.T, wt string) string {
	t.Helper()
	writeFile(t, filepath.Join(wt, "detached.txt"), "on no branch\n")
	head := e.commit(t, wt)
	writeFile(t, filepath.Join(wt, "dirty.txt"), "uncommitted\n")
	return head
}

// restored exports the repository at rel and restores it in a new space folder, which it returns.
func (e *nestedEnv) restored(t *testing.T, rel string) string {
	t.Helper()
	bundle, dest := filepath.Join(t.TempDir(), "b"), t.TempDir()
	ex, err := e.g.exportRepo(context.Background(), e.space, rel, bundle)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.g.restoreRepo(context.Background(), dest, ex, bundle); err != nil {
		t.Fatal(err)
	}
	return dest
}

// keptDetached fails unless what detached made is in the worktree at dir.
func keptDetached(t *testing.T, dir, head string) {
	t.Helper()
	if got := gitRun(t, dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("detached commit %s, want %s", got, head)
	}
	if got := readFile(t, filepath.Join(dir, "dirty.txt")); got != "uncommitted\n" {
		t.Fatalf("uncommitted file: %q", got)
	}
}

func (e *nestedEnv) ignore(t *testing.T, dir, pattern string) {
	t.Helper()
	writeFile(t, filepath.Join(dir, ".git", "info", "exclude"), pattern+"\n")
}

// A worktree renamed without git is repaired: the command moves nothing.
func TestNestedWayOutRepair(t *testing.T) {
	arrange := func(t *testing.T) (*nestedEnv, string) {
		e := newNestedEnv(t)
		writeFile(t, filepath.Join(e.app, "README.md"), "stashed\n")
		gitRun(t, e.app, "stash", "push", "-q")
		a := filepath.Join(e.app, "wts", "a")
		head := e.detached(t, e.app, a)
		writeFile(t, filepath.Join(a, "staged.txt"), "staged\n")
		gitRun(t, a, "add", "staged.txt")
		rename(t, a, filepath.Join(e.app, "wts", "b"))
		return e, head
	}
	t.Run("the only one", func(t *testing.T) {
		t.Parallel()
		e, head := arrange(t)
		follow(t, e.space, e.blocked(t, "app/wts/b"), "")
		e.passes(t)
		dest := e.restored(t, "app")
		keptDetached(t, filepath.Join(dest, "app", "wts", "b"), head)
		if got := readFile(t, filepath.Join(dest, "app", "wts", "b", "staged.txt")); got != "staged\n" {
			t.Fatalf("staged file: %q", got)
		}
		if got := gitRun(t, filepath.Join(dest, "app"), "stash", "list"); got == "" {
			t.Fatal("the stash is gone")
		}
	})
	// git's repair would also give the folder of the old entry to app, and cut lib's worktree off.
	t.Run("another entry's folder is taken", func(t *testing.T) {
		t.Parallel()
		e, _ := arrange(t)
		taken := filepath.Join(e.space, "worktrees", "wt")
		gitRun(t, e.app, "worktree", "add", "-q", "--detach", taken)
		removeAll(t, taken)
		e.detached(t, filepath.Join(e.space, "lib"), taken)
		text := e.blocked(t, "app/wts/b")
		noCommand(t, text)
		if !strings.Contains(text, "Git has it at "+shellQuote(filepath.Join(e.app, "wts", "a"))) {
			t.Fatalf("the text must name the old folder: %q", text)
		}
	})
}

// Where a move could cut a worktree off, or SpaceMan can't tell, no command is printed, and what is there is named.
func TestNestedWayOutWithoutCommand(t *testing.T) {
	const unsure = "could not look at everything"
	inner := func(tool string) string { return filepath.Join(tool, ".wts", "x") }
	// plain makes a clone with an ignored folder for what the case puts in it.
	plain := func(t *testing.T, e *nestedEnv, tool string) {
		e.clone(t, tool)
		e.ignore(t, tool, "/.wts/")
	}
	// closed makes a clone with a folder that can't be read.
	closed := func(mode os.FileMode) func(*testing.T, *nestedEnv, string) []string {
		return func(t *testing.T, e *nestedEnv, tool string) []string {
			if os.Geteuid() == 0 {
				t.Skip("root reads everything")
			}
			plain(t, e, tool)
			writeFile(t, filepath.Join(inner(tool), "a"), "a\n")
			if err := os.Chmod(inner(tool), mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(inner(tool), 0o700) }) //nolint:gosec // a test folder
			return []string{unsure}
		}
	}
	for name, tc := range map[string]struct {
		folder  string                                                 // of the nested repository in app; "tool" when empty
		arrange func(t *testing.T, e *nestedEnv, tool string) []string // returns what the text must have
	}{
		"its worktree inside": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			plain(t, e, tool)
			e.detached(t, tool, inner(tool))
			return []string{shellQuote(inner(tool))}
		}},
		"its worktree outside": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			plain(t, e, tool)
			wt := filepath.Join(e.space, "worktrees", "w")
			e.detached(t, tool, wt)
			return []string{shellQuote(wt)}
		}},
		"its worktree outside with relative links": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			plain(t, e, tool)
			e.ignore(t, e.app, "/.ign/")
			gitRun(t, tool, "config", "worktree.useRelativePaths", "true")
			wt := filepath.Join(e.app, ".ign", "x")
			e.detached(t, tool, wt)
			return []string{shellQuote(wt)}
		}},
		"its worktree renamed without git": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			plain(t, e, tool)
			e.detached(t, tool, inner(tool))
			rename(t, inner(tool), inner(tool)+"y")
			return []string{shellQuote(inner(tool)), shellQuote(inner(tool) + "y")}
		}},
		"its worktree with a name that can't be printed": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			plain(t, e, tool)
			e.detached(t, tool, inner(tool)+"\ty")
			return []string{shellQuote(inner(tool) + "?y")}
		}},
		"worktree of the outer repository inside": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			plain(t, e, tool)
			e.detached(t, e.app, inner(tool))
			return []string{shellQuote(inner(tool))}
		}},
		"worktree of a sibling inside": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			plain(t, e, tool)
			e.detached(t, filepath.Join(e.space, "lib"), inner(tool))
			return []string{shellQuote(inner(tool))}
		}},
		"worktree of a sibling in its git folder": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			plain(t, e, tool)
			wt := filepath.Join(tool, ".git", "x")
			e.detached(t, filepath.Join(e.space, "lib"), wt)
			return []string{shellQuote(wt)}
		}},
		"repositories nested deeper": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			plain(t, e, tool)
			deep, bare := filepath.Join(inner(tool), "deep"), filepath.Join(tool, ".wts", "bare")
			e.clone(t, deep)
			gitRun(t, e.space, "init", "-q", "--bare", bare)
			return []string{shellQuote(deep), shellQuote(bare)}
		}},
		"many repositories": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			plain(t, e, tool)
			for _, n := range []string{"1", "2", "3", "4", "5", "6", "7"} {
				if err := os.MkdirAll(filepath.Join(inner(tool), n, ".git"), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			return []string{shellQuote(filepath.Join(inner(tool), "5")) + " and 2 more"}
		}},
		"worktree of a sibling": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			lib := filepath.Join(e.space, "lib")
			e.ignore(t, lib, "/.wts/")
			e.detached(t, lib, tool)
			e.detached(t, lib, inner(tool))
			return []string{shellQuote(filepath.Join(lib, ".git")), shellQuote(inner(tool))}
		}},
		"worktree of a bare repository": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			bare := filepath.Join(e.space, "bare.git")
			gitRun(t, e.space, "clone", "-q", "--bare", filepath.Join(e.origin, "lib.git"), bare)
			e.detached(t, bare, tool)
			return []string{shellQuote(bare)}
		}},
		"git folder elsewhere in the space": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			data, wt := filepath.Join(e.space, "git data"), filepath.Join(e.space, "worktrees", "w")
			e.clone(t, tool, "--separate-git-dir", data)
			e.detached(t, tool, wt)
			return []string{shellQuote(data), shellQuote(wt)}
		}},
		"git folder outside the space": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			data := filepath.Join(realPath(t.TempDir()), "data")
			e.clone(t, tool, "--separate-git-dir", data)
			return []string{shellQuote(data)}
		}},
		"git folder inside under another name": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			e.clone(t, tool)
			rename(t, filepath.Join(tool, ".git"), filepath.Join(tool, ".real"))
			writeFile(t, filepath.Join(tool, ".git"), "gitdir: .real\n")
			return []string{shellQuote(filepath.Join(tool, ".real"))}
		}},
		"link to a sibling's git folder": {arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			data := filepath.Join(e.space, "lib", ".git")
			writeFile(t, filepath.Join(tool, ".git"), "gitdir: "+data+"\n")
			return []string{shellQuote(data)}
		}},
		"broken link": {arrange: func(t *testing.T, _ *nestedEnv, tool string) []string {
			writeFile(t, filepath.Join(tool, ".git"), "gitdir: no\n")
			writeFile(t, filepath.Join(tool, "a"), "a\n")
			return []string{"can't tell where its Git folder is"}
		}},
		"incomplete git folder": {arrange: func(t *testing.T, _ *nestedEnv, tool string) []string {
			writeFile(t, filepath.Join(tool, ".git", "HEAD"), "ref: refs/heads/main\n")
			writeFile(t, filepath.Join(tool, "a"), "a\n")
			return []string{"not a complete Git folder"}
		}},
		"name that can't be printed": {folder: "to\tol", arrange: func(t *testing.T, e *nestedEnv, tool string) []string {
			e.clone(t, tool)
			return []string{"can't be shown"}
		}},
		"folder that can't be listed":      {arrange: closed(0o100)},
		"folder that can't be looked into": {arrange: closed(0o400)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newNestedEnv(t)
			folder := tc.folder
			if folder == "" {
				folder = "tool"
			}
			want := tc.arrange(t, e, filepath.Join(e.app, folder))
			text := e.blocked(t, "app/"+folder)
			noCommand(t, text)
			for _, w := range append(want, "Don't move this folder", "commit and push", "also those on no branch",
				"does not have its commits", "drops commits that are on no branch", "ignored files") {
				if !strings.Contains(text, w) {
					t.Fatalf("the text must have %q: %q", w, text)
				}
			}
			unnamed := slices.Contains(want, unsure) || name == "many repositories"
			if strings.Contains(text, "those are not all named here") != unnamed {
				t.Fatalf("whether everything is named: %q", text)
			}
			if strings.Contains(text, unsure) != slices.Contains(want, unsure) {
				t.Fatalf("whether it looked at everything: %q", text)
			}
		})
	}
}

// The look into a nested repository is bounded, and one that did not see everything says so.
func TestCutOffBounded(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"a", "b", "c"} {
		writeFile(t, filepath.Join(dir, n), n)
	}
	// The folder itself counts too.
	ctx := context.Background()
	if found, all, tooMany := cutOff(ctx, filepath.Join(dir, ".git"), dir, 4); len(found) > 0 || !all || tooMany {
		t.Fatalf("within the bound: %q %v %v", found, all, tooMany)
	}
	if _, all, tooMany := cutOff(ctx, filepath.Join(dir, ".git"), dir, 3); all || !tooMany {
		t.Fatal("a bound that was reached must not count as everything")
	}
	const over = "It holds more than 3 files and folders"
	const rebuild = "Deleting folders that can be rebuilt"
	text := wayOutWithin(ctx, dir, dir, 3)
	for _, want := range []string{over, rebuild, "no work of yours", "those are not all named here"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the text must have %q: %q", want, text)
		}
	}
	if text := wayOutWithin(ctx, dir, dir, 4); strings.Contains(text, rebuild) {
		t.Fatalf("within the bound: %q", text)
	}
}
