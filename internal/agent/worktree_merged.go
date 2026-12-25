package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// A squash or rebase merge leaves a worktree's own commits on no branch of the remote once the pull request's branch is
// deleted. The forge still keeps them, as refs/pull/<number>/head, which nobody can push to or delete. So a HEAD that is
// exactly the head commit of a merged pull request counts as pushed (ADR-0107 decision 10). It takes two sources, and
// neither is enough alone: central says which pull request was merged with that head (from the forge's events; Git does
// not tell merged from closed), and the repository's configured remote says that this pull request's head is that commit
// (so a wrong or forged event, or one of another repository, never vouches for work the remote does not hold).

// errNoMergedPull: central knows no merged pull request with this head.
var errNoMergedPull = errors.New("no merged pull request is known with this head commit")

// pullHeadRef is the ref under which the forge keeps a pull request's head commit.
func pullHeadRef(number int64) string { return fmt.Sprintf("refs/pull/%d/head", number) }

// mergedPull returns the number of the pull request among merged whose head is head, asking the configured remote now
// (git ls-remote, never the repository's refs, which agents can write).
func mergedPull(ctx context.Context, g *projectGit, repoDir string, src proto.RepoSource, merged []proto.MergedPull, head string) (int64, error) {
	numbers := map[string]int64{}
	args := []string{"ls-remote", "--", src.URL}
	for _, m := range merged {
		if ref := pullHeadRef(m.Number); m.Head == head && m.Number > 0 && numbers[ref] == 0 {
			numbers[ref] = m.Number
			args = append(args, ref)
		}
	}
	if len(numbers) == 0 {
		return 0, errNoMergedPull
	}
	auth, err := newRepoAuth(ctx, src)
	if err != nil {
		return 0, err
	}
	defer auth.Close()
	out, err := g.runEnv(ctx, repoDir, lsRemoteBudget, auth.Env(), args...)
	if err != nil {
		return 0, sshError(err, src.SSHKey != "")
	}
	for ln := range strings.SplitSeq(out, "\n") {
		// ls-remote matches the end of a ref's name, so a branch named refs/pull/<n>/head is listed too: only the exact ref
		// counts.
		sha, ref, ok := strings.Cut(strings.TrimSpace(ln), "\t")
		if n := numbers[ref]; ok && n != 0 && sha == head {
			return n, nil
		}
	}
	return 0, fmt.Errorf("the remote does not name this commit as the head of pull request #%d", merged[0].Number)
}
