package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// subEnv is an rmEnv whose configured repository has a submodule at lib. Every checkout of the submodule that armed
// prepared would run a program if git ran inside it, and the program leaves the file ran behind.
type subEnv struct {
	*rmEnv
	lib, ran string
}

const allowFile = "protocol.file.allow=always"

func newSubEnv(t *testing.T) *subEnv {
	t.Helper()
	e := &subEnv{rmEnv: newRmEnv(t)}
	root := t.TempDir()
	e.lib, e.ran = filepath.Join(root, "lib"), filepath.Join(root, "ran")
	gitRun(t, root, "init", "-q", "-b", "main", e.lib)
	writeFile(t, filepath.Join(e.lib, "f"), "one\n")
	gitRun(t, e.lib, "add", "f")
	gitRun(t, e.lib, "commit", "-q", "-m", "one")
	gitRun(t, e.seed, "-c", allowFile, "submodule", "add", "-q", e.lib, "lib")
	gitRun(t, e.seed, "commit", "-q", "-m", "submodule")
	gitRun(t, e.seed, "push", "-q", "origin", "main")
	gitRun(t, e.repo, "pull", "-q", "--ff-only")
	return e
}

// populate checks the submodule out in dir.
func (e *subEnv) populate(t *testing.T, dir string) string {
	t.Helper()
	gitRun(t, dir, "-c", allowFile, "submodule", "update", "-q", "--init")
	return filepath.Join(dir, "lib")
}

// arm configures the program in the checked out submodule and makes its file look changed, so that git would have to
// read it again. A setting that asks git not to ignore the submodule is added to the superproject, too.
func (e *subEnv) arm(t *testing.T, sub string) {
	t.Helper()
	writeFile(t, filepath.Join(gitRun(t, sub, "rev-parse", "--absolute-git-dir"), "info", "attributes"), "* filter=x\n")
	for _, k := range []string{"filter.x.clean", "filter.x.smudge"} {
		gitRun(t, sub, "config", k, "touch '"+e.ran+"'; cat")
	}
	gitRun(t, filepath.Dir(sub), "config", "submodule.lib.ignore", "none")
	gitRun(t, filepath.Dir(sub), "config", "diff.ignoreSubmodules", "none")
	e.stale(t, sub)
}

func (e *subEnv) stale(t *testing.T, sub string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(sub, "f"), old, old); err != nil {
		t.Fatal(err)
	}
}

func (e *subEnv) notRun(t *testing.T) {
	t.Helper()
	if _, err := os.Lstat(e.ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the submodule's program ran (%v)", err)
	}
}

// git runs a child git in a checked out submodule for status, diffs and "add", and for checkout, reset and restore when
// the configuration asks to recurse. The node runs none of that.
func TestNodeGitStaysOutOfSubmodules(t *testing.T) {
	ctx := context.Background()
	e := newSubEnv(t)
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	wt := e.worktree(t, "spaceman/sub", true)
	mainSub, wtSub := e.populate(t, e.repo), e.populate(t, wt)
	e.arm(t, mainSub)
	e.arm(t, wtSub)

	// The fixture works: plain git does run the program.
	gitRun(t, e.repo, "status", "--porcelain")
	if err := os.Remove(e.ran); err != nil {
		t.Fatalf("the fixture's program does not run: %v", err)
	}
	e.stale(t, mainSub)

	rc := g.inspectRepo(ctx, e.space, "repos/api")
	e.notRun(t)
	if !strings.Contains(rc.Error, "submodule lib") {
		t.Fatalf("the repository must say its submodule is not judged: %q", rc.Error)
	}
	if len(rc.Worktrees) != 1 || !strings.Contains(rc.Worktrees[0].Error, "submodule lib") {
		t.Fatalf("the worktree must say its submodule is not judged: %+v", rc.Worktrees)
	}
	budget := e.a.newWtBudget()
	rc = g.inspectRepoBudget(ctx, e.space, "repos/api", budget)
	budget.spend(ctx, g)
	e.notRun(t)
	if rc.Worktrees[0].Status != proto.WorktreeStatusUnchecked {
		t.Fatalf("the report must not call the worktree clean: %+v", rc.Worktrees[0])
	}
	if _, err := g.exportRepo(ctx, e.space, "repos/api", filepath.Join(t.TempDir(), "b")); err == nil {
		t.Fatal("a repository with a checked out submodule must not be exported")
	}
	e.notRun(t)
	for _, dir := range []string{e.repo, wt} {
		head := gitRun(t, dir, "rev-parse", "HEAD")
		if _, err := g.snapshot(ctx, dir, head); err == nil {
			t.Fatalf("%s: no snapshot may be taken", dir)
		}
		e.notRun(t)
		var sub *submoduleError
		if _, err := g.prepared(ctx, "repos/api", dir, false, 0); !errors.As(err, &sub) {
			t.Fatalf("%s: %v", dir, err)
		}
		e.notRun(t)
		for _, args := range [][]string{{"status"}, {"diff"}, {"diff", "HEAD"}, {"diff-index", "HEAD"}, {"diff-files"}} {
			e.stale(t, filepath.Join(dir, "lib"))
			if _, err := g.run(ctx, dir, args...); err != nil {
				t.Fatal(err)
			}
			e.notRun(t)
		}
	}
}

// The removal checks put "-c" settings before the subcommand, which must not keep the options off; and
// diff.submodule=diff would have "git diff" run a diff inside a submodule with another commit checked out.
func TestStrictGitStaysOutOfSubmodules(t *testing.T) {
	ctx := context.Background()
	e := newSubEnv(t)
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	sub := e.populate(t, e.repo)
	e.arm(t, sub)
	for _, args := range [][]string{{"status"}, {"diff"}, {"diff-index", "HEAD"}, {"diff-files"}} {
		e.stale(t, sub)
		if _, err := strictGit(ctx, g, e.repo, args...); err != nil {
			t.Fatal(err)
		}
		e.notRun(t)
	}

	writeFile(t, filepath.Join(sub, "f"), "two\n")
	gitRun(t, sub, "-c", "filter.x.clean=cat", "commit", "-q", "-a", "-m", "two")
	gitRun(t, sub, "config", "diff.external", "touch '"+e.ran+"'; :")
	gitRun(t, e.repo, "config", "diff.submodule", "diff")
	// The fixture works: plain git does run the program.
	gitRun(t, e.repo, "diff", "--ignore-submodules=dirty")
	if err := os.Remove(e.ran); err != nil {
		t.Fatalf("the fixture's program does not run: %v", err)
	}
	if _, err := g.run(ctx, e.repo, "diff"); err != nil {
		t.Fatal(err)
	}
	e.notRun(t)
}

// Cached counts are not kept for a worktree whose refresh finds a submodule it can't judge: it is unchecked at once.
func TestCachedCleanWorktreeWithSubmodule(t *testing.T) {
	ctx := context.Background()
	e := newSubEnv(t)
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	wt := e.worktree(t, "spaceman/sub", true)
	report := func() proto.WorktreeCheck {
		b := e.a.newWtBudget()
		b.idle = 0
		rc := g.inspectRepoBudget(ctx, e.space, "repos/api", b)
		b.spend(ctx, g)
		return rc.Worktrees[0]
	}
	if w := report(); w.Status != proto.WorktreeStatusFresh {
		t.Fatalf("%+v", w)
	}
	e.populate(t, wt)
	// The counts are due for a refresh, and nothing the stamp reads tells of the submodule.
	for path, c := range e.a.wtStatus.m {
		stamp, ok := worktreeStamp(path)
		if !ok {
			t.Fatal("no stamp")
		}
		c.stamp, c.at = stamp, c.at.Add(-2*repoStatusRefresh)
		e.a.wtStatus.put(path, c)
	}
	for range 2 {
		w := report()
		if w.Status != proto.WorktreeStatusUnchecked || w.StatusAt != nil || !strings.Contains(w.Error, "submodule lib") {
			t.Fatalf("the report must not keep the old counts: %+v", w)
		}
	}
}

// A refresh that finds a submodule the node can't judge drops the counts it cached: they are not the whole of the work
// tree, so the report must not keep them for the next one either.
func TestCachedCountsDroppedWhenSubmoduleCheckedOut(t *testing.T) {
	ctx := context.Background()
	e := newSubEnv(t)
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	wt := e.worktree(t, "spaceman/sub-drop", true)
	report := func() proto.WorktreeCheck {
		b := e.a.newWtBudget()
		b.idle = 0
		rc := g.inspectRepoBudget(ctx, e.space, "repos/api", b)
		b.spend(ctx, g)
		return rc.Worktrees[0]
	}
	if w := report(); w.Status != proto.WorktreeStatusFresh {
		t.Fatalf("%+v", w)
	}
	if _, ok := e.a.wtStatus.get(wt); !ok {
		t.Fatal("the clean counts were not cached")
	}
	e.populate(t, wt)
	for path, c := range e.a.wtStatus.m {
		stamp, ok := worktreeStamp(path)
		if !ok {
			t.Fatal("no stamp")
		}
		c.stamp, c.at = stamp, c.at.Add(-2*repoStatusRefresh)
		e.a.wtStatus.put(path, c)
	}
	if w := report(); w.Status != proto.WorktreeStatusUnchecked || !strings.Contains(w.Error, "submodule lib") {
		t.Fatalf("the report must not show the old counts: %+v", w)
	}
	if _, ok := e.a.wtStatus.get(wt); ok {
		t.Fatal("the cache kept the counts of a work tree with a submodule the node can't judge")
	}
}

// The way out that the refusal names: after deinit and the removal of the "modules" folder of the worktree's own git
// folder, the worktree is judged and removed again. Deinit alone is not enough.
func TestRemoveWorktreeAfterSubmoduleCleanedUp(t *testing.T) {
	e := newSubEnv(t)
	wt := e.worktree(t, "spaceman/sub", true)
	e.populate(t, wt)
	refused := func() {
		t.Helper()
		_, err := e.remove("spaceman-sub")
		if RefusalCode(err) != RefuseUntracked {
			t.Fatalf("want a refusal, got %v", err)
		}
		for _, want := range []string{"submodule deinit --all", `"modules" folder`} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("the refusal must say what to do (%s): %v", want, err)
			}
		}
	}
	refused()
	gitRun(t, wt, "submodule", "deinit", "-q", "--all")
	refused()
	if err := os.RemoveAll(filepath.Join(gitRun(t, wt, "rev-parse", "--absolute-git-dir"), "modules")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.remove("spaceman-sub"); err != nil {
		t.Fatal(err)
	}
}

// With submodule.recurse set, checkout, switch, reset and restore would move the submodule with its own configuration.
func TestNodeCheckoutsDoNotRecurseIntoSubmodules(t *testing.T) {
	ctx := context.Background()
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"checkout":  {"checkout", "-q", "--force", "old"},
		"switch":    {"switch", "-q", "old"},
		"reset":     {"reset", "-q", "--hard", "old"},
		"read-tree": {"read-tree", "-m", "-u", "old"},
		"restore":   {"restore", "--source=old", "--worktree", "--", ":/"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSubEnv(t)
			// old has the submodule at its first commit, HEAD at its second.
			gitRun(t, e.repo, "branch", "old")
			sub := e.populate(t, e.repo)
			writeFile(t, filepath.Join(sub, "f"), "two\n")
			gitRun(t, sub, "commit", "-q", "-a", "-m", "two")
			gitRun(t, e.repo, "commit", "-q", "-a", "-m", "bump")
			gitRun(t, e.repo, "config", "submodule.recurse", "true")
			e.arm(t, sub)
			// The files are as git's index has them, so recursing would rewrite them.
			gitRun(t, sub, "-c", "filter.x.clean=cat", "update-index", "--really-refresh", "-q")
			if _, err := g.runSkip(ctx, e.repo, args...); err != nil {
				t.Fatal(err)
			}
			e.notRun(t)
		})
	}
}

// The removal checks never call a worktree clean that has anything of a submodule: changed, untracked or unpushed work
// there is unknown to the node, so it stays.
func TestRemoveWorktreeRefusesSubmoduleWork(t *testing.T) {
	for name, work := range map[string]func(t *testing.T, e *subEnv, wt string){
		"clean but checked out": func(t *testing.T, e *subEnv, wt string) { e.populate(t, wt) },
		"changed": func(t *testing.T, e *subEnv, wt string) {
			writeFile(t, filepath.Join(e.populate(t, wt), "f"), "mine\n")
		},
		"untracked": func(t *testing.T, e *subEnv, wt string) {
			writeFile(t, filepath.Join(e.populate(t, wt), "new"), "mine\n")
		},
		"unpushed commit": func(t *testing.T, e *subEnv, wt string) {
			sub := e.populate(t, wt)
			writeFile(t, filepath.Join(sub, "f"), "mine\n")
			gitRun(t, sub, "commit", "-q", "-a", "-m", "mine")
		},
		"deinitialized, its repository kept": func(t *testing.T, e *subEnv, wt string) {
			sub := e.populate(t, wt)
			writeFile(t, filepath.Join(sub, "f"), "mine\n")
			gitRun(t, sub, "commit", "-q", "-a", "-m", "mine")
			gitRun(t, wt, "submodule", "deinit", "-q", "--force", "lib")
		},
		"files in a folder never checked out": func(t *testing.T, e *subEnv, wt string) {
			writeFile(t, filepath.Join(wt, "lib", "notes"), "mine\n")
		},
		"taken out of the index, files left": func(t *testing.T, e *subEnv, wt string) {
			gitRun(t, wt, "rm", "-q", "--cached", "lib")
			writeFile(t, filepath.Join(wt, "lib", "notes"), "mine\n")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSubEnv(t)
			wt := e.worktree(t, "spaceman/sub", true)
			work(t, e, wt)
			if _, err := os.Stat(filepath.Join(wt, "lib", "f")); err == nil {
				e.arm(t, filepath.Join(wt, "lib"))
			}
			_, err := e.remove("spaceman-sub")
			if code := RefusalCode(err); code != RefuseUntracked && code != RefuseDirty {
				t.Fatalf("want a refusal, got %q (%v)", code, err)
			}
			mustExist(t, wt)
			e.notRun(t)
		})
	}
}

// A repository whose submodule is not checked out has nothing to hide: it is judged and removed as before, and another
// commit staged or checked out for a submodule is still counted.
func TestSubmoduleNotCheckedOut(t *testing.T) {
	ctx := context.Background()
	e := newSubEnv(t)
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	e.worktree(t, "spaceman/sub", true)
	if rc := g.inspectRepo(ctx, e.space, "repos/api"); rc.Error != "" || rc.Dirty != 0 || rc.Worktrees[0].Error != "" {
		t.Fatalf("%+v", rc)
	}
	if _, err := e.remove("spaceman-sub"); err != nil {
		t.Fatal(err)
	}
	gitRun(t, e.repo, "config", "submodule.lib.ignore", "none")
	gitRun(t, e.repo, "update-index", "--cacheinfo", "160000,"+gitRun(t, e.repo, "rev-parse", "HEAD")+",lib")
	if rc := g.inspectRepo(ctx, e.space, "repos/api"); rc.Error != "" || rc.Dirty != 1 {
		t.Fatalf("a staged submodule commit must count: %+v", rc)
	}
}

// unpushedSub is a worktree with an unpushed commit in its submodule, and git's entry for it.
type unpushedSub struct {
	*subEnv
	g               *projectGit
	wt, adm, commit string
}

func newUnpushedSub(t *testing.T) *unpushedSub {
	t.Helper()
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	e := &unpushedSub{subEnv: newSubEnv(t), g: g}
	e.worktree(t, "spaceman/other", true)
	return e.add(t, "sub")
}

// add makes one more such worktree in the same repository; it goes when the test ends, with its branch, so that the
// cases of one repository don't make each other's inspections slower.
func (e *unpushedSub) add(t *testing.T, name string) *unpushedSub {
	t.Helper()
	n := &unpushedSub{subEnv: e.subEnv, g: e.g, wt: filepath.Join(realPath(e.space), "worktrees", name)}
	gitRun(t, e.repo, "worktree", "add", "-q", "-b", name, n.wt)
	sub := e.populate(t, n.wt)
	writeFile(t, filepath.Join(sub, "new.txt"), "unpushed\n")
	gitRun(t, sub, "add", "new.txt")
	gitRun(t, sub, "commit", "-q", "-m", "unpushed")
	n.commit = gitRun(t, sub, "rev-parse", "HEAD")
	n.adm = gitRun(t, n.wt, "rev-parse", "--absolute-git-dir")
	t.Cleanup(func() {
		_ = os.RemoveAll(n.adm)
		_ = os.RemoveAll(n.wt)
		gitRun(t, n.repo, "branch", "-q", "-D", name)
	})
	return n
}

// takeFolder puts another worktree of the repository at e's folder and returns that one's entry. By hand: "git worktree
// move -f" drops the entry that has the path, and "git worktree repair" gives the folder to whichever of the two entries
// it reads last.
func (e *unpushedSub) takeFolder(t *testing.T) string {
	t.Helper()
	e.deleteFolder(t)
	from := e.wt + "-taker"
	gitRun(t, e.repo, "worktree", "add", "-q", "--detach", from)
	entry := gitRun(t, from, "rev-parse", "--absolute-git-dir")
	if err := os.Rename(from, e.wt); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(entry, "gitdir"), e.wt+"/.git\n")
	t.Cleanup(func() { _ = os.RemoveAll(entry) })
	return entry
}

func (e *unpushedSub) gitdir(t *testing.T, link string) {
	t.Helper()
	writeFile(t, filepath.Join(e.adm, "gitdir"), link)
}

func (e *unpushedSub) deleteFolder(t *testing.T) {
	t.Helper()
	if err := os.RemoveAll(e.wt); err != nil {
		t.Fatal(err)
	}
}

func (e *unpushedSub) export(t *testing.T) error {
	t.Helper()
	_, err := e.g.exportRepo(context.Background(), e.space, "repos/api", filepath.Join(t.TempDir(), "b"))
	return err
}

// sh runs a command line a person would paste.
func sh(t *testing.T, dir, line string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", line)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", line, err, out)
	}
}

// git's entry of a worktree that is not at its folder any more can keep a submodule's repository with commits that exist
// nowhere else, whatever is at the folder now. The inspection and the export refuse the repository, the other worktree is
// still listed, and the way out works with the paths as the reason prints them.
func TestGoneWorktreeWithSubmodule(t *testing.T) {
	mkdir := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	const noFolder = "does not say where"
	env, n := newSubEnv(t), 0
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	env.worktree(t, "spaceman/other", true)
	for name, tc := range map[string]struct {
		arrange func(t *testing.T, e *unpushedSub)
		want    string // in the reason; the worktree's folder, quoted, when empty
		refused bool   // the export after the way out still refuses, for something about the worktree itself
		own     string // and SpaceMan's own words in that refusal; git's differ by version
	}{
		"folder deleted": {arrange: func(t *testing.T, e *unpushedSub) { e.deleteFolder(t) }},
		"locked": {arrange: func(t *testing.T, e *unpushedSub) {
			gitRun(t, e.repo, "worktree", "lock", e.wt)
			e.deleteFolder(t)
		}, refused: true},
		"empty folder": {arrange: func(t *testing.T, e *unpushedSub) {
			e.deleteFolder(t)
			mkdir(t, e.wt)
		}},
		"leftover files": {arrange: func(t *testing.T, e *unpushedSub) {
			if err := os.Remove(filepath.Join(e.wt, ".git")); err != nil {
				t.Fatal(err)
			}
		}},
		"a file at the folder": {arrange: func(t *testing.T, e *unpushedSub) {
			e.deleteFolder(t)
			writeFile(t, e.wt, "x\n")
		}},
		"a clone at the folder": {arrange: func(t *testing.T, e *unpushedSub) {
			e.deleteFolder(t)
			gitRun(t, e.space, "clone", "-q", e.bare, e.wt)
		}, refused: true, own: "another Git repository"},
		"another worktree at the folder": {arrange: func(t *testing.T, e *unpushedSub) { e.takeFolder(t) }, refused: true, own: "two entries"},
		"a .git file that names nothing": {arrange: func(t *testing.T, e *unpushedSub) {
			writeFile(t, filepath.Join(e.wt, ".git"), "gitdir: "+e.adm+"-x\n")
		}, refused: true},
		"a path with a space": {arrange: func(t *testing.T, e *unpushedSub) {
			e.gitdir(t, "/gone for good/.git\n")
		}, want: "'/gone for good'"},
		"a path with shell syntax": {arrange: func(t *testing.T, e *unpushedSub) {
			e.gitdir(t, "/gone'; echo X #/.git\n")
		}, want: `'/gone'\''; echo X #'`},
		"a path with control characters": {arrange: func(t *testing.T, e *unpushedSub) {
			e.gitdir(t, "/gone\x1b[2J/.git\n")
		}, want: "'/gone?[2J'"},
		"an empty gitdir file":   {arrange: func(t *testing.T, e *unpushedSub) { e.gitdir(t, "") }, want: noFolder},
		"only a newline":         {arrange: func(t *testing.T, e *unpushedSub) { e.gitdir(t, "\n") }, want: noFolder},
		"only a space":           {arrange: func(t *testing.T, e *unpushedSub) { e.gitdir(t, " \n") }, want: noFolder},
		"a path of two lines":    {arrange: func(t *testing.T, e *unpushedSub) { e.gitdir(t, "/a\nb/.git\n") }, want: noFolder},
		"not the path of a .git": {arrange: func(t *testing.T, e *unpushedSub) { e.gitdir(t, e.wt+"\n") }, want: noFolder, refused: true, own: "do not name each other"},
		"a trailing space":       {arrange: func(t *testing.T, e *unpushedSub) { e.gitdir(t, e.wt+"/.git \n") }, want: noFolder},
		"a trailing tab":         {arrange: func(t *testing.T, e *unpushedSub) { e.gitdir(t, e.wt+"/.git\t\n") }, want: noFolder},
		"a trailing \\v":         {arrange: func(t *testing.T, e *unpushedSub) { e.gitdir(t, e.wt+"/.git\v\n") }, want: noFolder},
		"a trailing \\f":         {arrange: func(t *testing.T, e *unpushedSub) { e.gitdir(t, e.wt+"/.git\f\n") }, want: noFolder},
		"no gitdir file": {arrange: func(t *testing.T, e *unpushedSub) {
			if err := os.Remove(filepath.Join(e.adm, "gitdir")); err != nil {
				t.Fatal(err)
			}
		}, want: noFolder},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			n++
			e := (&unpushedSub{subEnv: env, g: g}).add(t, fmt.Sprintf("sub-%d", n))
			tc.arrange(t, e)
			rc := e.g.inspectRepo(ctx, e.space, "repos/api")
			want := tc.want
			if want == "" {
				want = "'" + e.wt + "'"
			}
			for _, want := range []string{want, "worktree repair", "mv '" + e.adm + "/modules' ",
				"first copy the files of its submodules", "deletes the uncommitted ones"} {
				if !strings.Contains(rc.Error, want) {
					t.Fatalf("the reason must have %q: %q", want, rc.Error)
				}
			}
			if strings.ContainsFunc(rc.Error, func(r rune) bool { return r < ' ' }) {
				t.Fatalf("control characters in the reason: %q", rc.Error)
			}
			if !slices.ContainsFunc(rc.Worktrees, func(w proto.WorktreeCheck) bool {
				return w.Branch == "spaceman/other" && w.Error == ""
			}) {
				t.Fatalf("the other worktree must still be listed: %+v", rc.Worktrees)
			}
			if err := e.export(t); err == nil || err.Error() != rc.Error {
				t.Fatalf("the export must refuse for the same reason: %v", err)
			}

			// The way out, as printed: the folder is moved out of the space, and nothing of it is lost.
			moved := filepath.Join(t.TempDir(), "kept")
			sh(t, e.repo, printedMove(t, rc.Error, moved))
			if got := gitRun(t, e.repo, append(printedRead(t, rc.Error, moved+"/lib"), "log", "-1", "--format=%H")...); got != e.commit {
				t.Fatalf("the moved repository lacks the commit: %s", got)
			}
			// A full export is the slow part, so the cases that only rewrite git's gitdir file stop at the inspection.
			if tc.want != "" && !tc.refused {
				if rc := e.g.inspectRepo(ctx, e.space, "repos/api"); rc.Error != "" {
					t.Fatalf("after the way out: %q", rc.Error)
				}
				return
			}
			err := e.export(t) // it inspects the repository first
			if !tc.refused {
				if err != nil {
					t.Fatalf("after the way out: %v", err)
				}
				return
			}
			// It got past the inspection to this worktree's own snapshot, so the kept folder no longer refuses it.
			named := "snapshot worktree worktrees/" + filepath.Base(e.wt) + ": "
			if err == nil || !strings.HasPrefix(err.Error(), named) || !strings.Contains(err.Error(), tc.own) {
				t.Fatalf("after the way out, want the refusal of %q: %v", named, err)
			}
		})
	}
}

// printedMove is the "mv" command of a reason, with the new folder to put there.
func printedMove(t *testing.T, reason, to string) string {
	t.Helper()
	_, rest, _ := strings.Cut(reason, `("mv `)
	from, _, ok := strings.Cut(rest, ` <a new folder outside the space>")`)
	if !ok {
		t.Fatalf("no move command: %q", reason)
	}
	return "mv " + from + " '" + to + "'"
}

// printedRead is the arguments of the "git" command of a reason that reads a kept repository, for the one now at dir.
func printedRead(t *testing.T, reason, dir string) []string {
	t.Helper()
	_, rest, _ := strings.Cut(reason, `readable there ("git `)
	cmd, _, ok := strings.Cut(rest, `")`)
	if !ok || !strings.Contains(cmd, "<that folder>/<submodule>") {
		t.Fatalf("no read command: %q", reason)
	}
	// The placeholder has a space, and dir may have one: split first, with a word in the placeholder's place.
	args := strings.Fields(strings.Replace(cmd, "<that folder>/<submodule>", "KEPT", 1))
	for i := range args {
		args[i] = strings.Replace(args[i], "KEPT", dir, 1)
	}
	return args
}

// Moving the kept folder away loses nothing of the submodule's repository: stashes, staged changes and unpushed commits.
func TestGoneWorktreeKeptFolderMovedAway(t *testing.T) {
	e := newUnpushedSub(t)
	sub := filepath.Join(e.wt, "lib")
	for _, name := range []string{"first", "second"} {
		writeFile(t, filepath.Join(sub, "new.txt"), name+"\n")
		gitRun(t, sub, "stash", "push", "-q", "-m", name)
	}
	writeFile(t, filepath.Join(sub, "staged.txt"), "staged\n")
	gitRun(t, sub, "add", "staged.txt")
	stashes := gitRun(t, sub, "stash", "list", "--format=%H %gs")
	e.deleteFolder(t)

	moved := filepath.Join(t.TempDir(), "kept")
	reason := e.g.inspectRepo(context.Background(), e.space, "repos/api").Error
	sh(t, e.repo, printedMove(t, reason, moved))
	read := printedRead(t, reason, moved+"/lib")
	kept := func(args ...string) string {
		return gitRun(t, e.repo, append(slices.Clone(read), args...)...)
	}
	if got := kept("stash", "list", "--format=%H %gs"); got != stashes || strings.Count(got, "\n") != 1 {
		t.Fatalf("stashes: %q, want %q", got, stashes)
	}
	if got := kept("show", ":staged.txt"); got != "staged" {
		t.Fatalf("staged file: %q", got)
	}
	if got := kept("rev-parse", "HEAD"); got != e.commit {
		t.Fatalf("unpushed commit: %q, want %q", got, e.commit)
	}
	if err := e.export(t); err != nil {
		t.Fatalf("after the way out: %v", err)
	}
}

// Anything but folders counts as something to keep, and so does what can't be read.
func TestHoldsNoFile(t *testing.T) {
	dir := t.TempDir()
	if !holdsNoFile(filepath.Join(dir, "missing")) || !holdsNoFile(dir) {
		t.Fatal("nothing there must hold no file")
	}
	t.Run("symbolic link", func(t *testing.T) {
		at := t.TempDir()
		if err := os.Symlink(t.TempDir(), filepath.Join(at, "link")); err != nil {
			t.Fatal(err)
		}
		if holdsNoFile(at) || holdsNoFile(filepath.Join(at, "link")) {
			t.Fatal("a symbolic link must count")
		}
	})
	t.Run("unreadable folder", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every folder")
		}
		at := t.TempDir()
		closed := filepath.Join(at, "closed")
		if err := os.Mkdir(closed, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(closed, 0o700) }) //nolint:gosec // a test folder
		if holdsNoFile(at) {
			t.Fatal("an unreadable folder must count")
		}
	})
}

// The other way out: "git worktree repair" finds a worktree that was only moved, or whose gitdir file was emptied, and
// then its own check judges it.
func TestMovedWorktreeWithSubmoduleRepaired(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T, e *unpushedSub) string{
		"moved, a clone in its place": func(t *testing.T, e *unpushedSub) string {
			to := e.wt + "-moved"
			if err := os.Rename(e.wt, to); err != nil {
				t.Fatal(err)
			}
			gitRun(t, e.space, "clone", "-q", e.bare, e.wt)
			return to
		},
		"empty gitdir file": func(t *testing.T, e *unpushedSub) string {
			e.gitdir(t, "")
			return e.wt
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			e := newUnpushedSub(t)
			at := arrange(t, e)
			if rc := e.g.inspectRepo(ctx, e.space, "repos/api"); !strings.Contains(rc.Error, "worktree repair") {
				t.Fatalf("not refused: %q", rc.Error)
			}
			gitRun(t, e.repo, "worktree", "repair", at)
			rc := e.g.inspectRepo(ctx, e.space, "repos/api")
			if rc.Error != "" || !slices.ContainsFunc(rc.Worktrees, func(w proto.WorktreeCheck) bool {
				return w.Path == "worktrees/"+filepath.Base(at) && strings.Contains(w.Error, "submodule lib")
			}) {
				t.Fatalf("the repaired worktree must be judged by its own check: %q %+v", rc.Error, rc.Worktrees)
			}
		})
	}
}

// What holds no submodule's repository, or belongs to a worktree that is there, does not block the repository.
func TestGoneSubmodulesPasses(t *testing.T) {
	env, n := newUnpushedSub(t), 0
	for name, arrange := range map[string]func(t *testing.T, e *unpushedSub){
		"the worktree is there": func(*testing.T, *unpushedSub) {},
		"relative links": func(t *testing.T, e *unpushedSub) {
			rel, err := filepath.Rel(realPath(e.adm), e.wt)
			if err != nil {
				t.Fatal(err)
			}
			back, err := filepath.Rel(e.wt, realPath(e.adm))
			if err != nil {
				t.Fatal(err)
			}
			e.gitdir(t, rel+"/.git\n")
			writeFile(t, filepath.Join(e.wt, ".git"), "gitdir: "+back+"\n")
		},
		"a stray file among the entries": func(t *testing.T, e *unpushedSub) {
			writeFile(t, filepath.Join(filepath.Dir(e.adm), ".DS_Store"), "x")
		},
		"only empty folders left": func(t *testing.T, e *unpushedSub) {
			e.deleteFolder(t)
			if err := os.RemoveAll(filepath.Join(e.adm, "modules", "lib")); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(e.adm, "modules", "vendor"), 0o700); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			n++
			e := env.add(t, fmt.Sprintf("pass-%d", n))
			arrange(t, e)
			if err := e.g.goneSubmodules(context.Background(), e.repo); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A gitdir file that is no plain file is not read, and the repository is refused.
func TestGoneSubmodulesUnreadableLink(t *testing.T) {
	e := newUnpushedSub(t)
	link := filepath.Join(e.adm, "gitdir")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(link, 0o700); err != nil {
		t.Fatal(err)
	}
	var serr *submoduleError
	if err := e.g.goneSubmodules(context.Background(), e.repo); !errors.As(err, &serr) {
		t.Fatalf("not refused: %v", err)
	}
}

// A worktree folder in the space that no repository lists, here because the gitdir file has a character git does not
// trim, is not said to belong to a repository outside the space.
func TestUnlistedWorktreeFolderInSpace(t *testing.T) {
	e := newUnpushedSub(t)
	e.gitdir(t, e.wt+"/.git\v\n")
	_, _, _, errs := e.g.inspectSpace(context.Background(), e.space)
	got := strings.Join(errs, "\n")
	for _, want := range []string{"worktrees/sub has a .git file", "in the space folder", "no repository's report lists",
		"has to name this folder's .git file"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the error must have %q: %q", want, got)
		}
	}
	if strings.Contains(got, "outside the space folder") {
		t.Fatalf("wrong wording: %q", got)
	}
}

// A copy of a worktree folder is unlisted while the entry rightly names the original: the reason says which folder it
// names and does not advise changing it.
func TestUnlistedWorktreeCopy(t *testing.T) {
	e := newUnpushedSub(t)
	link, err := os.ReadFile(filepath.Join(e.wt, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(e.space, "worktrees", "copy", ".git"), string(link))
	_, _, _, errs := e.g.inspectSpace(context.Background(), e.space)
	wantNamed(t, errs, "worktrees/copy has a .git file", e.wt)
}

// A worktree of a nested repository is unlisted although the entry names its folder.
func TestUnlistedWorktreeOfNestedRepository(t *testing.T) {
	e := newUnpushedSub(t)
	nested := filepath.Join(e.repo, "nested")
	gitRun(t, e.repo, "init", "-q", nested)
	gitRun(t, nested, "commit", "-q", "--allow-empty", "-m", "nested")
	wt := filepath.Join(e.space, "worktrees", "nested")
	gitRun(t, nested, "worktree", "add", "-q", "--detach", wt)
	_, _, _, errs := e.g.inspectSpace(context.Background(), e.space)
	wantNamed(t, errs, "worktrees/nested has a .git file", wt)
}

func wantNamed(t *testing.T, errs []string, start, folder string) {
	t.Helper()
	got := strings.Join(errs, "\n")
	for _, want := range []string{start, "The gitdir file there names the worktree folder " + shownPath(realPath(folder))} {
		if !strings.Contains(got, want) {
			t.Fatalf("the error must have %q: %q", want, got)
		}
	}
	if strings.Contains(got, "has to name") {
		t.Fatalf("the gitdir file must not be advised to change: %q", got)
	}
}

// "git worktree repair" would also change the folder of another entry, so it is not advised while one is not in place.
func TestGoneWorktreeRepairNotAdvised(t *testing.T) {
	e := newUnpushedSub(t)
	e.deleteFolder(t)
	other := e.wt + "-other"
	gitRun(t, e.repo, "worktree", "add", "-q", "--detach", other)
	if rc := e.g.inspectRepo(context.Background(), e.space, "repos/api"); !strings.Contains(rc.Error, "worktree repair") {
		t.Fatalf("every other worktree is in place: %q", rc.Error)
	}
	removeAll(t, other)
	if rc := e.g.inspectRepo(context.Background(), e.space, "repos/api"); rc.Error == "" || strings.Contains(rc.Error, "worktree repair") {
		t.Fatalf("want a refusal without the repair: %q", rc.Error)
	}
}

// "git worktree repair" can give a folder that two entries name to the entry that keeps the submodule's repository. That
// worktree then is there, and its own check must refuse it, whatever the folder's files are.
func TestFolderTakenThenGivenBack(t *testing.T) {
	e := newUnpushedSub(t)
	e.takeFolder(t)
	writeFile(t, filepath.Join(e.wt, ".git"), "gitdir: "+e.adm+"\n")
	if folder, there := entryWorktree(e.adm); !there || folder != e.wt {
		t.Fatalf("the folder points back at the entry: %s %v", folder, there)
	}
	rc := e.g.inspectRepo(context.Background(), e.space, "repos/api")
	if !slices.ContainsFunc(rc.Worktrees, func(w proto.WorktreeCheck) bool {
		return w.Path == "worktrees/sub" && strings.Contains(w.Error, "submodule's repository")
	}) {
		t.Fatalf("the worktree must be refused by its own check: %q %+v", rc.Error, rc.Worktrees)
	}
	if err := e.export(t); err == nil || !strings.Contains(err.Error(), "worktree worktrees/sub: ") {
		t.Fatalf("the export must refuse: %v", err)
	}
}
