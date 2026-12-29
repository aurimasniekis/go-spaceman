package store

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// sqlc's SQLite engine can leave a named parameter unsubstituted in some positions (seen with `sqlc.arg(x) IN (…)`),
// which only fails at runtime with a syntax error. Every generated query must be fully substituted.
func TestGeneratedQueriesFullySubstituted(t *testing.T) {
	t.Parallel()
	files, _ := filepath.Glob(filepath.Join("db", "*.go"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"sqlc.arg(", "sqlc.narg("} {
			if strings.Contains(string(b), bad) {
				t.Errorf("%s contains an unsubstituted %s parameter", f, bad)
			}
		}
	}
}

// sqlc numbers SQLite parameters (?2) as if a slice list before them held one value, and the list then expands to as many
// as it is given: with two or more, a later ?2 binds a list value and the query silently answers wrongly. A numbered
// parameter therefore goes before every slice list.
func TestNoNumberedParameterAfterSlice(t *testing.T) {
	t.Parallel()
	query := regexp.MustCompile("(?s)const (\\w+) = `(.*?)`")
	numbered := regexp.MustCompile(`\?\d`)
	files, _ := filepath.Glob(filepath.Join("db", "*.sql.go"))
	slices := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range query.FindAllStringSubmatch(string(b), -1) {
			_, after, ok := strings.Cut(m[2], "/*SLICE:")
			if !ok {
				continue
			}
			slices++
			if bad := numbered.FindString(after); bad != "" {
				t.Errorf("%s: %s has %s after a slice list; move that condition before the list", f, m[1], bad)
			}
		}
	}
	if slices == 0 {
		t.Fatal("no query with a slice list found: the check reads nothing")
	}
}
