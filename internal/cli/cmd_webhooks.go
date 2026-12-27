package cli

import (
	"context"

	"github.com/spf13/cobra"
)

var (
	webhookCols         = []col{c("ID", "id"), c("NAME", "name"), c("SPACE", "space_id"), c("MODE", "auth_mode"), c("ENABLED", "enabled"), c("LAST EVENT", "last_event_at")}
	webhookSpaceCols    = []col{c("ID", "id"), c("NAME", "name"), c("KEY", "source_key"), c("OWNED", "owned"), c("ENABLED", "enabled"), c("LAST EVENT", "last_event_at")}
	webhookDeliveryCols = []col{c("RECEIVED", "received_at"), c("EVENT", "event"), c("ACTION", "action"), c("PROJECT", "project"), c("WAITING", "waiting"), c("DONE", "done"), c("EXPIRED", "expired")}
	webhookRequestCols  = []col{c("RESULT", "result"), c("COUNT", "count"), c("LAST", "last")}
	webhookGrantCols    = []col{c("ID", "id"), c("SPACE", "space_id"), c("PATH", "path"), c("PROJECT ID", "project_id"), c("BY", "created_by")}
)

const signingTokenHelp = "a signing token GitLab generated (signing mode only; without it SpaceMan generates the secret)"

// noSecretFile refuses --secret-file with a given token, which the answer does not repeat: the change would be made and
// the command would then fail for the missing secret.
func noSecretFile(cmd *cobra.Command, body map[string]any) error {
	if _, given := body["signing_token"]; given && cmd.Flags().Changed("secret-file") {
		return usageErrorf("--secret-file is for a secret SpaceMan generates; a given signing token is not returned")
	}
	return nil
}

func (a *App) webhookCmd() *cobra.Command {
	fields := func(f *form) {
		f.str("name", "name", "name (lowercase letters, digits and dashes)").str("gitlab-url", "gitlab_url", "the GitLab's address").
			list("allowed-project", "allowed_projects", "project (group/project) or group (group/) the source accepts; \"\" clears the list").
			list("allowed-address", "allowed_addresses", "IP address or CIDR range requests may come from (advised, above all for a GitLab with several outgoing addresses); \"\" clears the list")
	}
	source := []arg{{name: "source"}}
	enable := func(use, short string, on bool) *cobra.Command {
		return a.cmd(opts{use: use, short: short, op: "update-webhook-source", get: "get-webhook-source", merge: true, args: source,
			static: map[string]any{"enabled": on}})
	}
	grants := group("grant", "Which spaces receive which projects of an installation source (installation administrators)", []string{"grants"},
		a.cmd(opts{use: "list", short: "A source's grants", op: "list-webhook-grants", alias: []string{"ls"}, args: source,
			view: view{items: "items", cols: webhookGrantCols, empty: "No grants."}}),
		a.cmd(opts{use: "add", short: "Grant the space (--space) a project or group of a source", op: "add-webhook-grant", scoped: true, args: source,
			example: "spaceman event webhook grant add ecn_01... --space payments --path acme/payments/",
			form: func(f *form) {
				f.str("path", "path", "a project (group/project) or a group with its subgroups (group/) (required)").
					integer("project-id", "project_id", "pin a project's grant to GitLab's project ID")
			},
			prepare: func(_ context.Context, _ *cobra.Command, c *call, body map[string]any) error {
				body["space_id"] = c.params["space_id"]
				delete(c.params, "space_id")
				return nil
			}}),
		a.cmd(opts{use: "remove", short: "Revoke a grant (it applies to events already waiting)", op: "delete-webhook-grant",
			args: pos("source", "grant"), done: "Grant revoked."}),
	)
	space := group("space", "What a space (--space) may see of webhook sources", nil,
		a.cmd(opts{use: "list", short: "The space's own sources and those it has a grant on", op: "list-space-webhook-sources", alias: []string{"ls"},
			scoped: true, view: view{items: "items", cols: webhookSpaceCols, empty: "No webhook sources."}}),
		a.cmd(opts{use: "get", short: "Show a source the space may use", op: "get-space-webhook-source", scoped: true, args: source}),
		a.cmd(opts{use: "deliveries", short: "Recent events of the space's own source", op: "list-space-webhook-deliveries", scoped: true,
			args: source, query: []qflag{limitFlag()}, view: view{items: "items", cols: webhookDeliveryCols, empty: "No events."}}),
	)
	return group("webhook", "GitLab webhook sources (managed by installation administrators)", []string{"webhooks"},
		a.cmd(opts{use: "list", short: "Every webhook source", op: "list-webhook-sources", alias: []string{"ls"},
			view: view{items: "items", cols: webhookCols, empty: "No webhook sources."}}),
		a.cmd(opts{use: "get", short: "Show a source, with its hook ID (never its secret)", op: "get-webhook-source", args: source}),
		a.cmd(opts{use: "create", short: "Add a source; a generated secret is shown once", op: "create-webhook-source", secret: "secret",
			example: "spaceman event webhook create --name acme --gitlab-url https://gitlab.example.com \\\n" +
				"  --allowed-address 203.0.113.0/24 --secret-file acme.token",
			form: func(f *form) {
				fields(f)
				f.str("owner-space", "space_id", "the space that owns the source (default: the installation, which reaches spaces through grants)").
					str("auth-mode", "auth_mode", "signing (default) or secret_token (GitLab before 19.0; no replay protection)").
					boolean("enabled", "enabled", "enabled (default true)").secret("signing-token", "signing_token", signingTokenHelp)
			},
			prepare: func(ctx context.Context, cmd *cobra.Command, _ *call, body map[string]any) error {
				if ref, _ := body["space_id"].(string); ref != "" {
					id, err := a.resolveSpace(ctx, ref)
					if err != nil {
						return err
					}
					body["space_id"] = id
				}
				return noSecretFile(cmd, body)
			}}),
		a.cmd(opts{use: "update", short: "Edit a source (only the flags given change)", op: "update-webhook-source", get: "get-webhook-source",
			merge: true, args: source, form: func(f *form) { fields(f); f.boolean("enabled", "enabled", "enabled") }}),
		enable("enable", "Accept the source's events", true),
		enable("disable", "Stop accepting the source's events", false),
		a.cmd(opts{use: "delete", short: "Delete a source no subscription uses, with its grants and stored events", op: "delete-webhook-source",
			get: "get-webhook-source", args: source, confirm: "delete the webhook source", done: "Webhook source deleted."}),
		a.cmd(opts{use: "rotate", short: "Replace a source's secret; the old one stays valid for the overlap", op: "rotate-webhook-secret",
			get: "get-webhook-source", args: source, secret: "secret",
			form: func(f *form) {
				f.secret("signing-token", "signing_token", signingTokenHelp).
					integer("overlap-seconds", "overlap_seconds", "how long the old secret stays valid (default 86400; 0 drops it at once)")
			},
			prepare: func(_ context.Context, cmd *cobra.Command, _ *call, body map[string]any) error {
				return noSecretFile(cmd, body)
			}}),
		a.cmd(opts{use: "auth-mode", short: "Move a source to the other authentication mode; the old secret ends at once", op: "change-webhook-auth-mode",
			get: "get-webhook-source", args: source, secret: "secret",
			form: func(f *form) {
				f.str("auth-mode", "auth_mode", "signing or secret_token (required)").secret("signing-token", "signing_token", signingTokenHelp)
			},
			prepare: func(_ context.Context, cmd *cobra.Command, _ *call, body map[string]any) error {
				return noSecretFile(cmd, body)
			}}),
		a.cmd(opts{use: "drop-previous-secret", short: "End a rotation's overlap at once", op: "drop-previous-webhook-secret",
			get: "get-webhook-source", args: source}),
		a.cmd(opts{use: "deliveries", short: "A source's recent events, without content", op: "list-webhook-deliveries", args: source,
			query: []qflag{{flag: "unmatched", param: "unmatched", usage: "only events no grant covered", kind: kBool}, limitFlag()},
			view:  view{items: "items", cols: webhookDeliveryCols, empty: "No events."}}),
		a.cmd(opts{use: "requests", short: "What became of the requests to a source since central started", op: "get-webhook-source-requests",
			args: source, view: view{items: "items", cols: webhookRequestCols, empty: "No requests."}}),
		grants, space,
	)
}
