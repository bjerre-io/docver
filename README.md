# docver

Lifecycle and external IDs for design doc sets kept in [Forgejo](https://forgejo.org).
Every project or fix gets its own repository in one Forgejo org (`design`). docver
creates sets from templates and links them to design and dev log numbers. It tracks
changes, review rounds and lifecycle tags from Forgejo's webhooks, and serves this
through a JSON API (for a web app) and an MCP server (for assistants).

Git is the source of truth for the documents. Postgres keeps only what Git has no
place for: external IDs, change state, rounds, acceptance and the event log. All of
it can be rebuilt from Forgejo with `docver resync`.

## What it does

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
- **Branches and commits**: `POST /v1/sets/{set}/branches` starts `feature/<slug>` or
  `fix/<slug>` and opens a draft change. `POST …/commits` makes one multi-file commit.
  Its `base_commit` is the head the writer started from: the commit goes through if
  none of the touched files changed since, and is a 409 naming the head and paths
  otherwise. `main` is refused. `POST …/branches/{branch}/update` brings `main` in.
- **Changes**: `POST …/changes` opens one for an existing branch. Under
  `…/changes/{n}`: `rounds` tags `review/N.k` at the head (new commits needed),
  `comments` adds a line comment, `reviews` records approve, request_changes or
  comment, and `abandon` closes the PR with a reason (the branch stays).
- **Drafts** (persistent edits, per person, never on `main`):
  - `GET …/drafts?branch=` lists my drafts, each with a status: clean, conflict,
    unchanged or branch-gone. It also shows who else is editing the branch.
  - `GET|PUT|DELETE …/drafts/file?branch=&path=` reads, saves or discards one draft.
    A save takes `{content, base_commit, base_blob_sha}` plus `If-Match: <version>`;
    a newer save from another tab makes it a 412.
  - `POST …/drafts/commit` commits my drafts as one commit. Drafts of files the branch
    didn't change are rebased silently; a file changed since the draft started is a
    409 until the draft is saved again on the new version.

  Autosave commits drafts idle for 10 minutes as their owner ("Autosave: …").
  Submitting a round commits the submitter's drafts first. A change lists other
  people's unsaved drafts (`unsaved_drafts`, a warning only). MCP `read_doc` takes
  `include_my_draft`.
- **Images**: `POST /v1/assets` takes the image as the body (PNG, JPEG, WebP, GIF or SVG,
  up to 10 MB; `?alt=` for the Markdown line). It:
  - checks the type by its bytes;
  - removes EXIF, XMP and IPTC from JPEGs (GPS; the orientation goes too, so rotate
    photos first);
  - reads width and height;
  - stores the image once in R2 under `<sha256>.<ext>`.

  It returns the fixed public URL (`ASSET_BASE_URL` + key, served by the web app)
  and a ready `![alt](url)` line. `GET /v1/assets/{sha256}` shows which documents use
  an image; references are refreshed on every commit through docver. Lint flags a
  link to an image that isn't stored. Images are never deleted. MCP: `upload_image`.
- **Acceptance** (`POST …/changes/{n}/accept {head_sha}`, web app only) checks, in order:
  - the caller is in `docs-accept`;
  - the approvals meet the policy, made on the current head, with no open request for
    changes;
  - the required review rounds were submitted;
  - the PR is mergeable and `head_sha` is the head the caller saw;
  - lint: top-level documents have `doc_type` and `title` frontmatter, there is one
    document per `doc_type`, and `[[links]]` resolve.

  Then it squash-merges as the bot, tags `accepted/N`, records who accepted and who
  reviewed, and moves the set to `baseline`. `GET …/changes/{n}` shows every gate.
- **Stages**: `POST …/stages {stage: pqa|final, commit}` tags main's head `pqa/M` or
  `final/M`. pqa needs a baseline, final needs pqa, and no approved change may be
  waiting. Accepting a change afterwards reopens the set to `baseline`.
- **Sync** from webhooks: PR state becomes change state, and tags become rounds and
  stages. A full resync runs at start and every 30 minutes.
- **Read**: sets, timeline, branches, tree, files, history, compare (unified diff),
  changes.
- **MCP tools**: `find_doc_sets`, `get_doc_set`, `list_docs`, `read_doc`, `compare`,
  `get_change`, `list_changes`, `query` (read-only SQL as `docs_read`),
  `create_doc_set`, `link_id`, `start_branch`, `write_docs`, `submit_round` and
  `comment`. There are no approve, request-changes, accept or stage tools: those stay
  with people in the web app.

**Policy** per kind, overridable per set through `PATCH /v1/sets/{set} {policy}`
(`docs-accept`):

| kind | approvals | allow_self | rounds |
|---|---|---|---|
| `project` | 1 | true | 1 |
| `fix` | 1 | true | 0 |

**Reviews are recorded in docver, not taken from Forgejo.** Forgejo refuses an author's
verdict on their own PR, and it doesn't know who is in `docs-accept`. Each verdict
made through docver is also posted to the PR: an author's own approval appears there
as a comment and counts as *self-accepted*. Approvals made directly in Forgejo's UI
don't count.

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
| `ASSET_BASE_URL` | `https://design.bjerre.io/a/` |
| `R2_ENDPOINT` (unset: no uploads), `R2_BUCKET` | — , `docver-assets` |
| `R2_ACCESS_KEY_ID`, `R2_SECRET_ACCESS_KEY` | a key limited to the bucket |

The bot must be a Forgejo admin. Its token needs the scopes
`write:admin,write:issue,write:organization,write:repository,write:user`. The database role needs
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
