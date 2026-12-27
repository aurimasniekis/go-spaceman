package cli

import (
	"context"

	"github.com/spf13/cobra"
)

var inquiryCols = []col{c("ID", "id"), c("STATE", "state"), c("LEVEL", "effective_level"), c("CREATED", "created_at"), c("FINISHED", "finished_at"), c("REFERENCE", "correlation_id")}

func (a *App) inquiryCmd() *cobra.Command {
	inquiry := pos("inquiry")
	settings := group("settings", "What a space's inquiries may do (installation administrators)", nil,
		a.cmd(opts{use: "get", short: "Show a space's inquiry settings", op: "get-inquiry-settings", scoped: true}),
		a.cmd(opts{use: "set", short: "Edit a space's inquiry settings, or turn inquiries on or off (only the flags given change)", op: "update-inquiry-settings",
			get: "get-inquiry-settings", merge: true, scoped: true,
			long: "Turned on, answers leave the installation, by default without a person looking at them. The scan that holds suspicious ones stops " +
				"accidents, not someone who tries. Turning on needs a confirmed account, a model and a daily token allowance. The other limits " +
				"are changed with --file.",
			example: "spaceman inquiry settings set --space payments --max-level documentation --model claude-sonnet-5-6 \\\n" +
				"  --daily-tokens 500000 --repositories-file repositories.yaml --enabled",
			form: func(f *form) {
				f.boolean("enabled", "enabled", "turn inquiries on; --enabled=false turns them off and ends the unfinished ones").
					str("max-level", "max_level", "highest disclosure level: project_summary, documentation or technical_read_only").
					str("review-mode", "review_mode", "held (a person reviews the answers the scan holds) or every").
					str("model", "model", "Claude model").integer("daily-tokens", "limits.daily_tokens", "tokens the space's inquiries may use in 24 hours").
					doc("repositories", "repositories", "file with the list of repositories: repository_id, branch, public_label, summary_paths").
					list("denied-path", "denied_paths", "path inquiries may not read").list("public-name", "public_names", "real name that doesn't hold an answer").
					list("link-host", "link_hosts", "host name an answer may link to").text("extra-text", "extra_text", "what the model is told about the project")
			}}),
	)
	account := group("account", "The Claude account of a space's inquiries (installation administrators)", nil,
		a.cmd(opts{use: "get", short: "Show the confirmed account and whether inquiries can run on it", op: "get-inquiry-account", scoped: true}),
		a.cmd(opts{use: "confirm", short: "Choose the account and confirm that the check with it has passed", op: "confirm-inquiry-account", scoped: true,
			static: map[string]any{"checked": true}, confirm: "confirm that the check with the real account has passed",
			long: "Run the check of the contract first (docs/contracts/harnesses.md, Locked inquiry launch), with this account, on the space's node, " +
				"with the version of Claude Code that `spaceman inquiry account get` shows.",
			form: func(f *form) {
				f.str("account", "account_id", "account ID (a setup token, claude_oauth_token)").str("node", "node_id", "ID of the node the check was made on").
					str("claude-version", "harness_version", "version of Claude Code the check was made with").
					boolean("shared", "shared", "accept that the account also serves normal work, whose usage limit inquiries can use up")
			},
			prepare: func(_ context.Context, _ *cobra.Command, _ *call, body map[string]any) error {
				if _, ok := body["shared"]; !ok {
					body["shared"] = false
				}
				return nil
			}}),
		a.cmd(opts{use: "unblock", short: "Let a blocked account serve inquiries again", op: "unblock-inquiry-account", args: pos("account"),
			confirm: "let the account serve inquiries again", done: "The account can serve inquiries."}),
	)
	return group("inquiry", "Read-only inquiries: ask a space about its project (--space)", []string{"inquiries"},
		a.cmd(opts{use: "ask", short: "Ask a question", op: "create-inquiry", scoped: true, idem: true,
			long: "Prints the inquiry at once. Read it with `spaceman inquiry get` until it has ended. A token with only inquiry:ask and " +
				"inquiry:read_own needs the space's ID for --space, not its slug: it can't list spaces.",
			example: "spaceman inquiry ask --space payments --level documentation --question \"How are refunds retried?\"",
			form: func(f *form) {
				f.text("question", "question", "question (required)").text("context", "context", "what helps to understand it").
					str("level", "level", "project_summary, documentation or technical_read_only (required)").str("correlation-id", "correlation_id", "your own reference")
			}}),
		a.cmd(opts{use: "get", short: "Show an inquiry, with its answer once that is released", op: "get-inquiry", scoped: true, args: inquiry}),
		a.cmd(opts{use: "list", short: "The space's inquiries, newest first, without answers", op: "list-inquiries", alias: []string{"ls"}, scoped: true, paged: true,
			query: []qflag{qs("state", "state", "only inquiries in this state"), limitFlag()}, view: view{items: "items", cols: inquiryCols, empty: "No inquiries."}}),
		a.cmd(opts{use: "cancel", short: "Cancel an inquiry this token asked", op: "cancel-inquiry", scoped: true, args: inquiry}),
		settings, account,
	)
}
