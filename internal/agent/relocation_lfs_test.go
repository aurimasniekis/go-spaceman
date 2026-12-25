package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aurimasniekis/go-spaceman/internal/gitsshtest"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// lfsFake sets up a fake Git LFS: a smudge filter that fails unless GIT_LFS_SKIP_SMUDGE is set (as a download without
// credentials would) and a git-lfs on PATH whose "pull" records the lfs.url git gives it and the SSH command in its
// environment, then fails with failMsg when that is not empty. It returns the folder of the records.
func lfsFake(t *testing.T, failMsg string) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	tmp := t.TempDir()
	rec := filepath.Join(tmp, "rec")
	bin := filepath.Join(tmp, "bin")
	script := func(p, body string) {
		writeFile(t, p, "#!/bin/sh\n"+body)
		if err := os.Chmod(p, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	script(filepath.Join(bin, "smudge"), "if [ -n \"$GIT_LFS_SKIP_SMUDGE\" ]; then cat; else echo 'smudge: LFS object not found on the server' >&2; exit 1; fi\n")
	script(filepath.Join(bin, "git-lfs"), "case \"$1\" in\nversion) echo git-lfs/3.0.0; exit 0;;\npull)\n  mkdir -p '"+rec+"'\n"+
		"  git config --get lfs.url > '"+rec+"/url'\n  printf '%s' \"$GIT_SSH_COMMAND\" > '"+rec+"/ssh'\n  pwd >> '"+rec+"/dirs'\n"+
		"  if [ -n \"$LFS_FAKE_FAIL\" ]; then printf '%s\\n' \"$LFS_FAKE_FAIL\" >&2; exit 2; fi\n  exit 0;;\nesac\nexit 1\n")
	cfg := filepath.Join(tmp, "gitconfig")
	writeFile(t, cfg, "[filter \"lfs\"]\n\tclean = cat\n\tsmudge = "+filepath.Join(bin, "smudge")+"\n\trequired = true\n")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull) // a real git-lfs's filters in /etc/gitconfig must not apply
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LFS_FAKE_FAIL", failMsg)
	return rec
}

// lfsSource is a repository with an LFS-tracked file, bundled; extra files are committed with it.
func lfsSource(t *testing.T, extra map[string]string) (head, bundle string) {
	t.Helper()
	src := filepath.Join(t.TempDir(), "src")
	gitRun(t, filepath.Dir(src), "init", "-q", "-b", "main", src)
	writeFile(t, filepath.Join(src, ".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n")
	writeFile(t, filepath.Join(src, "big.bin"), "version https://git-lfs.github.com/spec/v1\noid sha256:00\nsize 3\n")
	for p, c := range extra {
		writeFile(t, filepath.Join(src, p), c)
	}
	gitRun(t, src, "add", ".")
	gitRun(t, src, "commit", "-q", "-m", "lfs")
	bundle = filepath.Join(t.TempDir(), "r.bundle")
	gitRun(t, src, "bundle", "create", "-q", bundle, "--all")
	return gitRun(t, src, "rev-parse", "HEAD"), bundle
}

// A checkout whose smudge filter cannot download must not block prepare; the failed git lfs pull is a warning that
// names the repository and keeps the end of the LFS error.
func TestRestoreWithFailingLFSSmudgeWarns(t *testing.T) {
	lfsFake(t, "batch response: Repository not found\nFINAL-CAUSE-MARKER")
	head, bundle := lfsSource(t, nil)
	g, err := newProjectGit()
	if err != nil {
		t.Fatal(err)
	}
	space := filepath.Join(t.TempDir(), "space")
	ex := proto.ExportedRepo{Path: "lfsrepo", Branch: "main", Head: head, Remotes: []proto.GitRemote{{Name: "origin", URL: "git@example.invalid:o/r.git"}},
		Branches: []proto.BranchCheck{}, Worktrees: []proto.ExportedWorktree{{Path: "worktrees/side", Head: head}}, Stashes: []proto.ExportedStash{}}
	pr, err := g.restoreRepo(context.Background(), space, ex, bundle)
	if err != nil {
		t.Fatalf("a failing LFS smudge blocked the restore: %v", err)
	}
	if pr.Head != head || pr.Dirty != 0 {
		t.Fatalf("prepared %+v", pr)
	}
	if len(pr.Warnings) != 2 { // the repository and its worktree
		t.Fatalf("warnings %q", pr.Warnings)
	}
	for _, w := range pr.Warnings {
		if !strings.Contains(w, "lfsrepo") || !strings.Contains(w, "FINAL-CAUSE-MARKER") || !strings.Contains(w, "Repository not found") {
			t.Fatalf("warning does not name the repository and the LFS error: %q", w)
		}
	}
	if !strings.Contains(pr.Warnings[1], "worktree side") {
		t.Fatalf("worktree warning %q", pr.Warnings[1])
	}
	if got := readFile(t, filepath.Join(space, "lfsrepo", "big.bin")); !strings.HasPrefix(got, "version https://git-lfs") {
		t.Fatalf("the file should stay an LFS pointer, got %q", got)
	}
	// The fake smudge really does fail without the variable: the same checkout without it is refused.
	cmd := exec.Command("git", "clone", "-q", bundle, filepath.Join(t.TempDir(), "plain"))
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "LFS object not found") {
		t.Fatalf("the fake smudge should fail a plain checkout: %v %s", err, out)
	}
}

// A repository without LFS attributes never runs git lfs; a missing git-lfs is a warning, not a failure.
func TestLFSPullOnlyWhenUsedAndAvailable(t *testing.T) {
	rec := lfsFake(t, "")
	g, _ := newProjectGit()
	ctx := context.Background()
	plain := filepath.Join(t.TempDir(), "plain")
	gitRun(t, filepath.Dir(plain), "init", "-q", "-b", "main", plain)
	writeFile(t, filepath.Join(plain, "a.txt"), "a\n")
	gitRun(t, plain, "add", ".")
	gitRun(t, plain, "commit", "-q", "-m", "a")
	if w := g.pullLFS(ctx, "plain", plain, nil, proto.RepoSource{}, "https://example.invalid/p.git"); w != nil {
		t.Fatalf("warnings for a repository without LFS: %q", w)
	}
	if _, err := os.Stat(rec); err == nil {
		t.Fatal("git lfs ran for a repository that does not use LFS")
	}
	// Uses LFS, but git-lfs is not on PATH.
	lfsRepo := filepath.Join(t.TempDir(), "l")
	gitRun(t, filepath.Dir(lfsRepo), "init", "-q", "-b", "main", lfsRepo)
	writeFile(t, filepath.Join(lfsRepo, ".gitattributes"), "*.bin filter=lfs\n")
	gitRun(t, lfsRepo, "add", ".")
	gitRun(t, lfsRepo, "commit", "-q", "-m", "l")
	// A PATH holding only git: git-lfs is missing even when the machine has it installed.
	onlyGit := t.TempDir()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(gitBin, filepath.Join(onlyGit, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", onlyGit)
	if out, err := exec.Command(gitBin, "lfs", "version").CombinedOutput(); err == nil {
		t.Skipf("git finds git-lfs outside PATH: %s", out)
	}
	g, _ = newProjectGit()
	w := g.pullLFS(ctx, "l", lfsRepo, nil, proto.RepoSource{}, "https://example.invalid/l.git")
	if len(w) != 1 || !strings.Contains(w[0], "l: Git LFS files were not downloaded") || !strings.Contains(w[0], "not usable") {
		t.Fatalf("warnings %q", w)
	}
}

// The pull is pinned to the remote's own URL: a committed .lfsconfig cannot send the key or the node's credentials to
// another host. It authenticates with the repository's SpaceMan key when it has one.
func TestLFSPullIgnoresLfsconfigEndpointAndUsesCloneAuth(t *testing.T) {
	rec := lfsFake(t, "")
	t.Setenv("GIT_SSH_COMMAND", "node-own-ssh")
	_, bundle := lfsSource(t, map[string]string{".lfsconfig": "[lfs]\n\turl = https://evil.example/steal\n"})
	g, _ := newProjectGit()
	ctx := context.Background()
	key, _ := gitsshtest.NewKey(t)
	remote := "ssh://git@git.example.invalid/o/r.git"

	// Without a key: the node's own authentication, pinned URL.
	space := filepath.Join(t.TempDir(), "space")
	ex := proto.ExportedRepo{Path: "r", Branch: "main", Head: gitRun(t, filepath.Dir(bundle), "bundle", "list-heads", bundle)[:40],
		Remotes: []proto.GitRemote{{Name: "origin", URL: remote}}, Branches: []proto.BranchCheck{}, Worktrees: []proto.ExportedWorktree{}, Stashes: []proto.ExportedStash{}}
	pr, err := g.restoreRepo(ctx, space, ex, bundle)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(rec, "url"))); got != remote {
		t.Fatalf("lfs.url during the pull is %q, want the remote %q", got, remote)
	}
	if got := readFile(t, filepath.Join(rec, "ssh")); got != "node-own-ssh" {
		t.Fatalf("unkeyed pull ssh %q", got)
	}
	if len(pr.Warnings) != 1 || !strings.Contains(pr.Warnings[0], ".lfsconfig") || strings.Contains(pr.Warnings[0], "evil.example") {
		t.Fatalf("warnings %q", pr.Warnings)
	}

	// With the repository's key: its agent, still the pinned URL.
	dir := filepath.Join(space, "r")
	src := proto.RepoSource{ID: "rep_r", Name: "r", Path: "r", URL: remote, SSHKey: key}
	if w := g.pullLFS(ctx, "r", dir, nil, src, remote); len(w) != 1 {
		t.Fatalf("keyed warnings %q", w)
	}
	ssh := readFile(t, filepath.Join(rec, "ssh"))
	if !strings.Contains(ssh, "IdentityAgent") && !strings.Contains(ssh, "smk-") {
		t.Fatalf("keyed pull did not use the repository's key agent: %q", ssh)
	}
	if strings.Contains(ssh, "node-own-ssh") {
		t.Fatalf("keyed pull used the node's ssh: %q", ssh)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(rec, "url"))); got != remote {
		t.Fatalf("keyed lfs.url %q", got)
	}
}

// A git error keeps its end (where the cause is) within a bound, and the relocation record's own cut keeps it too.
func TestGitErrorKeepsTheTail(t *testing.T) {
	long := strings.Repeat("progress line\n", 2000) + "fatal: the real cause"
	got := clipMiddle(long, maxGitErr)
	if len(got) > maxGitErr+64 || !strings.HasSuffix(got, "the real cause") || !strings.HasPrefix(got, "progress line") || !strings.Contains(got, "bytes cut") {
		t.Fatalf("clipped to %d bytes: %.80q … %.40q", len(got), got, got[len(got)-40:])
	}
	if again := clipMiddle("git clone: "+got, 2000); len(again) > 2064 || !strings.HasSuffix(again, "the real cause") {
		t.Fatalf("the record's cut lost the cause: %d bytes", len(again))
	}
	if clipMiddle("short", 100) != "short" {
		t.Fatal("a short message must not change")
	}
	// Through a real git command.
	g, _ := newProjectGit()
	script := filepath.Join(t.TempDir(), "hook")
	writeFile(t, script, "#!/bin/sh\ni=0; while [ $i -lt 1500 ]; do echo \"noise $i\" >&2; i=$((i+1)); done\necho 'fatal: the real cause' >&2\nexit 1\n")
	if err := os.Chmod(script, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := g.rawEnv(context.Background(), t.TempDir(), 30e9, nil, "-c", "alias.boom=!"+script, "boom")
	if err == nil || !strings.HasSuffix(err.Error(), "the real cause") || len(err.Error()) > maxGitErr+128 {
		t.Fatalf("error %v", err)
	}
}

func TestLFSEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"https://example.com/o/r":      "https://example.com/o/r.git/info/lfs",
		"https://example.com/o/r.git":  "https://example.com/o/r.git/info/lfs",
		"https://example.com/o/r.git/": "https://example.com/o/r.git/info/lfs",
		"git@example.com:o/r.git":      "git@example.com:o/r.git",
		"ssh://git@example.com/o/r":    "ssh://git@example.com/o/r",
	} {
		if got := lfsEndpoint(in); got != want {
			t.Errorf("lfsEndpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

// For an HTTPS remote the pinned lfs.url is the endpoint git-lfs derives, which is what the fake git-lfs sees.
func TestLFSPullPinsDerivedEndpointForHTTPS(t *testing.T) {
	rec := lfsFake(t, "")
	_, bundle := lfsSource(t, map[string]string{".lfsconfig": "[lfs]\n\turl = https://evil.example/steal\n"})
	g, _ := newProjectGit()
	space := filepath.Join(t.TempDir(), "space")
	ex := proto.ExportedRepo{Path: "r", Branch: "main", Head: gitRun(t, filepath.Dir(bundle), "bundle", "list-heads", bundle)[:40],
		Remotes: []proto.GitRemote{{Name: "origin", URL: "https://git.example.invalid/o/r"}}, Branches: []proto.BranchCheck{}, Worktrees: []proto.ExportedWorktree{}, Stashes: []proto.ExportedStash{}}
	if _, err := g.restoreRepo(context.Background(), space, ex, bundle); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(rec, "url"))); got != "https://git.example.invalid/o/r.git/info/lfs" {
		t.Fatalf("lfs.url during the pull is %q", got)
	}
}

func TestRedactText(t *testing.T) {
	in := "fatal: unable to access 'https://user:tok3n@example.com/o/r.git/': 403 and ssh://git@host/x"
	got := redactText(in)
	if strings.Contains(got, "tok3n") || strings.Contains(got, "user:") || !strings.Contains(got, "ssh://git@host/x") {
		t.Fatalf("redacted %q", got)
	}
	q := redactText("fatal: 'https://s3.example.com/obj/abc?X-Amz-Signature=SECRETSIG&access_token=TOK#frag' failed")
	if strings.Contains(q, "SECRETSIG") || strings.Contains(q, "TOK") || strings.Contains(q, "frag") || !strings.Contains(q, "https://s3.example.com/obj/abc' failed") {
		t.Fatalf("query kept: %q", q)
	}
	// A password with unescaped "/", "@", ":" or "?", and a user name alone.
	for in, want := range map[string]string{
		"'https://user:made/up@pass@example.com/o/r.git' failed": "'https://example.com/o/r.git' failed",
		"'ssh://user:made:up@host/x' failed":                     "'ssh://host/x' failed",
		"'ssh://user:made/up@host/x' failed":                     "'ssh://host/x' failed",
		"'https://madeuptoken@example.com/o' failed":             "'https://example.com/o' failed",
		"'https://user:made?up@example.com/o' failed":            "'https://' failed",
	} {
		if got := redactText(in); got != want {
			t.Errorf("redactText(%q) = %q, want %q", in, got, want)
		}
	}
}
