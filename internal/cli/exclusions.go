package cli

import "sort"

// Excluded are the API operations without a command, with the reason (ADR-0040). Every other operation of the
// build's OpenAPI document must be reachable from a command; TestEveryOperationHasACommand fails otherwise, so a new
// operation needs a command or an entry here.
var Excluded = map[string]string{ //nolint:gosec // G101 false positive: operation IDs and reasons, not credentials
	"login":                     "interactive sign-in: it creates a browser session (cookie and CSRF token); the CLI authenticates with an API token",
	"logout":                    "ends the browser session it is called from; an API token has none (revoke tokens with `spaceman token revoke`)",
	"verify-mfa":                "second step of an interactive sign-in, on the session that login created",
	"reauth-password":           "step-up of a browser session; API tokens are not subject to re-authentication",
	"reauth-totp":               "step-up of an SSO browser session; API tokens are not subject to re-authentication",
	"recovery-login":            "break-glass sign-in that creates a browser session; the recovery token is used on the sign-in page",
	"start-oidc":                "browser redirect to the identity provider (sign-in, step-up, link or test login)",
	"oidc-callback":             "the identity provider's browser redirect back to central",
	"create-telegram-link-code": "Telegram linking (ADR-0083): only the browser session that created the code may use it, and API tokens are refused",
	"get-telegram-link-code":    "Telegram linking (ADR-0083): only the browser session that created the code may use it, and API tokens are refused",
	"cancel-telegram-link-code": "Telegram linking (ADR-0083): only the browser session that created the code may use it, and API tokens are refused",
	"list-my-telegram-links":    "Telegram linking (ADR-0083): a person's own browser session on the Account page",
	"delete-my-telegram-link":   "Telegram linking (ADR-0083): a person's own browser session on the Account page",
	"reconfirm-telegram-link":   "Telegram linking (ADR-0083): a person's own browser session on the Account page",
	"confirm-telegram-link":     "Telegram linking (ADR-0083): only the browser session that created the code may use it, and API tokens are refused",
	"reset-password": "public and token-less: central accepts an anonymous state-changing request only from its own web origin " +
		"(cross-site protection), so the user redeems the reset token on the sign-in page; `spaceman user reset-token` issues it",
	"create-telegram-session": "the Telegram Mini App's session exchange: served only on the Mini App host, from the Mini App's origin, " +
		"with initData Telegram signs for the app (ADR-0083)",
	"get-telegram-me":             "the Telegram Mini App's own identity (the get-me document): served only on the Mini App host, to a Mini App session (ADR-0083)",
	"get-telegram-space-features": "tells the Telegram Mini App whether to show a space's watch-only terminal: served only on the Mini App host, to a Mini App session (ADR-0083)",
	"create-telegram-download-link": "mints a signed, single-purpose download link for the Telegram Mini App: served only on the Mini App host, " +
		"to a Mini App session (ADR-0083)",
	"create-attachment-upload": "a one-time upload URL for a client that can't send the file itself, such as an MCP client (ADR-0134); " +
		"`spaceman attachment upload` sends it",
	"get-inquiry-review":        "the review of an inquiry's answer (ADR-0130): only a person signed in to the web UI may see it, and API tokens are refused",
	"decide-inquiry-review":     "the review of an inquiry's answer (ADR-0130): only a person signed in to the web UI may decide it, and API tokens are refused",
	"open-mcp-authorization":    "the consent page of an MCP client (ADR-0135): only a person signed in to the web UI may use it, and API tokens are refused",
	"approve-mcp-authorization": "the consent page of an MCP client (ADR-0135): only a person signed in to the web UI may use it, and API tokens are refused",
	"deny-mcp-authorization":    "the consent page of an MCP client (ADR-0135): only a person signed in to the web UI may use it, and API tokens are refused",
	"list-my-mcp-connections":   "a person's connected MCP clients (ADR-0135), shown where they are connected, in the web UI; an administrator sees all with `spaceman token list --all-users`",
	"end-my-mcp-connection":     "ends a connection from the web UI (ADR-0135); `spaceman token revoke` with the connection's ID does the same",
	"get-my-telegram-link-prefs": "a Telegram link's own notification preferences: served only on the Mini App host, to that link's " +
		"Mini App session (ADR-0083 amendment TG-10-4)",
	"set-my-telegram-link-prefs": "a Telegram link's own notification preferences: served only on the Mini App host, to that link's " +
		"Mini App session (ADR-0083 amendment TG-10-4)",
}

// ExcludedIDs returns the excluded operation IDs, sorted.
func ExcludedIDs() []string {
	out := make([]string, 0, len(Excluded))
	for id := range Excluded {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
