package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
	"github.com/aurimasniekis/go-spaceman/internal/secrets"
)

// SM-INQ-012, SM-INQ-014: a file whose masking doesn't end in time gives no content and is not listed as read.
func TestInquiryMaskingIsEnded(t *testing.T) {
	e := newInqEnv(t, map[string]string{"docs/a.md": "needle\n", "docs/b.md": "needle, slow\n", "docs/c.md": "needle\n"})
	e.pin()
	mask, search, call := maskSource, searchTime, inquiryReadLimit
	t.Cleanup(func() { maskSource, searchTime, inquiryReadLimit = mask, search, call })
	// The masking of one file lasts until its context ends.
	maskSource = func(ctx context.Context, text string, o secrets.Options) (string, error) {
		if strings.Contains(text, "slow") {
			<-ctx.Done()
			return "", ctx.Err()
		}
		return mask(ctx, text, o)
	}
	searchTime = 5 * time.Second
	text := e.search("needle")
	if !strings.HasPrefix(text, "1 matching lines") || !strings.Contains(text, "cut short at its time limit") || strings.Contains(text, "slow") {
		t.Errorf("search: %s", text)
	}
	if len(e.records) != 1 || len(e.records[0].Items) != 1 || e.records[0].Items[0].Path != "docs/a.md" {
		t.Errorf("records %+v", e.records)
	}
	inquiryReadLimit = 5 * time.Second
	if text, res := e.read("docs/b.md"); res.OK || text != "" || res.Result != nil || len(e.records) != 1 {
		t.Errorf("read: %q %+v, records %+v", text, res, e.records)
	}
}

// SM-INQ-010: a repository comes from an allowed address, is the pinned commit and fits its limits.
func TestInquiryFetchRefuses(t *testing.T) {
	e := newInqEnv(t, map[string]string{"README.md": "first\n"})
	fails := func(what, want string) {
		t.Helper()
		err := e.a.pinInquirySources(e.ctx, e.run, bridgeToken)
		if _, gone := os.Lstat(e.a.inquirySources(e.run)); err == nil || !strings.Contains(err.Error(), want) || !os.IsNotExist(gone) {
			t.Errorf("%s: %v, copies %v", what, err, gone)
		}
	}
	// An address Git would fetch from, but the check of addresses refuses.
	origin := e.origin
	spaced := filepath.Join(t.TempDir(), "a repo")
	if err := os.Symlink(origin, spaced); err != nil {
		t.Fatal(err)
	}
	e.origin = spaced
	fails("an address with a space", "the URL must not contain whitespace")
	e.origin = origin

	// The ID of a tag is fetched like a commit's, and brings another commit.
	gitRun(t, origin, "tag", "-a", "-m", "x", "v1")
	e.pins[e.repo] = gitRun(t, origin, "rev-parse", "v1^{tag}")
	fails("a tag for a commit", "the fetch did not bring the commit")

	// Too big while it is still coming: this server never ends.
	limit, size, check := inquiryFetchLimit, maxInquirySources, inquiryFetchCheck
	t.Cleanup(func() { inquiryFetchLimit, maxInquirySources, inquiryFetchCheck = limit, size, check })
	e.origin, _ = silentGit(t)
	e.pins[e.repo] = strings.Repeat("a", 40)
	inquiryFetchLimit, maxInquirySources, inquiryFetchCheck = 30*time.Second, 10, 20*time.Millisecond
	if err := e.a.pinInquirySources(e.ctx, e.run, bridgeToken); !errors.Is(err, errSourceTooBig) {
		t.Errorf("too big during the fetch: %v", err)
	}
}

// SM-INQ-010, SM-INQ-011: reading takes the objects as they are, a list of files of bounded length, and only the run's
// and the repository's own folders.
func TestInquiryReadRefuses(t *testing.T) {
	e := newInqEnv(t, map[string]string{"README.md": "first\n", "docs/a.md": "other\n"})
	e.pin()
	dir := filepath.Join(e.a.inquirySources(e.run), e.repo)
	blob := func(path string) string { return gitRun(t, e.origin, "rev-parse", "HEAD:"+path) }
	gitRun(t, dir, "replace", blob("README.md"), blob("docs/a.md"))
	if text, res := e.read("README.md"); !res.OK || !strings.Contains(text, "1: first\n") {
		t.Errorf("a replaced object: %q %+v", text, res)
	}

	entries := maxTreeEntries
	t.Cleanup(func() { maxTreeEntries = entries })
	maxTreeEntries = 1
	if _, res := e.read("README.md"); res.OK {
		t.Error("a list of files longer than allowed")
	}
	maxTreeEntries = entries

	// IDs that lead to the same folder by another way.
	args := json.RawMessage(`{"repository":"app","path":"README.md"}`)
	run := "x/../" + e.run
	if _, err := e.a.readForInquiry(e.ctx, bridgeRequest{Run: run, Token: bridgeToken, Tool: proto.ToolRepoRead, Args: args}); err == nil {
		t.Error("a malformed run ID")
	}
	ask := e.a.askInquiry
	e.a.askInquiry = func(ctx context.Context, c proto.InquiryCall) proto.InquiryReply {
		res := ask(ctx, c)
		if c.Op == proto.InquiryScopeOp {
			res.Scope.Repositories[0].ID = "../" + inquirySourcesDir + "/" + e.repo
		}
		return res
	}
	if _, res := e.read("README.md"); res.OK {
		t.Error("a malformed repository ID")
	}
}

// SM-INQ-010: a server that honours the filter leaves large files out; the others are read without asking it again.
func TestInquiryFetchLeavesLargeFilesOut(t *testing.T) {
	e := newInqEnv(t, map[string]string{"README.md": "first\n", "docs/big.md": strings.Repeat("a line of text\n", 80_000)})
	gitRun(t, e.origin, "config", "uploadpack.allowFilter", "true")
	big := gitRun(t, e.origin, "rev-parse", "HEAD:docs/big.md")
	// As a URL: Git takes no local path as the name of what a filtered fetch came from.
	origin := e.origin
	e.origin = "file://" + origin
	e.pin()
	e.origin = origin
	dir := filepath.Join(e.a.inquirySources(e.run), e.repo)
	if have := gitRun(t, dir, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)"); strings.Contains(have, big) {
		t.Fatal("the large file was fetched")
	}
	if err := os.RemoveAll(e.origin); err != nil {
		t.Fatal(err)
	}
	if text, res := e.read("README.md"); !res.OK || !strings.Contains(text, "1: first\n") {
		t.Errorf("read: %q %+v", text, res)
	}
	if _, res := e.read("docs/big.md"); res.OK || res.Error != errNoFile.Error() {
		t.Errorf("the large file: %+v", res)
	}
	if list, res := e.call("repo_list", map[string]any{"repository": "app"}); !res.OK || strings.Contains(list, "big") || !strings.Contains(list, "README.md") {
		t.Errorf("list: %q %+v", list, res)
	}
	if text := e.search("line of"); !strings.HasPrefix(text, "0 matching") {
		t.Errorf("search: %s", text)
	}
}
