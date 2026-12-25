package worktrees

import (
	"context"
	"net/url"
	"strings"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/store/db"
)

// mergedPulls are the merged pull requests of the repository at repoURL whose head commit is head, as the space's events
// told (ADR-0107 decision 10), with the time the newest record was written. None for a URL that names no
// <host>/<owner>/<name> repository, and for a head that is not a full commit ID.
func mergedPulls(ctx context.Context, q *db.Queries, spaceID, repoURL, head string) ([]proto.MergedPull, time.Time, error) {
	host, name := forgeRepo(repoURL)
	if host == "" || !proto.IsObjectID(head) {
		return nil, time.Time{}, nil
	}
	rows, err := q.ListMergedPullRequestsByHead(ctx, db.ListMergedPullRequestsByHeadParams{SpaceID: spaceID, Host: host, Repository: name, HeadSha: head,
		Lim: proto.MaxMergedPulls})
	if err != nil {
		return nil, time.Time{}, err
	}
	var out []proto.MergedPull
	var at int64
	for _, r := range rows {
		out, at = append(out, proto.MergedPull{Number: r.Number, Head: head}), max(at, r.RecordedAt)
	}
	return out, time.UnixMicro(at), nil
}

// forgeRepo splits a clone URL (https://, ssh:// or scp-like) into the forge's host and owner/name, both in lower case;
// both are empty for anything else (a local path, a deeper or shorter path). ssh.github.com is GitHub's SSH endpoint on
// port 443, not another forge.
func forgeRepo(raw string) (host, repo string) {
	var p string
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil || strings.EqualFold(u.Scheme, "file") {
			return "", ""
		}
		// A port of https names another server; one of ssh says nothing about the forge's web address.
		host, p = u.Hostname(), u.Path
		if s := strings.ToLower(u.Scheme); (s == "https" || s == "http") && u.Port() != "" && u.Port() != "443" {
			host = u.Host
		}
	} else if h, rest, ok := strings.Cut(raw, ":"); ok && !strings.Contains(h, "/") {
		host, p = h[strings.LastIndex(h, "@")+1:], rest
	}
	p = strings.TrimSuffix(strings.Trim(p, "/"), ".git")
	owner, name, ok := strings.Cut(p, "/")
	if host == "" || !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", ""
	}
	if host = strings.ToLower(host); host == "ssh.github.com" {
		host = "github.com"
	}
	return host, strings.ToLower(p)
}

// refusal is the node's latest answer for a worktree when that was a refusal.
type refusal struct {
	head string // the HEAD it was refused at
	at   time.Time
}

// stillRefused returns whether a worktree's last removal was refused at its current HEAD and nothing central knows of has
// changed since: a pull request with that head recorded as merged after the refusal makes it worth asking again.
func (svc *Service) stillRefused(ctx context.Context, spaceID string, since time.Time) (func(Entry) (bool, error), error) {
	refused, err := svc.refusedHeads(ctx, spaceID, since)
	if err != nil {
		return nil, err
	}
	rows, err := svc.s.R().ListSpaceRepositories(ctx, spaceID)
	if err != nil {
		return nil, err
	}
	urls := map[string]string{}
	for _, r := range rows {
		urls[r.Path] = r.Url
	}
	return func(e Entry) (bool, error) {
		r, ok := refused[[2]string{e.Repo, e.Name}]
		if !ok || r.head == "" || r.head != e.Head {
			return false, nil
		}
		pulls, at, err := mergedPulls(ctx, svc.s.R(), spaceID, urls[e.Repo], e.Head)
		return err == nil && (len(pulls) == 0 || !at.After(r.at)), err
	}, nil
}
