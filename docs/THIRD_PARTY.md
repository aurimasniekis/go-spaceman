# Third-party components and attribution

Release builds generate the dependency list as SPDX SBOMs (`scripts/release-build.sh` with syft installed; `make release-snapshot`). This file records components whose licence or
attribution needs specific mention.

| Component | Use | Licence | Notes |
|---|---|---|---|
| herdr-core (`hc`) | Runner, invoked as an external binary | Apache-2.0 | Not vendored. Version recorded in node capability inventory. |
| go-pulse | Event bus client | Apache-2.0 | Go module dependency. |
| go-pulse-github | Event contract reference for seed templates | MIT | Contract facts only; fixtures used in tests are cited by path and revision. |
| Night Owl colour theme (Sarah Drasner) | UI and site palette inspiration | MIT | Palette values adapted; attribution kept here. |
| ghostty-web 0.4.0 | Browser terminal for live and replayed runs | MIT | npm dependency. It inlines Ghostty's VT parser as WebAssembly (ADR-0020). |
| uqr 0.1.3 | TOTP enrollment QR codes, rendered locally | MIT | npm dependency. |
| Pulse web UI (go-pulse) | `web/src/api/session.ts`, `components/QRCode.tsx`, `e2e/totp.ts`, `postcss.config.cjs`, `tsconfig.json`, the app shell layout | Apache-2.0 | Same author. Adapted, not vendored. |
| go-pulse v0.1.7 SDK (`pkg/pulse`) | Event consumption (durable subscriptions) and publication of SpaceMan's own events (`internal/outbox`) | Apache-2.0 | Go module dependency, pinned at the inspected commit `c151ac1`. |
| go-pulse-github v0.1.0 fixture | `internal/events/template/testdata/pulse-github-issues-opened.json` wraps `testdata/webhooks/issues_opened.json` | MIT | Derivation documented in that folder's README. |
| nats-server v2.15.1, nats.go, nats jwt, nkeys | In-process NATS server for tests (`internal/events/pulsetest`), NATS client | Apache-2.0 | The server is linked only into test binaries and the `devpulse` development tool, never into `spaceman` or `spaceman-agent`. |
| MCP Go SDK v1.8.0 (`github.com/modelcontextprotocol/go-sdk`) | The agent's stdio MCP server (`spaceman-agent mcp-bridge`) | Apache-2.0 and MIT (licence transition stated in its LICENSE) | Go module dependency. |
| jsonschema-go v0.4.3 (`github.com/google/jsonschema-go`) | JSON Schemas of agent tool inputs | MIT | Go module dependency. |
| go-x OAuth v0.7.2 (`github.com/aurimasniekis/go-x/auth/oauth`, with `netpolicy`, `auth/token`, `ratelimit` and `ulid`) | OAuth 2.1 authorization server of the MCP endpoint (`internal/mcpoauth`, ADR-0135) | MIT | Same author. Go module dependency; its store, hashing key and audit log are SpaceMan's. |
| @axe-core/playwright 4.14.0 | Accessibility audits of the UI and the site (tests only) | MPL-2.0 | npm dev dependency; not shipped. |
| VitePress 1.6.4 `VPNavBarSearchButton.vue` | `site/.vitepress/theme/components/VPNavBarSearchButton.vue` (shortcut hints hidden from assistive technology) | MIT | Adapted copy; styles unchanged. |
| go-hallpass HallPass skill (`integrations/skills/hallpass` at `79a3c09`) | `internal/skills/seed/hallpass`, the built-in `hallpass` skill | Apache-2.0 | Same author. Copied unchanged; refreshed only by hand. |
| santhosh-tekuri/jsonschema v6.0.3 | Event template input schemas (JSON Schema 2020-12) | Apache-2.0 | External references are disabled. |
| go-oidc v3.21.0 (`github.com/coreos/go-oidc/v3`) | OIDC discovery and ID-token verification (`internal/oidc`) | Apache-2.0 | Go module dependency (the version Hallpass uses). |
| go-jose v4.1.6 (`github.com/go-jose/go-jose/v4`) | JWKS parsing and JWS signature checks for ID tokens; signing in the test IdP | Apache-2.0 | Go module dependency. |
| golang.org/x/oauth2 v0.37.0 | Authorization Code flow with PKCE (S256) | BSD-3-Clause | Go module dependency (previously indirect). |
| golang.org/x/net v0.61.0 (`publicsuffix`) | Registrable-domain check of a provider's endpoints | BSD-3-Clause | Go module dependency; embeds a snapshot of Mozilla's Public Suffix List (MPL-2.0 data). |
| go-hallpass OIDC (`internal/oidc` and `internal/oidc/oidctest` at `bdd8329`) | `internal/oidc` (provider, flow, admin, remote, test IdP, tests) | Apache-2.0 | Same author. Adapted (users, grants), not vendored (ADR-0029). |
| go-hallpass event outbox (`internal/events/{events,relay}.go`, migration `0030_event_outbox`, `queries/events.sql`, and the wake pattern of `internal/outbox` at `bdd8329`) | `internal/outbox`, migration `0022_outbox`, `queries/outbox.sql` | Apache-2.0 | Same author. Adapted (catalog payloads, correlation/causation/origin headers, kick plus retry timer instead of a poll ticker, status and lag), not vendored (ADR-0030). |
| go-hallpass backups and S3 client (`internal/backup` — backup, files, sealed, verify, restore, remote — and `internal/s3client` with `s3test` at `bdd8329`) | `internal/backup` (snapshot source, file helpers, the `SMBAK1` sealed format derived from `HPBAK1`, verification, staged restore, remote layout), `internal/s3client`, `internal/s3client/s3test` | Apache-2.0 | Same author. Backup content, sealing of every file, restore rules and targets adapted; the S3 client is copied with names changed (ADR-0031). |
| go-hallpass packaging (`Dockerfile`, `.dockerignore`, `deploy/systemd/hallpass.service`, `deploy/compose.yaml`, `deploy/examples/*`, `scripts/release-build.sh`, `scripts/container-smoke.sh`, `.github/workflows/release.yaml` at `bdd8329`) | `Dockerfile`, `Dockerfile.agent`, `.dockerignore`, `deploy/`, `scripts/release-build.sh`, `scripts/container-smoke.sh`, `.github/workflows/release.yaml` | Apache-2.0 | Same author. Adapted: Debian base with git instead of distroless, agent image and unit, no image publication (ADR-0034). |
| Debian 13 (trixie) slim base image and the packages `git`, `openssh-client` (agent image), `ca-certificates`, `tini` | Runtime of the `spaceman` and `spaceman-agent` container images (not of the release archives) | Debian packages under their own licences | Pulled at image build time, not vendored. Each package's licence is in `/usr/share/doc/<package>/copyright` inside the image. |
| robfig/cron v3.0.1 (`github.com/robfig/cron/v3`) | Cron expression parser of space schedules (`internal/schedule`); only the parser is used | MIT | Go module dependency (ADR-0036). |
| goldmark v1.8.7 (`github.com/yuin/goldmark`) | Markdown parser of the Telegram renderer (`internal/telegram/render`, ADR-0083): CommonMark plus the GFM and footnote extensions | MIT | Go module dependency; no dependencies of its own. Parsed into SpaceMan's own AST; no goldmark HTML output is used. |
| @tanstack/highlight 1.2.12 | Syntax highlighting of fenced code in rendered Markdown (`web/src/lib/highlight.ts`), loaded lazily | MIT | npm dependency (ADR-0082). |
| mermaid 11.17.2 | Diagrams from Mermaid fences in rendered Markdown (`web/src/lib/mermaid.ts`), loaded lazily, strict mode | MIT | npm dependency, the docs site's version (ADR-0082). |
| marked-footnote 1.4.0 | GFM footnotes in rendered Markdown | MIT | npm dependency (ADR-0082). |
