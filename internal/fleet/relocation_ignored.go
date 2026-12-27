package fleet

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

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

// The question stays under the length of a relocation's message (2000 bytes) whatever the names are: it lists at most
// shownRepos of a kind, each shortened to shownName bytes, after the counts and the instruction.
const (
	shownRepos = 10
	shownName  = 70
)

// shortName keeps the end of a long path, which tells repositories apart.
func shortName(p string) string {
	if len(p) <= shownName {
		return p
	}
	i := len(p) - shownName
	for i < len(p) && !utf8.RuneStart(p[i]) {
		i++
	}
	return "…" + p[i:]
}

func nameList(paths []string, where string) string {
	var out []string
	for _, p := range paths[:min(len(paths), shownRepos)] {
		out = append(out, shortName(p))
	}
	s := strings.Join(out, ", ")
	if n := len(paths) - len(out); n > 0 {
		s += " and " + strconv.Itoa(n) + " more" + where
	}
	return s
}

// ignoredQuestion is what the operator is asked about c, and the record of it.
func ignoredQuestion(c *proto.SpaceCheck) (record, question string) {
	now := ignoredIn(c)
	b, _ := json.Marshal(now)
	var counts, names []string
	if n := len(now.Repos); n > 0 {
		counts = append(counts, strconv.Itoa(n)+" Git repositories found in ignored folders, which a relocation does not carry, will be deleted")
		names = append(names, "will be deleted: "+nameList(now.Repos, ", listed with the issues"))
	}
	unnamed := 0
	for _, n := range now.More {
		unnamed += n
	}
	if unnamed > 0 {
		counts = append(counts, strconv.Itoa(unnamed)+" further repositories in ignored folders are not named and will be deleted too")
	}
	if n := len(now.Unsearched); n > 0 {
		counts = append(counts, "in "+strconv.Itoa(n)+" repositories not all ignored folders could be looked through, so there may be further ones")
		names = append(names, "not all ignored folders of "+nameList(now.Unsearched, "")+" could be looked through")
	}
	if now.OldAgent {
		counts = append(counts, "the source node's agent is too old to look inside ignored folders, so repositories there are not named and will be deleted")
	}
	question = "confirm before the source folder is deleted: push or copy what you still need, then retry to confirm. " + strings.Join(counts, "; ")
	if len(names) > 0 {
		question += ". " + strings.Join(names, "; ")
	}
	return string(b), question
}
