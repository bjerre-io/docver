-- +goose Up
-- The docs database (SilverBullet project/design_doc_versioning/app, "Schema"). Forgejo
-- stays the source of truth for git, pull requests and reviews; these tables index them
-- and hold what Forgejo has no place for: kind, external IDs, policy, the acceptance
-- record, drafts and images. `docver resync` rebuilds change, review_round and
-- lifecycle_event from Forgejo.
create type set_kind as enum ('project', 'fix');
create type set_stage as enum ('drafting', 'baseline', 'pqa', 'final');
create type change_state as enum ('draft', 'in_review', 'changes_requested', 'approved', 'accepted', 'abandoned');

create table doc_set (
  id          bigint generated always as identity primary key,
  slug        text not null unique check (slug ~ '^[a-z0-9][a-z0-9-]{1,62}$'),
  kind        set_kind not null,
  title       text not null check (length(title) between 1 and 200),
  stage       set_stage not null default 'drafting',
  template    text not null,                     -- 'project@<version>'
  policy      jsonb not null default '{}',       -- overrides of the kind's policy
  created_by  text not null,
  created_at  timestamptz not null default now()
);

create table external_id (
  kind        text not null check (kind in ('design', 'devlog')),
  value       integer not null check (value > 0),
  doc_set_id  bigint not null references doc_set on delete cascade,
  primary key (kind, value, doc_set_id)          -- a dev log # may touch several sets
);
create index external_id_set on external_id (doc_set_id);

create table change (
  doc_set_id  bigint not null references doc_set on delete cascade,
  number      integer not null,                  -- Forgejo PR number
  branch      text not null,
  title       text not null,
  state       change_state not null default 'draft',
  head_sha    text not null,
  opened_by   text not null,
  opened_at   timestamptz not null default now(),
  primary key (doc_set_id, number)
);

create table review_round (
  doc_set_id   bigint not null,
  number       integer not null,
  round        integer not null,
  commit_sha   text not null,
  submitted_by text not null,
  at           timestamptz not null default now(),
  primary key (doc_set_id, number, round),
  foreign key (doc_set_id, number) references change on delete cascade
);

create table acceptance (
  doc_set_id    bigint not null,
  number        integer not null,
  accepted_by   text not null,
  approvers     text[] not null,
  self_accepted boolean not null,
  head_sha      text not null,
  merge_sha     text not null,
  at            timestamptz not null default now(),
  primary key (doc_set_id, number),
  foreign key (doc_set_id, number) references change
);

create table lifecycle_event (
  id          bigint generated always as identity primary key,
  doc_set_id  bigint not null references doc_set on delete cascade,
  tag         text not null check (tag ~ '^(review/[0-9]+\.[0-9]+|accepted/[0-9]+|pqa/[0-9]+|final/[0-9]+)$'),
  commit_sha  text not null,
  actor       text not null,
  note        text,
  at          timestamptz not null default now(),
  unique (doc_set_id, tag)
);

create table idempotency (
  key      text primary key,                     -- '<username>:<Idempotency-Key>'
  status   integer not null,
  response bytea not null,                       -- the body as sent, replayed byte for byte
  at       timestamptz not null default now()
);

create table draft (
  doc_set_id    bigint not null references doc_set on delete cascade,
  branch        text not null check (branch <> 'main'),
  path          text not null,
  username      text not null,
  content       text,                            -- null = deleted in the draft
  base_commit   text not null,                   -- branch head the edit started from
  base_blob_sha text,                            -- null = new file
  version       integer not null default 1,      -- bumped on every save (If-Match)
  updated_at    timestamptz not null default now(),
  primary key (doc_set_id, branch, path, username)
);

create table asset (
  sha256      text primary key check (sha256 ~ '^[0-9a-f]{64}$'),
  ext         text not null check (ext in ('png', 'jpg', 'webp', 'gif', 'svg')),
  bytes       integer not null,
  width       integer,
  height      integer,
  uploaded_by text not null,
  at          timestamptz not null default now()
);

create table asset_ref (                         -- refreshed from the docs on every commit
  sha256      text not null references asset,
  doc_set_id  bigint not null references doc_set on delete cascade,
  path        text not null,
  primary key (sha256, doc_set_id, path)
);

-- docs_read: SELECT only, for the MCP `query` tool (SET LOCAL ROLE). The fleet creates
-- the role and grants it to the owner; the owner can grant on its own tables.
-- idempotency holds stored responses, so it stays out.
grant usage on schema public to docs_read;
grant select on doc_set, external_id, change, review_round, acceptance, lifecycle_event,
  draft, asset, asset_ref to docs_read;

-- +goose Down
drop table asset_ref, asset, draft, idempotency, lifecycle_event, acceptance, review_round, change, external_id, doc_set;
drop type change_state, set_stage, set_kind;
