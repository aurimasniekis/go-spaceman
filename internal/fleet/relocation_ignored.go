package fleet

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

// A relocation never carries a Git repository inside an ignored folder. With recovery "delete" it goes with the source
// folder, so the operator is asked first, and only what was asked counts as confirmed: a repository that turns up later
// is asked about again, whatever the saved reports say.

// ignoredAsked is what a check report says about such repositories, as the operator was asked about it.
type ignoredAsked struct {
	Repos      []string       `json:"repos,omitempty"`
	More       map[string]int `json:"more,omitempty"`       // repository path: how many are not named
	Unsearched []string       `json:"unsearched,omitempty"` // repositories whose ignored folders were not all looked through
	OldAgent   bool           `json:"old_agent,omitempty"`  // the node did not look into ignored folders at all
}

func ignoredIn(c *proto.SpaceCheck) ignoredAsked {
	a := ignoredAsked{More: map[string]int{}, OldAgent: !c.IgnoredSearched && len(c.Repositories) > 0}
	for _, r := range c.Repositories {
		a.Repos = append(a.Repos, r.IgnoredRepos...)
		if r.IgnoredMore > 0 {
			a.More[r.Path] = r.IgnoredMore
		}
		if r.IgnoredUnsearched {
			a.Unsearched = append(a.Unsearched, r.Path)
		}
	}
	return a
}

// askedAbout reports whether the recorded question covers everything c has; there is nothing to cover when c has no
// repository that may be in an ignored folder.
func askedAbout(record string, c *proto.SpaceCheck) bool {
	var was ignoredAsked
	_ = json.Unmarshal([]byte(record), &was) // no record covers nothing
	now := ignoredIn(c)
	for _, p := range now.Repos {
		if !slices.Contains(was.Repos, p) {
			return false
		}
	}
	for p, n := range now.More {
		if n > was.More[p] {
			return false
		}
	}
	for _, p := range now.Unsearched {
		if !slices.Contains(was.Unsearched, p) {
			return false
		}
	}
	return !now.OldAgent || was.OldAgent
}

// ignoredQuestion is what the operator is asked about c, and the record of it.
func ignoredQuestion(c *proto.SpaceCheck) (record, question string) {
	now := ignoredIn(c)
	b, _ := json.Marshal(now)
	var parts []string
	if names := now.Repos; len(names) > 0 {
		more := ""
		if len(names) > 10 {
			names, more = names[:10], " and "+strconv.Itoa(len(names)-10)+" more, listed with the issues"
		}
		parts = append(parts, "it holds Git repositories inside ignored folders, which a relocation does not carry and which will be deleted: "+
			strings.Join(names, ", ")+more)
	}
	unnamed := 0
	for _, n := range now.More {
		unnamed += n
	}
	if unnamed > 0 {
		parts = append(parts, strconv.Itoa(unnamed)+" further repositories in ignored folders are not named and will be deleted too")
	}
	if len(now.Unsearched) > 0 {
		parts = append(parts, "not all ignored folders of "+strings.Join(now.Unsearched[:min(len(now.Unsearched), 10)], ", ")+
			" could be looked through, so there may be further repositories that will be deleted")
	}
	if now.OldAgent {
		parts = append(parts, "the source node's agent is too old to look inside ignored folders, so repositories there are not named and will be deleted")
	}
	return string(b), "confirm before the source folder is deleted: " + strings.Join(parts, "; ") +
		". Push or copy what you still need, then retry to confirm"
}
