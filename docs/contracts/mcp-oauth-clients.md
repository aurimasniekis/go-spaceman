# Contract: OAuth clients of the MCP endpoint

What SpaceMan relies on about the clients that may connect with OAuth by default (ADR-0135, SM-MCP-011).

**How this was established:** each document was fetched on **2027-01-02** with the same library and network policy central uses
(Go's default `User-Agent`, no redirects, 32 KiB) and accepted by it. All four answered 200 with JSON. **No client has
connected to SpaceMan yet**: that the publishers use these documents for an MCP server is read, not observed.

| Client | Client ID (the document's address) | Redirect addresses | `token_endpoint_auth_method` |
|---|---|---|---|
| ChatGPT | https://chatgpt.com/oauth/client.json | `https://chatgpt.com/connector_platform_oauth_redirect` | `private_key_jwt`; `token_endpoint_auth_methods_supported` also lists `none` |
| Claude | https://claude.ai/oauth/mcp-oauth-client-metadata | `https://claude.ai/api/mcp/auth_callback` | `none` |
| Claude Code | https://claude.ai/oauth/claude-code-client-metadata | `http://localhost/callback`, `http://127.0.0.1/callback` | `none` |
| Visual Studio Code | https://vscode.dev/oauth/client-metadata.json | `http://127.0.0.1:33418/`, `https://vscode.dev/redirect` | `none` |

- SpaceMan's metadata offers `none` only, so ChatGPT is expected to connect as a public client. The library accepts a document
  that prefers `private_key_jwt` when it lists `none` too.
- Claude Code listens on a port of its choice: the port of a loopback redirect address is not compared. Its document needs
  `localhost` to be allowed as a loopback name.
- All four list `authorization_code` and `refresh_token`.

**When a document can't be fetched or changes,** enter the client by hand in `mcp.oauth.clients` with the redirect address above and
an ID of your choice, and type that ID into the client, without a secret, where it lets you (ChatGPT and Claude offer a field
for a client ID in the settings of a custom connector; not checked against SpaceMan). The ID can't be the document's address.
