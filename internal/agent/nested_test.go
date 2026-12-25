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

// follow runs the first command of a way out as printed, with to as the new folder.
func follow(t *testing.T, dir, text, to string) {
	t.Helper()
	i := strings.IndexByte(text, '"')
	if i < 0 {
		t.Fatalf("no command: %q", text)
	}
	cmd, _, _ := strings.Cut(text[i+1:], "\"")
	for _, p := range []string{newInside, newOutside} {
		cmd = strings.ReplaceAll(cmd, p, shellQuote(to))
	}
	sh(t, dir, cmd)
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
// still lists it. Each text's command, run as printed, lets the relocation go on and loses nothing.
func TestRelocationRefusesTakenWorktreeFolder(t *testing.T) {
	for name, tc := range map[string]struct {
		at      string // the worktree's folder in the space
		ignored bool
		arrange func(t *testing.T, e *nestedEnv, wt string) string // returns the commit of what is there now
		stays   bool                                               // the command moves something else, not the folder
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
		}, want: "worktree of another repository"},
		"another worktree of the repository": {at: "worktrees/wt", stays: true, arrange: func(t *testing.T, e *nestedEnv, wt string) string {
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
			to := filepath.Join(e.space, "own folder")
			if tc.stays {
				to = filepath.Join(t.TempDir(), "kept")
			}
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

// The way out of every kind of nested repository, run as printed: the relocation goes on, and nothing of it is lost.
func TestNestedRepositoryWayOut(t *testing.T) {
	for name, tc := range map[string]struct {
		arrange func(t *testing.T, e *nestedEnv, tool string) string
		outside bool // the command moves it out of the space
	}{
		"git folder": {arrange: func(t *testing.T, e *nestedEnv, tool string) string { return e.clone(t, tool) }},
		"git folder with a worktree": {arrange: func(t *testing.T, e *nestedEnv, tool string) string {
			head := e.clone(t, tool)
			gitRun(t, tool, "worktree", "add", "-q", "-b", "w", filepath.Join(e.space, "worktrees", "w"))
			return head
		}},
		"separate git folder in the space": {arrange: func(t *testing.T, e *nestedEnv, tool string) string {
			head := e.clone(t, tool, "--separate-git-dir", filepath.Join(e.space, "git data"))
			gitRun(t, tool, "worktree", "add", "-q", "-b", "w", filepath.Join(e.space, "worktrees", "w"))
			gitRun(t, tool, "config", "core.worktree", tool)
			return head
		}},
		"separate git folder outside": {arrange: func(t *testing.T, e *nestedEnv, tool string) string {
			return e.clone(t, tool, "--separate-git-dir", filepath.Join(t.TempDir(), "sep"))
		}, outside: true},
		"worktree of a sibling": {arrange: func(t *testing.T, e *nestedEnv, tool string) string {
			gitRun(t, filepath.Join(e.space, "lib"), "worktree", "add", "-q", "-b", "sib", tool)
			return e.work(t, tool)
		}},
		"worktree of a repository outside": {arrange: func(t *testing.T, e *nestedEnv, tool string) string {
			far := filepath.Join(t.TempDir(), "far")
			gitRun(t, e.space, "clone", "-q", filepath.Join(e.origin, "lib.git"), far)
			gitRun(t, far, "worktree", "add", "-q", "-b", "far", tool)
			return e.work(t, tool)
		}, outside: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newNestedEnv(t)
			tool := filepath.Join(e.app, "it's a tool")
			head := tc.arrange(t, e, tool)
			text := e.blocked(t, "app/it's a tool")
			to, marker := filepath.Join(e.space, "own folder"), newInside
			if tc.outside {
				to, marker = filepath.Join(t.TempDir(), "kept"), newOutside
			}
			if !strings.Contains(text, marker) {
				t.Fatalf("want a move to %s: %q", marker, text)
			}
			follow(t, e.space, text, to)
			e.kept(t, to, head)
			e.passes(t)
		})
	}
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

// A repository moves with the worktrees inside its own ignored folders: the printed command tells git where they are, so
// that they are still checked and carried.
func TestNestedWayOutKeepsInnerWorktrees(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T, e *nestedEnv, tool string) string{
		"git folder": func(t *testing.T, e *nestedEnv, tool string) string {
			head := e.clone(t, tool)
			e.ignore(t, tool, "/.wts/")
			return head
		},
		"separate git folder": func(t *testing.T, e *nestedEnv, tool string) string {
			data := filepath.Join(e.space, "git data")
			head := e.clone(t, tool, "--separate-git-dir", data)
			writeFile(t, filepath.Join(data, "info", "exclude"), "/.wts/\n")
			return head
		},
		"worktree of a sibling": func(t *testing.T, e *nestedEnv, tool string) string {
			lib := filepath.Join(e.space, "lib")
			e.ignore(t, lib, "/.wts/")
			gitRun(t, lib, "worktree", "add", "-q", "-b", "sib", tool)
			return e.work(t, tool)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newNestedEnv(t)
			tool := filepath.Join(e.app, "tool")
			head := arrange(t, e, tool)
			inner := e.detached(t, tool, filepath.Join(tool, ".wts", "x y"))
			text := e.blocked(t, "app/tool")
			to := filepath.Join(e.space, "own")
			follow(t, e.space, text, to)
			e.passes(t)
			// A sibling's worktree is carried with the sibling.
			rel, at := "own", "own"
			if name == "worktree of a sibling" {
				rel = "lib"
			}
			dest := e.restored(t, rel)
			e.kept(t, filepath.Join(dest, at), head)
			keptDetached(t, filepath.Join(dest, at, ".wts", "x y"), inner)
		})
	}
}

// A worktree whose Git folder stays in the space is not kept by moving it out: one renamed by hand is repaired, and for
// one of a bare repository the text says what is deleted.
func TestNestedWayOutGitFolderStaysInSpace(t *testing.T) {
	t.Run("renamed by hand", func(t *testing.T) {
		t.Parallel()
		e := newNestedEnv(t)
		writeFile(t, filepath.Join(e.app, "README.md"), "stashed\n")
		gitRun(t, e.app, "stash", "push", "-q")
		a, b := filepath.Join(e.app, "wts", "a"), filepath.Join(e.app, "wts", "b")
		head := e.detached(t, e.app, a)
		writeFile(t, filepath.Join(a, "staged.txt"), "staged\n")
		gitRun(t, a, "add", "staged.txt")
		if err := os.Rename(a, b); err != nil {
			t.Fatal(err)
		}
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
	for name, arrange := range map[string]func(t *testing.T, e *nestedEnv, tool string){
		"worktree of a bare repository": func(t *testing.T, e *nestedEnv, tool string) {
			bare := filepath.Join(e.space, "bare.git")
			gitRun(t, e.space, "clone", "-q", "--bare", filepath.Join(e.origin, "lib.git"), bare)
			e.detached(t, bare, tool)
		},
		"link to a sibling's git folder": func(t *testing.T, e *nestedEnv, tool string) {
			writeFile(t, filepath.Join(tool, ".git"), "gitdir: "+filepath.Join(e.space, "lib", ".git")+"\n")
			gitRun(t, tool, "checkout", "-q", "--", ".")
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newNestedEnv(t)
			tool := filepath.Join(e.app, "tool")
			arrange(t, e, tool)
			text := e.blocked(t, "app/tool")
			if strings.Contains(text, "\"") || !strings.Contains(text, "deleted with the source folder") {
				t.Fatalf("want no command, and what is deleted: %q", text)
			}
		})
	}
}

// A separate Git folder inside the nested repository has moved with it by the time it is put in its place.
func TestNestedWayOutGitFolderInside(t *testing.T) {
	e := newNestedEnv(t)
	tool := filepath.Join(e.app, "tool")
	head := e.clone(t, tool)
	e.ignore(t, tool, "/.wts/\n/.real/")
	if err := os.Rename(filepath.Join(tool, ".git"), filepath.Join(tool, ".real")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(tool, ".git"), "gitdir: .real\n")
	inner := e.detached(t, tool, filepath.Join(tool, ".wts", "x"))
	follow(t, e.space, e.blocked(t, "app/tool"), filepath.Join(e.space, "own"))
	e.passes(t)
	dest := e.restored(t, "own")
	e.kept(t, filepath.Join(dest, "own"), head)
	keptDetached(t, filepath.Join(dest, "own", ".wts", "x"), inner)
}

// A worktree that is not where git has it could be anywhere, so no command moves its repository.
func TestNestedWayOutStrayWorktree(t *testing.T) {
	e := newNestedEnv(t)
	tool := filepath.Join(e.app, "tool")
	e.clone(t, tool)
	e.ignore(t, tool, "/.wts/")
	e.detached(t, tool, filepath.Join(tool, ".wts", "a"))
	if err := os.Rename(filepath.Join(tool, ".wts", "a"), filepath.Join(tool, ".wts", "b")); err != nil {
		t.Fatal(err)
	}
	if text := e.blocked(t, "app/tool"); strings.Contains(text, "\"") || !strings.Contains(text, "cut that worktree off") {
		t.Fatalf("want no command, and what is lost: %q", text)
	}
}
