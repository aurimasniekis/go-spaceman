package app_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aurimasniekis/go-spaceman/internal/api"
	"github.com/aurimasniekis/go-spaceman/internal/app"
	"github.com/aurimasniekis/go-spaceman/internal/audit"
	"github.com/aurimasniekis/go-spaceman/internal/auth"
	"github.com/aurimasniekis/go-spaceman/internal/authz"
	"github.com/aurimasniekis/go-spaceman/internal/fleet"
	"github.com/aurimasniekis/go-spaceman/internal/proto"
)

func TestDiskUsageRules(t *testing.T) {
	t.Parallel()
	d := app.SpecDeps()
	for id, want := range map[string]api.Rule{
		"get-space-disk-usage": api.InSpace(authz.SpaceRead), "get-space-disk-usage-history": api.InSpace(authz.SpaceRead),
		"list-disk-usage": api.FilteredRead(), "get-node-disk-usage": api.Global(authz.NodeRead),
	} {
		if got, ok := d.RuleFor(id); !ok || got != want {
			t.Errorf("%s: %+v, want %+v", id, got, want)
		}
	}
}

type diskScanBody struct {
	NodeID          string `json:"node_id"`
	Stale           bool   `json:"stale"`
	Off             bool   `json:"off"`
	IntervalSeconds int64  `json:"interval_seconds"`
	NodeLevel       *struct {
		FSTotal int64 `json:"fs_total_bytes"`
		FSFree  int64 `json:"fs_free_bytes"`
	} `json:"node_level"`
}

type diskItem struct {
	SpaceID    string `json:"space_id"`
	NodeID     string `json:"node_id"`
	TotalBytes int64  `json:"total_bytes"`
	Categories []struct {
		Name string `json:"name"`
	} `json:"categories"`
	Scan diskScanBody `json:"scan"`
}

type diskList struct {
	Items []diskItem `json:"items"`
	Nodes []struct {
		NodeID     string       `json:"node_id"`
		Reported   bool         `json:"reported"`
		Scan       diskScanBody `json:"scan"`
		Categories []struct {
			Name string `json:"name"`
		} `json:"categories"`
		Spaces []struct {
			SpaceID    string `json:"space_id"`
			Name       string `json:"name"`
			TotalBytes int64  `json:"total_bytes"`
			Other      bool   `json:"other"`
		} `json:"spaces"`
	} `json:"nodes"`
}

// The disk usage operations over HTTP (ADR-0121): a space's members see their space only, another space's reader sees
// nothing of it, a node:read admin sees the node-level figures, and a token narrowed to one space is limited to it.
func TestDiskUsageAPIPermissions(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	e.enroll()
	ctx := context.Background()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	nodeID := nodes[0].ID
	spA, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "dka", Name: "Disk A", NodeID: nodeID})
	if err != nil {
		t.Fatal(err)
	}
	spB, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "dkb", Name: "Disk B", NodeID: nodeID})
	if err != nil {
		t.Fatal(err)
	}
	fig := func(b int64) proto.DiskFigure { return proto.DiskFigure{Bytes: b, Files: 1, Complete: true} }
	now := time.Now().UTC()
	rep := proto.DiskUsageReport{ScanID: "scan1", StartedAt: now.Add(-time.Minute), FinishedAt: now.Add(-time.Second), Complete: true, IntervalNS: int64(time.Hour),
		Entries: 77, FS: proto.DiskFS{TotalBytes: 5000, FreeBytes: 2000},
		Spaces: []proto.DiskSpace{
			{SpaceID: spA.ID, Categories: map[string]proto.DiskFigure{"worktrees": fig(100), "memory": fig(10)}},
			{SpaceID: spB.ID, Categories: map[string]proto.DiskFigure{"worktrees": fig(1_000_000)}},
		},
		Node: map[string]proto.DiskFigure{"journal": fig(555)}}
	if res, err := e.c.DiskUsage.Report(ctx, nodeID, rep); err != nil || !res.Stored {
		t.Fatalf("report: %+v %v", res, err)
	}

	mkToken := func(email string, grants []auth.GrantInput, tokenGrants []auth.GrantInput) string {
		t.Helper()
		u, err := e.c.Auth.Create(ctx, audit.System, auth.CreateInput{Email: email, DisplayName: email, Grants: grants})
		if err != nil {
			t.Fatal(err)
		}
		u, _ = e.c.Auth.Get(ctx, u.ID)
		_, tok, err := e.c.Auth.CreateAPIToken(ctx, &auth.Principal{User: u}, "dk", tokenGrants, 24*time.Hour, false)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	gA := []auth.GrantInput{{Role: authz.RoleViewer, Domain: spA.ID}}
	gAll := []auth.GrantInput{{Role: authz.RoleAdmin, Domain: authz.Global}}
	memberA := mkToken("dka@example.com", gA, gA)
	memberB := mkToken("dkb@example.com", []auth.GrantInput{{Role: authz.RoleViewer, Domain: spB.ID}}, []auth.GrantInput{{Role: authz.RoleViewer, Domain: spB.ID}})
	nodeAdmin := mkToken("dkadm@example.com", gAll, gAll)
	narrowed := mkToken("dknarrow@example.com", gAll, gA)
	// A reader of a third space only: it reads neither A nor B.
	spC, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "dkc", Name: "Disk C", NodeID: nodeID})
	if err != nil {
		t.Fatal(err)
	}
	gC := []auth.GrantInput{{Role: authz.RoleViewer, Domain: spC.ID}}
	nobody := mkToken("dknone@example.com", gC, gC)
	// A user who is admin whose token is narrowed to node:read only: it reads no space.
	u, err := e.c.Auth.Create(ctx, audit.System, auth.CreateInput{Email: "dknr@example.com", DisplayName: "dknr", Grants: gAll})
	if err != nil {
		t.Fatal(err)
	}
	u, _ = e.c.Auth.Get(ctx, u.ID)
	_, nodeOnly, err := e.c.Auth.CreateScopedAPIToken(ctx, &auth.Principal{User: u}, "dk", []auth.TokenGrantInput{{Role: authz.RoleViewer, Domain: authz.Global, Permissions: []string{"node:read"}}}, 24*time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	// A token narrowed to run:read in space A: it cannot read A's disk usage.
	_, runOnly, err := e.c.Auth.CreateScopedAPIToken(ctx, &auth.Principal{User: u}, "dk", []auth.TokenGrantInput{{Role: authz.RoleViewer, Domain: spA.ID, Permissions: []string{"run:read"}}}, 24*time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}

	get := func(tok, path string, q url.Values) (int, string) {
		t.Helper()
		u := e.srv.URL + api.Prefix + path
		if len(q) > 0 {
			u += "?" + q.Encode()
		}
		req, _ := http.NewRequest(http.MethodGet, u, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var raw json.RawMessage
		_ = json.NewDecoder(res.Body).Decode(&raw)
		return res.StatusCode, string(raw)
	}
	decode := func(body string) diskList {
		t.Helper()
		var l diskList
		if err := json.Unmarshal([]byte(body), &l); err != nil {
			t.Fatal(err)
		}
		return l
	}

	// A space's own view: members of A get A with no node-level fields; B's figures never appear.
	for name, tok := range map[string]string{"member A": memberA, "narrowed token": narrowed} {
		st, body := get(tok, "/spaces/"+spA.ID+"/disk-usage", nil)
		if st != http.StatusOK {
			t.Fatalf("%s: %d %s", name, st, body)
		}
		l := decode(body)
		if len(l.Items) != 1 || l.Items[0].SpaceID != spA.ID || l.Items[0].TotalBytes != 110 || len(l.Items[0].Categories) != 2 {
			t.Fatalf("%s: %s", name, body)
		}
		if l.Items[0].Scan.NodeLevel != nil || strings.Contains(body, "fs_total_bytes") || strings.Contains(body, "journal") {
			t.Fatalf("%s: node-level fields without node:read: %s", name, body)
		}
		if st, body := get(tok, "/spaces/"+spB.ID+"/disk-usage", nil); st != http.StatusForbidden && st != http.StatusNotFound {
			t.Fatalf("%s reading space B: %d %s", name, st, body)
		}
		if st, _ := get(tok, "/spaces/"+spB.ID+"/disk-usage/history", nil); st != http.StatusForbidden && st != http.StatusNotFound {
			t.Fatalf("%s reading B's history: %d", name, st)
		}
		if st, _ := get(tok, "/nodes/"+nodeID+"/disk-usage", nil); st != http.StatusForbidden {
			t.Fatalf("%s reading the node view: %d", name, st)
		}
	}
	if st, _ := get(nobody, "/spaces/"+spA.ID+"/disk-usage", nil); st != http.StatusForbidden && st != http.StatusNotFound {
		t.Fatalf("no grant: %d", st)
	}

	// The cross-space list: only the readable spaces, whatever the filters ask for; node-level parts only with node:read.
	for name, tok := range map[string]string{"member A": memberA, "narrowed token": narrowed} {
		for fname, q := range map[string]url.Values{"none": nil, "space B": {"space_id": {spB.ID}}, "node": {"node_id": {nodeID}}} {
			st, body := get(tok, "/disk-usage", q)
			if st != http.StatusOK {
				t.Fatalf("%s/%s: %d %s", name, fname, st, body)
			}
			l := decode(body)
			if len(l.Nodes) != 0 || strings.Contains(body, spB.ID) || strings.Contains(body, "Disk B") || strings.Contains(body, "1000000") || strings.Contains(body, "fs_total_bytes") {
				t.Fatalf("%s/%s leaks: %s", name, fname, body)
			}
			if fname != "space B" && (len(l.Items) != 1 || l.Items[0].SpaceID != spA.ID) {
				t.Fatalf("%s/%s: %s", name, fname, body)
			}
		}
	}
	if st, body := get(memberB, "/disk-usage", nil); st != http.StatusOK || strings.Contains(body, spA.ID) || len(decode(body).Items) != 1 {
		t.Fatalf("member B: %d %s", st, body)
	}
	// A reader of neither space gets an empty list, not an error.
	if st, body := get(nobody, "/disk-usage", nil); st != http.StatusOK || len(decode(body).Items) != 0 || strings.Contains(body, spA.ID) {
		t.Fatalf("no grant list: %d %s", st, body)
	}
	// A run:read-only token reads nothing of the space's disk usage.
	if st, body := get(runOnly, "/disk-usage", nil); st != http.StatusOK || len(decode(body).Items) != 0 || !strings.Contains(body, "\"items\":[]") {
		t.Fatalf("run:read list: %d %s", st, body)
	}
	if st, body := get(runOnly, "/spaces/"+spA.ID+"/disk-usage", nil); st != http.StatusNotFound {
		t.Fatalf("run:read space view: %d %s", st, body)
	}
	// A node:read-only token on an admin user sees the node but no space's name or ID; the bytes are folded.
	st, body := get(nodeOnly, "/nodes/"+nodeID+"/disk-usage", nil)
	if nn := decode("{\"nodes\":[" + body + "]}").Nodes; st != http.StatusOK || len(nn) != 1 || len(nn[0].Spaces) != 1 || !nn[0].Spaces[0].Other ||
		nn[0].Spaces[0].TotalBytes != 1_000_110 || nn[0].Spaces[0].SpaceID != "" || nn[0].Spaces[0].Name != "" ||
		strings.Contains(body, spA.ID) || strings.Contains(body, spB.ID) || strings.Contains(body, "Disk A") || strings.Contains(body, "Disk B") {
		t.Fatalf("node:read-only node view: %d %s", st, body)
	}
	// Member A reading the node view is refused (no node:read); a node:read token with space A readable names only A.
	// The filters and the days parameter really filter.
	if st, body := get(nodeAdmin, "/disk-usage", url.Values{"space_id": {spA.ID}}); st != http.StatusOK || len(decode(body).Items) != 1 || decode(body).Items[0].SpaceID != spA.ID {
		t.Fatalf("space filter: %d %s", st, body)
	}
	if st, body := get(nodeAdmin, "/disk-usage", url.Values{"node_id": {"nod_00000000000000000000000000"}}); st != http.StatusOK || len(decode(body).Items) != 0 {
		t.Fatalf("node filter: %d %s", st, body)
	}
	if st, body := get(nodeAdmin, "/disk-usage", url.Values{"node_id": {nodeID}}); st != http.StatusOK || len(decode(body).Items) != 2 {
		t.Fatalf("node filter (own node): %d %s", st, body)
	}
	if st, body := get(nodeAdmin, "/spaces/"+spA.ID+"/disk-usage/history", url.Values{"days": {"0"}}); st != http.StatusUnprocessableEntity {
		t.Fatalf("days=0: %d %s", st, body)
	}
	// A node:read admin sees both spaces, the node's file system and its node-level categories.
	st, body = get(nodeAdmin, "/disk-usage", nil)
	l := decode(body)
	if st != http.StatusOK || len(l.Items) != 2 || len(l.Nodes) != 1 || l.Nodes[0].Scan.NodeLevel == nil || l.Nodes[0].Scan.NodeLevel.FSTotal != 5000 ||
		len(l.Nodes[0].Categories) != 1 || l.Nodes[0].Categories[0].Name != "journal" {
		t.Fatalf("admin list: %d %s", st, body)
	}
	st, body = get(nodeAdmin, "/nodes/"+nodeID+"/disk-usage", nil)
	n := decode("{\"nodes\":[" + body + "]}").Nodes
	if st != http.StatusOK || len(n) != 1 || !n[0].Reported || len(n[0].Spaces) != 2 || n[0].Scan.NodeLevel == nil || n[0].Spaces[0].Name != "Disk B" {
		t.Fatalf("admin node view: %d %s", st, body)
	}
	if st, body := get(nodeAdmin, "/spaces/"+spA.ID+"/disk-usage", nil); st != http.StatusOK || decode(body).Items[0].Scan.NodeLevel == nil {
		t.Fatalf("admin space view lacks node-level fields: %d %s", st, body)
	}
	if st, body := get(nodeAdmin, "/spaces/"+spA.ID+"/disk-usage/history", url.Values{"days": {"7"}}); st != http.StatusOK || !strings.Contains(body, "\"total_bytes\":110") {
		t.Fatalf("history: %d %s", st, body)
	}

	// Empty states: a node that never reported, a space nothing was measured for.
	nb, _ := e.c.Fleet.CreateNode(ctx, admin, fleet.CreateNodeInput{Name: "node-b"})
	_ = nb
	all, _ := e.c.Fleet.ListNodes(ctx)
	for _, x := range all {
		if x.ID == nodeID {
			continue
		}
		st, body := get(nodeAdmin, "/nodes/"+x.ID+"/disk-usage", nil)
		var empty struct {
			Reported   bool  `json:"reported"`
			Categories []any `json:"categories"`
		}
		if err := json.Unmarshal([]byte(body), &empty); err != nil || st != http.StatusOK || empty.Reported || empty.Categories == nil {
			t.Fatalf("never-reported node: %d %s", st, body)
		}
	}
	if st, _ := get(nodeAdmin, "/nodes/nod_00000000000000000000000000/disk-usage", nil); st != http.StatusNotFound {
		t.Fatalf("unknown node: %d", st)
	}
	if st, body := get(nodeAdmin, "/spaces/"+spC.ID+"/disk-usage", nil); st != http.StatusOK || !strings.Contains(body, "\"items\":[]") {
		t.Fatalf("unmeasured space: %d %s", st, body)
	}
}

// stale is set when the scan is older than three intervals or the node is disconnected, and cleared by a fresh scan of
// a connected node; an interval of 0 reports the measurement as off.
func TestDiskUsageAPIStale(t *testing.T) {
	t.Parallel()
	e := newFleetEnv(t)
	e.enroll()
	e.startAgent()
	ctx := context.Background()
	nodes, _ := e.c.Fleet.ListNodes(ctx)
	nodeID := nodes[0].ID
	deadline := time.Now().Add(20 * time.Second)
	for !e.c.Fleet.Hub().Connected(nodeID) {
		if time.Now().After(deadline) {
			t.Fatal("the agent did not connect")
		}
		time.Sleep(50 * time.Millisecond)
	}
	sp, err := e.c.Fleet.CreateSpace(ctx, admin, fleet.CreateSpaceInput{Slug: "dks", Name: "Disk S", NodeID: nodeID})
	if err != nil {
		t.Fatal(err)
	}
	u, err := e.c.Auth.Create(ctx, audit.System, auth.CreateInput{Email: "dks@example.com", DisplayName: "dks", Grants: []auth.GrantInput{{Role: authz.RoleViewer, Domain: sp.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	u, _ = e.c.Auth.Get(ctx, u.ID)
	_, tok, err := e.c.Auth.CreateAPIToken(ctx, &auth.Principal{User: u}, "dk", []auth.GrantInput{{Role: authz.RoleViewer, Domain: sp.ID}}, 24*time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	read := func() diskItem {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, e.srv.URL+api.Prefix+"/spaces/"+sp.ID+"/disk-usage", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = res.Body.Close() }()
		var l diskList
		if err := json.NewDecoder(res.Body).Decode(&l); err != nil || res.StatusCode != http.StatusOK || len(l.Items) != 1 {
			t.Fatalf("read: %d %v %+v", res.StatusCode, err, l)
		}
		return l.Items[0]
	}
	send := func(scan string, finished time.Time, interval time.Duration) {
		t.Helper()
		rep := proto.DiskUsageReport{ScanID: scan, StartedAt: finished.Add(-time.Minute), FinishedAt: finished, Complete: true, IntervalNS: int64(interval),
			Spaces: []proto.DiskSpace{{SpaceID: sp.ID, Categories: map[string]proto.DiskFigure{"memory": {Bytes: 5, Files: 1, Complete: true}}}}}
		if res, err := e.c.DiskUsage.Report(ctx, nodeID, rep); err != nil || !res.Stored {
			t.Fatalf("report %s: %+v %v", scan, res, err)
		}
	}
	now := time.Now().UTC()
	send("old", now.Add(-4*time.Hour), time.Hour)
	if it := read(); !it.Scan.Stale || it.Scan.IntervalSeconds != 3600 {
		t.Fatalf("a 4 h old scan at a 1 h interval must be stale: %+v", it.Scan)
	}
	send("fresh", now.Add(-time.Minute), time.Hour)
	if it := read(); it.Scan.Stale || it.Scan.Off {
		t.Fatalf("a fresh scan of a connected node must not be stale: %+v", it.Scan)
	}
	e.stopAgent()
	deadline = time.Now().Add(20 * time.Second)
	for e.c.Fleet.Hub().Connected(nodeID) {
		if time.Now().After(deadline) {
			t.Fatal("the agent did not disconnect")
		}
		time.Sleep(50 * time.Millisecond)
	}
	if it := read(); !it.Scan.Stale {
		t.Fatalf("a disconnected node's scan must be stale: %+v", it.Scan)
	}
	// Measurement off on the node: interval 0 reports off, not stale even though the node is disconnected.
	send("off", now, 0)
	if it := read(); !it.Scan.Off || it.Scan.IntervalSeconds != 0 || it.Scan.Stale {
		t.Fatalf("interval 0 must read as off and not stale: %+v", it.Scan)
	}
}
