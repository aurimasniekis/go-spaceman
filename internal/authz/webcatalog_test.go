package authz

import (
	"os"
	"regexp"
	"slices"
	"testing"
)

// TestWebPermissionCatalogMatches keeps the web UI's permission picker (web/src/lib/permissions.ts) in step with the
// catalog: same names, the same lowest role and the same global-only flag.
func TestWebPermissionCatalogMatches(t *testing.T) {
	src, err := os.ReadFile("../../web/src/lib/permissions.ts")
	if err != nil {
		t.Fatal(err)
	}
	re := regexp.MustCompile(`(?m)^  \['([a-z_]+:[a-z_]+)', '(viewer|operator|admin)'(, true)?\],$`)
	var got, want []string
	for _, m := range re.FindAllStringSubmatch(string(src), -1) {
		got = append(got, m[1]+"|"+m[2]+"|"+map[bool]string{true: "g", false: ""}[m[3] != ""])
	}
	for _, p := range catalog {
		lvl := "admin"
		switch {
		case RoleHas(RoleViewer, p):
			lvl = "viewer"
		case RoleHas(RoleOperator, p):
			lvl = "operator"
		}
		want = append(want, p.String()+"|"+lvl+"|"+map[bool]string{true: "g", false: ""}[p.GlobalOnly])
	}
	if !slices.Equal(got, want) {
		t.Fatalf("web/src/lib/permissions.ts is out of step with the catalog:\n got %v\nwant %v", got, want)
	}
}
