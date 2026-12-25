package eventwaits

import (
	"context"
	"net/url"
	"strconv"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// recordMerged keeps the head commit of a merged pull request for MergedRetention (ADR-0107 decision 10): the safe
// removal of a worktree needs it long after the fact is gone. A merge is final, so the row is written whatever the
// order the events arrive in, and a repeated event changes nothing. An event whose pull request URL does not name the
// event's own repository and number leaves no row. The row is a claim of an untrusted event: the node acts on it only
// when the repository's configured remote names the same commit as that pull request's head.
func (svc *Service) recordMerged(ctx context.Context, tx *store.Tx, spaceID string, f fact, repo string) error {
	if f.kind != KindPullRequest || f.prState != "merged" {
		return nil
	}
	head := strings.ToLower(f.headSHA)
	host := pullRequestHost(f.htmlURL, repo, f.key)
	number, _ := strconv.ParseInt(f.key, 10, 64) // parse wrote the key from a positive number
	if number <= 0 || host == "" || !proto.IsObjectID(head) {
		return nil
	}
	return tx.Q.InsertMergedPullRequest(ctx, db.InsertMergedPullRequestParams{SpaceID: spaceID, Host: host, Repository: strings.ToLower(repo),
		HeadSha: head, Number: number, RecordedAt: tx.NowMicros()})
}

// pullRequestHost is the lower-case host of https://<host>/<repo>/pull/<number>, or "" when raw is anything else.
func pullRequestHost(raw, repo, number string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || !strings.EqualFold(u.Path, "/"+repo+"/pull/"+number) {
		return ""
	}
	return strings.ToLower(u.Host)
}
