# docver

Lifecycle and external IDs for design doc sets kept in [Forgejo](https://forgejo.org).
Every project or fix gets its own repository in one Forgejo org (`design`). docver
creates sets from templates and links them to design and dev log numbers. It tracks
changes, review rounds and lifecycle tags from Forgejo's webhooks, and serves this
through a JSON API (for a web app) and an MCP server (for assistants).

Git is the source of truth for the documents. Postgres keeps only what Git has no
place for: external IDs, change state, rounds, acceptance and the event log. All of
it can be rebuilt from Forgejo with `docver resync`.

## What it does (v0.1)

- At start: applies its schema migrations. Creates the org and its `writers` team if
  they are missing. (Re)creates the org webhook with a fresh secret, kept in memory only.
- **Create a set** (`POST /v1/sets`, MCP `create_doc_set`), which takes a kind
  (`project` or `fix`), a slug and design/dev log numbers. It makes a private
  repository whose `main` has only a README and is protected: only the bot merges, and
  `review/*`, `accepted/*`, `pqa/*`, `final/*` are protected tags. The templates
  are committed to `feature/initial` as the signed-in person, and the PR "Initial
  draft" is opened as change 1.
- **Lookup** by number (`GET /v1/lookup?design=…|devlog=…`). One number may point to
  several sets, and a set may carry several numbers. Nothing is created
  automatically.
- **Sync** from webhooks: PR state becomes change state, and tags become rounds and
  the stage (`drafting → baseline → pqa → final`). A full resync runs at start and
  every 30 minutes.
- **Read**: sets, timeline, branches, tree, files, history, compare (unified diff),
  changes.
- **MCP tools**: `find_doc_sets`, `get_doc_set`, `list_docs`, `read_doc`, `compare`,
  `get_change`, `list_changes`, `query` (read-only SQL as `docs_read`),
  `create_doc_set`, `link_id`. There are no approve, accept or stage tools: those
  stay with people in the web app.

## Access

Bearer tokens from an OIDC issuer (Rauthy). The group claim decides access:

| group         | may                                         |
|---------------|---------------------------------------------|
| `docs`        | read                                        |
| `docs-write`  | create sets, link IDs, write                |
| `docs-accept` | accept, and change a set's policy           |

MCP tokens must carry `PUBLIC_URL` in `aud`, and API tokens must carry `API_AUDIENCE`.
Writes act in Forgejo as the person: the account is matched by email, used through
the bot's Sudo header, and added to `writers`. Someone without a Forgejo account gets
409 `forgejo-account` until they sign in to Forgejo once. MCP writes add a
`Via: mcp (<client>)` trailer to their commits.

## Configuration (environment)

| variable | default |
|---|---|
| `LISTEN` | `127.0.0.1:8106` (API + MCP) |
| `HOOK_LISTEN` / `HOOK_URL` | `127.0.0.1:8107` / `http://127.0.0.1:8107/hook` |
| `DATABASE_URL` (+ `PGPASSWORD`) | required |
| `PUBLIC_URL` | `https://api.bjerre.io/mcp/docs` |
| `API_PREFIX` / `API_AUDIENCE` | `/docver/api` / `docver-web` |
| `ISSUER`, `JWKS_URL` | required |
| `READ_GROUPS`, `WRITE_GROUPS`, `ACCEPT_GROUPS` | `docs`, `docs-write`, `docs-accept` |
| `FORGEJO_URL` / `FORGEJO_PUBLIC_URL` | `http://127.0.0.1:3010` / `https://git.bjerre.io` |
| `FORGEJO_TOKEN_FILE` | `$CREDENTIALS_DIRECTORY/forgejo-token` |
| `FORGEJO_ORG` / `FORGEJO_BOT` | `design` / `docver` |

The bot must be a Forgejo admin. Its token needs the scopes
`write:admin,write:organization,write:repository,write:user`. The database role needs
a `docs_read` role (no login) that it is a member of, for the `query` tool.

Commands: `docver` (serve), `docver resync [set]`, `docver version`.

## Development

```
go vet ./... && go test ./...
```

The tests start a throwaway Postgres (`initdb` and `postgres` in `PATH`) and a
throwaway Forgejo (`forgejo` in `PATH`, SQLite). They run the real webhooks, branch
and tag protections, and Sudo writes.

Releases: a tag `v*` builds a static linux/amd64 binary and attaches
`docver-<v>-linux-amd64.tar.gz` and its `.sha256` to the GitHub release.
