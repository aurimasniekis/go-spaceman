package memory

import (
	"slices"
	"testing"
)

func TestNoSubmodules(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{nil, nil},
		{[]string{"rev-parse", "HEAD"}, []string{"rev-parse", "HEAD"}},
		{[]string{"fetch", "x"}, []string{"fetch", "--no-recurse-submodules", "x"}},
		{[]string{"status"}, []string{"status", "--ignore-submodules=dirty"}},
		{[]string{"-c", "core.fileMode=true", "diff-files", "-z"}, []string{"-c", "core.fileMode=true", "diff-files", "--ignore-submodules=dirty", "-z"}},
		{[]string{"-C", "repo", "-c", "a.b=c", "pull"}, []string{"-C", "repo", "-c", "a.b=c", "pull", "--no-recurse-submodules"}},
		{[]string{"-c", "a.b=status"}, []string{"-c", "a.b=status"}},
		{[]string{"-c"}, []string{"-c"}},
	} {
		if got := NoSubmodules(tc.in); !slices.Equal(got, tc.want) {
			t.Errorf("%q: got %q, want %q", tc.in, got, tc.want)
		}
	}
}
