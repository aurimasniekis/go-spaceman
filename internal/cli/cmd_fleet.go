package cli

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
)

var (
	nodeCols  = []col{c("ID", "id"), c("NAME", "name"), {head: "STATE", fn: nodeState}, c("CONNECTED", "connected"), c("AGENT", "agent_version"), c("LAST SEEN", "last_seen_at")}
	spaceCols = []col{c("ID", "id"), c("SLUG", "slug"), c("NAME", "name"), c("STATE", "state"), c("PAUSE", "pause_mode"), c("NODE", "node_id")}
	runCols   = []col{c("ID", "id"), c("ROLE", "role"), c("KIND", "kind"), c("HARNESS", "harness"), c("OBSERVED", "observed"), c("DESIRED", "desired"), c("STATUS", "status"), c("RESTART NEEDED", "restart_needed"), c("CREATED", "created_at")}
	relocCols = []col{c("ID", "id"), c("MODE", "mode"), c("STATE", "state"), c("FROM", "source_node_id"), c("TO", "destination_node_id"), c("CREATED", "created_at"), c("FINISHED", "finished_at")}
)

// nodeState is a node's STATE cell: effective_state, which shows a drain, or state from a central that has none.
func nodeState(n map[string]any) string {
	if s := cell(n["effective_state"]); s != "" {
		return s
	}
	return cell(n["state"])
}

func (a *App) nodeCmd() *cobra.Command {
	state := func(verb, s, short, confirm string) *cobra.Command {
		return a.cmd(opts{use: verb, short: short, op: "set-node-state", args: []arg{{"node", aNode}},
			static: map[string]any{"state": s}, view: view{first: []string{"connected"}}, confirm: confirm})
	}
	return group("node", "Nodes: list, enroll, edit, set capacity, disable, enable and revoke", []string{"nodes"},
		a.cmd(opts{use: "list", short: "List nodes", op: "list-nodes", alias: []string{"ls"}, view: view{items: "items", cols: nodeCols, empty: "No nodes."}}),
		a.cmd(opts{use: "get", short: "Show a node (ID or name)", op: "get-node", args: []arg{{"node", aNode}}, view: view{first: []string{"id", "name", "effective_state"}}}),
		a.cmd(opts{use: "disk-usage", short: "A node's disk usage: file system, node-level categories and the total per space (latest scan, not live)", op: "get-node-disk-usage",
			args: []arg{{"node", aNode}}}),
		a.cmd(opts{use: "create", short: "Register a node and issue its one-time enrollment token", op: "create-node", bodyArgs: []string{"name"}, idem: true,
			secret: "token",
			long: "Registers a node and prints its enrollment token once (or writes it with --secret-file). Start `spaceman-agent enroll` on " +
				"the node with it before it expires.",
			example: "spaceman node create build-01 --label zone=eu --secret-file ./build-01.enroll",
			form: func(f *form) {
				f.str("description", "description", "description").kv("label", "labels", "label")
			},
			view: view{first: []string{"expires_at", "token"}}}),
		a.cmd(opts{use: "update", short: "Edit a node's name, description and labels (only the flags given change)", op: "update-node", get: "get-node",
			merge: true, args: []arg{{"node", aNode}},
			form: func(f *form) {
				f.str("name", "name", "new name").str("description", "description", "description").kv("label", "labels", "label (replaces all labels)")
			}}),
		a.cmd(opts{use: "enrollment", short: "Issue a new one-time enrollment token for a pending node", op: "reissue-enrollment",
			args: []arg{{"node", aNode}}, secret: "token", view: view{first: []string{"expires_at", "token"}}}),
		a.cmd(opts{use: "set-capacity <node> <capacity>", short: "Override how many worker and diagnostic runs a node takes (1-256)", op: "set-node-capacity",
			get: "get-node", args: []arg{{"node", aNode}}, bodyArgs: []string{"capacity_override"},
			long: "Sets the capacity central admits launches against, in place of the agent's capacity setting. Running runs are not stopped.",
			prepare: func(_ context.Context, _ *cobra.Command, _ *call, body map[string]any) error {
				n, err := strconv.Atoi(fmt.Sprint(body["capacity_override"]))
				if err != nil || n < minNodeCapacity || n > maxNodeCapacity {
					return usageErrorf("capacity must be a whole number from %d to %d", minNodeCapacity, maxNodeCapacity)
				}
				body["capacity_override"] = n
				return nil
			}}),
		a.cmd(opts{use: "clear-capacity", short: "Remove a node's capacity override: the agent's own setting applies again", op: "set-node-capacity",
			get: "get-node", args: []arg{{"node", aNode}}, static: map[string]any{"capacity_override": nil}}),
		a.cmd(opts{use: "slots", short: "A node's worker slots: in use, held, reserved and free, and the spaces that have or wait for them",
			op: "get-node-slots", args: []arg{{"node", aNode}}, view: slotsView()}),
		a.cmd(opts{use: "reserve-slots <node> <space> <slots>", short: "Keep worker slots of a node for a space (0 removes the reservation)",
			op: "set-node-slot-reservation", get: "get-node-slots", args: []arg{{"node", aNode}, {"space", aSpace}}, bodyArgs: []string{"reserved_slots"},
			view: slotsView(),
			long: "Unused reserved slots stay empty for the space, also while it has no work. Running runs are not stopped. The node's reservations\n" +
				"can't be raised above its capacity.",
			prepare: func(_ context.Context, _ *cobra.Command, _ *call, body map[string]any) error {
				n, err := strconv.Atoi(fmt.Sprint(body["reserved_slots"]))
				if err != nil || n < 0 || n > maxNodeCapacity {
					return usageErrorf("slots must be a whole number from 0 to %d", maxNodeCapacity)
				}
				body["reserved_slots"] = n
				return nil
			}}),
		state("disable", "disabled", "Disable a node (no new runs; its lease stays)", ""),
		state("enable", "active", "Enable a disabled node", ""),
		a.cmd(opts{use: "drain", short: "Empty a node: no new runs, and its live runs go on (wait), are parked (park) or are stopped (stop)", op: "drain-node",
			args: []arg{{"node", aNode}},
			long: "Refuses new launches on the node until `node undrain`. wait lets live runs end by themselves. park parks each run at its next idle\n" +
				"point, or interrupts it after 10 minutes, and resumes it when the drain is lifted. stop stops them for good. The node is empty when\n" +
				"`node get` shows live_runs 0.",
			example: "spaceman node drain build-01 --mode park --reason \"new runner image\"",
			form: func(f *form) {
				f.str("mode", "mode", "wait, park or stop (required)").str("reason", "reason", "reason, recorded in the audit log")
			},
			view: view{first: []string{"live_runs"}}}),
		a.cmd(opts{use: "undrain", short: "Lift a node's drain: new runs start again and parked runs resume", op: "lift-node-drain",
			args: []arg{{"node", aNode}}, view: view{first: []string{"live_runs"}}}),
		state("revoke", "revoked", "Revoke a node permanently (its credentials stop working)", "revoke the node permanently"),
	)
}

// The range a node's capacity override takes (the API enforces the same bounds).
const (
	minNodeCapacity = 1
	maxNodeCapacity = 256
)

func spaceArg() []arg { return []arg{{"space", aSpace}} }

func (a *App) spaceCmd() *cobra.Command {
	state := func(verb, s, short, confirm string, mode bool) *cobra.Command {
		o := opts{use: verb, short: short, op: "set-space-state", get: "get-space", args: spaceArg(), static: map[string]any{"state": s}, confirm: confirm}
		if mode {
			o.form = func(f *form) {
				f.str("mode", "mode", "hold (admit no new work, default), interrupt (also stop runs politely) or emergency (kill runs)")
			}
		}
		return a.cmd(o)
	}
	profile := func(f *form) {
		f.str("name", "name", "display name").text("description", "description", "description").text("goals", "goals", "goals").
			text("standing-instructions", "standing_instructions", "standing instructions for the space's agents").
			str("disconnect-policy", "disconnect_policy", "interrupt or kill: what happens to runs when the node disconnects")
	}
	create := a.cmd(opts{use: "create", short: "Create a space pinned to a node", op: "create-space", idem: true, bodyArgs: []string{"slug"},
		example: "spaceman space create payments --name Payments --node build-01 --starter-roles",
		form: func(f *form) {
			profile(f)
			f.str("node", "node_id", "node ID or name the space is pinned to (required)").
				boolean("starter-roles", "starter_roles", "also give the space the starter roles (control, planner, implementor, reviewer, kb, dreamer)")
		},
		prepare: func(ctx context.Context, cmd *cobra.Command, c *call, body map[string]any) error {
			if n, _ := body["node_id"].(string); n != "" {
				id, err := a.resolveNode(ctx, n)
				if err != nil {
					return err
				}
				body["node_id"] = id
			}
			if _, ok := body["name"]; !ok {
				body["name"] = body["slug"]
			}
			return nil
		}})
	return group("space", "Spaces: create, edit, pause, archive, purge, relocate and usage", []string{"spaces"},
		a.cmd(opts{use: "list", short: "List the spaces you can see", op: "list-spaces", alias: []string{"ls"}, view: view{items: "items", cols: spaceCols, empty: "No spaces."}}),
		a.cmd(opts{use: "get", short: "Show a space (ID or slug)", op: "get-space", args: spaceArg()}),
		a.cmd(opts{use: "watchdog", short: "The control watchdog's state for a space: why it holds back, or its reminders and escalation", op: "get-space-watchdog",
			args: spaceArg(), view: view{first: []string{"status", "guard", "nudges", "escalated", "backlog", "next_nudge", "last_nudge", "last_activity", "checked_at"}}}),
		create,
		a.cmd(opts{use: "update", short: "Edit a space's profile (only the flags given change)", op: "update-space", get: "get-space", merge: true,
			args: spaceArg(), form: profile}),
		state("pause", "paused", "Pause a space", "", true),
		state("resume", "active", "Resume a paused space", "", false),
		state("archive", "archived", "Archive a space (needs no active runs)", "", false),
		state("restore", "active", "Restore an archived space", "", false),
		a.cmd(opts{use: "purge", short: "Permanently delete an archived space's records (never upstream repositories)", op: "purge-space",
			args: spaceArg(), confirm: "permanently delete the space's records", done: "Space purged."}),
		a.relocateCmd(),
		group("export", "A space's records and files as one plaintext ZIP archive (space admins only)", nil,
			a.cmd(opts{use: "summary", short: "What an export would hold now: counts, estimated size and the space's export limit", op: "get-space-export",
				scoped: true, view: view{first: []string{"estimated_bytes", "max_bytes", "within_limit", "encrypted", "warning"}}}),
			a.downloadCmd(download{short: "Download the space's export archive (ZIP of JSON Lines and attachment files) to a file",
				route: "/spaces/{space_id}/export", related: []string{"get-space-export"},
				long: "The archive is NOT encrypted: it holds the space's inbox items, tasks, human actions with responses, messages and " +
					"attachments in plain text (no credentials or tokens). The file is created with mode 0600; handle it like the data it holds. " +
					"An export over the space's export_max_bytes limit is refused.",
				example: "spaceman space export download --space payments --out payments-export.zip"}),
		),
	)
}

// slotsView shows a node's counts, then one line per space that has, reserves or waits for slots.
func slotsView() view {
	return view{first: []string{"capacity", "used", "moving", "held", "reserved", "free"}, omit: []string{"spaces"}, after: writeSlotSpaces}
}

func writeSlotSpaces(w io.Writer, obj map[string]any) {
	spaces, _ := obj["spaces"].([]any)
	if len(spaces) == 0 {
		return
	}
	fmt.Fprintln(w, "\nSpaces:")
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "  SPACE\tIN USE\tRESERVED\tPLACE")
	for _, it := range spaces {
		m, _ := it.(map[string]any)
		reserved := cell(m["reserved_slots"])
		if reserved != "0" && m["reservation_counts"] != true {
			reserved += " (does not count)"
		}
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", cell(m["slug"]), cell(m["in_use"]), reserved, slotPlace(m))
	}
	_ = tw.Flush()
}

// slotPlace says where a space stands: a slot held for it, or since when it waits and behind how many spaces.
func slotPlace(m map[string]any) string {
	switch {
	case m["hold_until"] != nil:
		return "slot held until " + cell(m["hold_until"])
	case m["waiting_since"] != nil:
		place := "waiting since " + cell(m["waiting_since"]) + ", " + cell(m["spaces_ahead"]) + " ahead"
		switch m["reserved_for_others"] {
		case "all":
			place += ", all slots reserved for others"
		case "free":
			place += ", free slots reserved for others"
		}
		return place
	}
	return "-"
}

// relocTerminal are the states a relocation stops in (until an operator acts).
var relocTerminal = map[string]bool{"done": true, "checked": true, "failed": true, "cancelled": true, "blocked": true}

func relocView() view {
	return view{first: []string{"mode", "state", "blocked_step", "source_node_id", "destination_node_id", "error"}, after: writeIssues}
}

// exportableCell says whether an export carries an issue; a note blocks nothing.
func exportableCell(issue map[string]any) string {
	if note, _ := issue["note"].(bool); note {
		return "note"
	}
	return cell(issue["exportable"])
}

func writeIssues(w io.Writer, obj map[string]any) {
	issues, _ := obj["issues"].([]any)
	if len(issues) == 0 {
		return
	}
	fmt.Fprintln(w, "\nIssues:")
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "  CODE\tPATH\tEXPORTABLE\tDETAIL")
	for _, it := range issues {
		m, _ := it.(map[string]any)
		fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\n", cell(m["code"]), cell(m["path"]), exportableCell(m), cell(m["detail"]))
	}
	_ = tw.Flush()
	if l, ok := obj["loss"].(map[string]any); ok && cell(l["statement"]) != "" {
		fmt.Fprintf(w, "\nPossible loss: %s\n", cell(l["statement"]))
	}
}

func (a *App) relocateCmd() *cobra.Command {
	var wait bool
	var waitTimeout time.Duration
	waitFlags := func(cmd *cobra.Command) *cobra.Command {
		cmd.Flags().BoolVar(&wait, "wait", false, "poll until the relocation finishes, is blocked or fails")
		cmd.Flags().DurationVar(&waitTimeout, "wait-timeout", 30*time.Minute, "give up waiting after this long")
		return cmd
	}
	wrap := func(cmd *cobra.Command) *cobra.Command {
		inner := cmd.RunE
		cmd.RunE = func(cmd *cobra.Command, args []string) error {
			if !wait {
				return inner(cmd, args)
			}
			// Run the action quietly, then poll and print the final state.
			saved := cmd.OutOrStdout()
			cmd.SetOut(io.Discard)
			err := inner(cmd, args)
			cmd.SetOut(saved)
			if err != nil {
				return err
			}
			return a.waitRelocation(cmd, args[0], waitTimeout)
		}
		return waitFlags(cmd)
	}
	start := func(f *form) {
		f.str("to", "destination_node_id", "destination node ID or name (required)").
			str("dirty-state", "dirty_state", "refuse (default: stop at unpushed, changed or untracked state) or export (carry it through central)").
			boolean("stop-runs", "stop_runs", "pause the space (interrupt) and stop its runs first; otherwise it must already be paused with no active runs").
			str("recovery", "recovery", "what happens to the source folder: retain (default) or delete").
			integer("retain-days", "retain_days", "with retain: days to keep the source folder (0 keeps it until released)")
	}
	resolveTo := func(ctx context.Context, cmd *cobra.Command, c *call, body map[string]any) error {
		to, _ := body["destination_node_id"].(string)
		if to == "" {
			return usageErrorf("--to is required (the destination node)")
		}
		id, err := a.resolveNode(ctx, to)
		if err != nil {
			return err
		}
		body["destination_node_id"] = id
		return nil
	}
	precheck := a.cmd(opts{use: "precheck", short: "Inspect the source for a relocation; nothing changes", op: "start-relocation", args: spaceArg(), idem: true,
		static: map[string]any{"precheck": true}, view: relocView(),
		form: func(f *form) {
			f.str("to", "destination_node_id", "destination node ID or name (required)")
		}, prepare: resolveTo})
	startCmd := a.cmd(opts{use: "start", short: "Relocate a stopped space to another node", op: "start-relocation", args: spaceArg(), idem: true,
		view: relocView(),
		long: "Starts a clean relocation: the source syncs memory and uploads and its repositories are checked; unpushed, changed or untracked " +
			"work is refused unless --dirty-state export. When the source node is offline, disabled or revoked, --source-unavailable " +
			"relocates from central's copies only; it needs --acknowledge-loss and --acknowledgement with your own words (recorded in the " +
			"audit log), and --repo url[@branch][=path] for each repository to clone on the destination.",
		example: "spaceman space relocate start payments --to build-02 --stop-runs --wait\n" +
			"spaceman space relocate start payments --to build-02 --source-unavailable --acknowledge-loss \\\n" +
			"  --acknowledgement \"build-01 died; unpushed work there is lost\" --repo https://git.example.com/pay.git@main",
		form: func(f *form) {
			start(f)
			f.boolean("source-unavailable", "source_unavailable", "relocate from central's copies only, because the source is offline, disabled or revoked").
				boolean("acknowledge-loss", "acknowledge_loss", "with --source-unavailable: acknowledge that local state on the source may be lost").
				str("acknowledgement", "acknowledgement", "with --source-unavailable: your own words, recorded in the audit log").
				list("repo", "repositories", "with --source-unavailable: repository to clone, as url[@branch][=path]")
		},
		prepare: func(ctx context.Context, cmd *cobra.Command, c *call, body map[string]any) error {
			if err := resolveTo(ctx, cmd, c, body); err != nil {
				return err
			}
			if su, _ := body["source_unavailable"].(bool); su {
				ack, _ := body["acknowledge_loss"].(bool)
				text, _ := body["acknowledgement"].(string)
				if !ack || strings.TrimSpace(text) == "" {
					return usageErrorf("--source-unavailable needs --acknowledge-loss and --acknowledgement \"<your own words>\": local state on the source may be lost")
				}
			}
			if repos, ok := body["repositories"].([]any); ok {
				if su, _ := body["source_unavailable"].(bool); !su {
					return usageErrorf("--repo is only for --source-unavailable")
				}
				out := make([]any, 0, len(repos))
				for _, r := range repos {
					s, _ := r.(string)
					if strings.HasPrefix(s, "{") {
						out = append(out, r)
						continue
					}
					out = append(out, parseRepo(s))
				}
				body["repositories"] = out
			}
			return nil
		}})
	retry := a.cmd(opts{use: "retry", short: "Resume a blocked relocation", op: "retry-relocation", args: spaceArg(), view: relocView(),
		long: "Resumes a blocked relocation. The retry names the version of the relocation it answers and is refused when that is out of " +
			"date. Without --version the version read just before is sent, except when the source folder is to be deleted: then " +
			"the retry may confirm what is deleted, so give the version of the block you read (`status` shows both).",
		form: func(f *form) {
			f.str("dirty-state", "dirty_state", "change the policy first: export carries the reported state through central").
				integer("version", "version", "the version of the relocation you read; required when the source folder is to be deleted")
		},
		prepare: func(ctx context.Context, _ *cobra.Command, c *call, body map[string]any) error {
			if _, ok := body["version"]; ok {
				return nil
			}
			res, err := a.do(ctx, call{op: "get-relocation", params: c.params})
			if err != nil {
				return err
			}
			obj, err := res.Object()
			if err != nil {
				return err
			}
			v, ok := obj["version"]
			if !ok {
				return nil
			}
			if rec, _ := obj["recovery"].(map[string]any); rec["mode"] == "delete" && obj["state"] == "blocked" {
				return usageErrorf("this relocation deletes the source folder. It is blocked: %s\nTo answer that, run again with --version %s",
					cell(obj["error"]), numberString(v))
			}
			body["version"] = v
			return nil
		}})
	g := group("relocate", "Move a space to another node: precheck, start, status, retry, cancel, release", []string{"relocation"},
		wrap(precheck), wrap(startCmd),
		a.cmd(opts{use: "status", short: "The relocation in progress, or the latest one", op: "get-relocation", args: spaceArg(), view: relocView()}),
		a.cmd(opts{use: "history", short: "Every relocation of the space, newest first", op: "list-relocations", args: spaceArg(), query: []qflag{limitFlag()},
			view: view{items: "items", cols: relocCols, empty: "No relocations."}}),
		wrap(retry),
		a.cmd(opts{use: "cancel", short: "Cancel a relocation before it finalizes (the space stays on its source, paused)", op: "cancel-relocation",
			args: spaceArg(), view: relocView()}),
		a.cmd(opts{use: "release", short: "Delete the source folder a finished relocation left", op: "release-relocation", args: spaceArg(),
			query: []qflag{qs("relocation", "relocation_id", "the relocation (see history); default: the latest whose source folder is still there")}, view: relocView(), confirm: "delete the retained source folder"}),
		a.cmd(opts{use: "dismiss-newer-work", short: "Dismiss the note that a node has newer work after a restore (no folder is touched)",
			op: "dismiss-newer-work", args: spaceArg(), form: func(f *form) {
				f.list("node-id", "node_ids", "a node from the space's newer_node_ids (repeatable)")
			}}),
	)
	return g
}

// parseRepo reads url[@branch][=path].
func parseRepo(s string) map[string]any {
	m := map[string]any{}
	if i := strings.LastIndex(s, "="); i > 0 {
		m["path"] = s[i+1:]
		s = s[:i]
	}
	if i := strings.LastIndex(s, "@"); i > strings.LastIndex(s, "/") && i > 0 {
		m["branch"] = s[i+1:]
		s = s[:i]
	}
	m["url"] = s
	return m
}

func (a *App) waitRelocation(cmd *cobra.Command, spaceRef string, timeout time.Duration) error {
	ctx := cmd.Context()
	format, err := a.format()
	if err != nil {
		return err
	}
	id, err := a.resolveSpace(ctx, spaceRef)
	if err != nil {
		return err
	}
	interval := a.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		res, err := a.do(ctx, call{op: "get-relocation", params: map[string]string{"space_id": id}})
		if err != nil {
			return err
		}
		obj, err := res.Object()
		if err != nil {
			return err
		}
		st, _ := obj["state"].(string)
		if st != last && format == FormatTable {
			fmt.Fprintf(cmd.ErrOrStderr(), "relocation %s: %s\n", cell(obj["id"]), st)
			last = st
		}
		if relocTerminal[st] {
			if err := render(cmd.OutOrStdout(), format, res.Body, relocView()); err != nil {
				return err
			}
			switch st {
			case "failed", "cancelled":
				return &StateError{Msg: fmt.Sprintf("relocation %s: %s", st, cell(obj["error"]))}
			case "blocked":
				return &StateError{Msg: "relocation blocked at " + cell(obj["blocked_step"]) + "; resolve the issues and run `spaceman space relocate retry`"}
			}
			return nil
		}
		if time.Now().After(deadline) {
			return &StateError{Msg: "still " + st + " after " + timeout.String() + "; check again with `spaceman space relocate status`"}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func (a *App) runCmd() *cobra.Command {
	return group("run", "Runs: list, show, launch, stop, restart, send input; usage, recordings and transcripts (--space)", []string{"runs"},
		a.cmd(opts{use: "list", short: "A space's runs, newest first", op: "list-runs", alias: []string{"ls"}, scoped: true, paged: true,
			query: []qflag{limitFlag(), qs("include", "include", "also return what lists leave out: manifest, prompt (comma-separated)")},
			view:  view{items: "items", cols: runCols, empty: "No runs."}}),
		a.cmd(opts{use: "get", short: "Show a run", op: "get-run", scoped: true, args: pos("run")}),
		a.cmd(opts{use: "dialogs", short: "A run's terminal dialogs, newest first (answered by SpaceMan, or flagged and when cleared)", op: "list-run-dialogs",
			scoped: true, args: pos("run"), query: []qflag{limitFlag()}, view: view{items: "items", empty: "No dialogs."}}),
		a.cmd(opts{use: "launch", short: "Launch a run on the space's node", op: "launch-run", scoped: true, idem: true,
			example: "spaceman run launch --space payments --role worker --prompt-file task.md",
			form: func(f *form) {
				f.str("role", "role", "space role to run (required)").str("kind", "kind", "control, worker, kb, dreamer or diagnostic").
					str("harness", "harness", "claude-code or codex (default: the role's)").str("model", "model", "model override").
					text("prompt", "prompt", "first prompt").str("account", "account_ref", "account ID to use").
					str("workspace", "workspace", "workspace path inside the space").str("instance", "instance_id", "instance ID").
					str("session", "session_id", "native session to resume").kv("setting", "settings", "harness setting").
					str("worktree-repo", "worktree.repo", "repository of a dedicated worktree").str("worktree-branch", "worktree.branch", "worktree branch").
					str("worktree-base", "worktree.base", "worktree base ref")
			}}),
		a.cmd(opts{use: "stop", short: "Stop a run", op: "stop-run", scoped: true, args: pos("run"),
			form: func(f *form) {
				f.str("mode", "mode", "interrupt (default) or kill").str("reason", "reason", "reason, recorded with the run")
			}}),
		a.cmd(opts{use: "restart", short: "Restart a run: stop it at its next idle point (or now) and resume it as a new run with its session, worktree and task",
			op: "restart-run", scoped: true, args: pos("run"),
			example: "spaceman run restart --space payments run_01... --reason \"pick up the new harness version\"",
			form: func(f *form) {
				f.str("when", "when", "idle (default: at the next idle point, interrupted after 10 minutes) or now").
					str("reason", "reason", "reason, recorded in the audit log")
			}}),
		a.cmd(opts{use: "cancel-restart", short: "Call off a run's restart that still waits for its idle point (refused once the run is restarting)",
			op: "cancel-run-restart", scoped: true, args: pos("run"), done: "Restart cancelled."}),
	)
}
