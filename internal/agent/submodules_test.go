package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

// A worktree whose folder is gone keeps its submodule's repository, with its unpushed commit, in its git folder. git lists
// it as prunable and the repository's listing skips it: the relocation inspection must refuse the repository, keep listing
// its other worktrees, and name a way out that works without the folder.
func TestInspectRefusesGoneWorktreeWithSubmodule(t *testing.T) {
	ctx := context.Background()
	e := newSubEnv(t)
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	e.worktree(t, "spaceman/other", true)
	wt := e.worktree(t, "spaceman/sub-gone", true)
	sub := e.populate(t, wt)
	writeFile(t, filepath.Join(sub, "new.txt"), "unpushed\n")
	gitRun(t, sub, "add", "new.txt")
	gitRun(t, sub, "commit", "-q", "-m", "unpushed")
	commit := gitRun(t, sub, "rev-parse", "HEAD")
	kept := gitRun(t, sub, "rev-parse", "--absolute-git-dir")
	gone := gitRun(t, wt, "rev-parse", "--show-toplevel")
	if err := os.RemoveAll(wt); err != nil {
		t.Fatal(err)
	}
	rc := g.inspectRepo(ctx, e.space, "repos/api")
	for _, want := range []string{gone + " is gone", "git worktree remove " + gone, "--work-tree=."} {
		if !strings.Contains(rc.Error, want) {
			t.Fatalf("the reason must have %q: %q", want, rc.Error)
		}
	}
	if len(rc.Worktrees) != 1 || rc.Worktrees[0].Error != "" {
		t.Fatalf("the other worktree must still be listed: %+v", rc.Worktrees)
	}

	// The way out the reason names: the commit can be copied out, and then the entry removed.
	bundle := filepath.Join(t.TempDir(), "b")
	gitRun(t, e.repo, "--git-dir="+kept, "--work-tree=.", "bundle", "create", bundle, "--all")
	if heads := gitRun(t, e.repo, "bundle", "list-heads", bundle); !strings.Contains(heads, commit) {
		t.Fatalf("the bundle lacks the commit: %s", heads)
	}
	gitRun(t, e.repo, "worktree", "remove", gone)
	if rc := g.inspectRepo(ctx, e.space, "repos/api"); rc.Error != "" {
		t.Fatalf("after the way out: %q", rc.Error)
	}
}

// The check of gone worktrees leaves one that is there to its own check, also with a relative gitdir link, and doesn't
// guess about one whose gitdir file is not a plain file.
func TestGoneSubmodulesEntryLinks(t *testing.T) {
	ctx := context.Background()
	e := newSubEnv(t)
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	wt := e.worktree(t, "spaceman/sub", true)
	sub := e.populate(t, wt)
	adm := gitRun(t, wt, "rev-parse", "--absolute-git-dir")
	if nothingAt(filepath.Join(adm, "modules")) {
		t.Fatalf("the fixture keeps no submodule repository for %s", sub)
	}
	link := filepath.Join(adm, "gitdir")
	rel, err := filepath.Rel(realPath(adm), filepath.Join(realPath(wt), ".git"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, link, rel+"\n")
	if err := g.goneSubmodules(ctx, e.repo); err != nil {
		t.Fatalf("the worktree is there: %v", err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(link, 0o700); err != nil {
		t.Fatal(err)
	}
	var serr *submoduleError
	if err := g.goneSubmodules(ctx, e.repo); !errors.As(err, &serr) || !strings.Contains(err.Error(), "can't tell") {
		t.Fatalf("an unreadable link: %v", err)
	}
}
