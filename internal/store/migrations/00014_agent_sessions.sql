-- +goose Up
-- Agent runs, Phase 1 (changes/agent-runs.md, 4. Transcripts and 5. Cost): agent
-- sessions uploaded from the laptop, linked to the beads they worked, with their cost.

-- Personal API tokens: for clients that can't sign in with Rauthy (the plugin's
-- SessionEnd hook). Shown once; only the SHA-256 is kept. A token acts as its owner
-- for its scopes only (today: sessions, i.e. upload and read one's own sessions).
create table api_token (
  id           bigserial primary key,
  actor        text not null,                 -- the owner's email
  name         text not null,
  hash         text not null unique,          -- hex SHA-256 of the token
  scopes       text[] not null default '{sessions}',
  created_at   timestamptz not null default now(),
  last_used_at timestamptz,
  revoked_at   timestamptz
);
create index on api_token (actor);

create table agent_session (
  id          text primary key,               -- the client's session id
  agent       text not null,                  -- claude-code, claude-ai, codex, …
  actor       text not null,                  -- the docver user (email)
  repo        text not null default '',
  models      text[] not null default '{}',
  started_at  timestamptz not null,
  ended_at    timestamptz,
  turns       int not null default 0,
  usage       jsonb not null default '{}',    -- tokens per model: input, output, cache_write_5m, cache_write_1h, cache_read
  messages    jsonb not null default '[]',    -- per message: at, model, tokens (for each bead's stretch)
  cost_usd    numeric(10,4),                  -- null: a model without a price
  unpriced    text[] not null default '{}',   -- models with no price on their day
  index_only  boolean not null default false, -- the repo uploads no text (transcripts: index)
  r2_key      text,                           -- null: index-only, not uploaded yet, or expired
  bytes       bigint not null default 0,      -- the raw transcript, uncompressed
  text        tsvector,                       -- user and assistant text, not tool output; cleared with the raw
  uploaded_at timestamptz not null default now()
);
create index on agent_session (actor, started_at desc);
create index on agent_session using gin (text);

create table session_bead (
  session_id  text not null references agent_session on delete cascade,
  database    text not null,
  bead_id     text not null,
  how         text not null check (how in ('run', 'claim', 'mention')),
  from_at     timestamptz not null,
  to_at       timestamptz,
  cost_usd    numeric(10,4),
  primary key (session_id, database, bead_id, how)
);
create index on session_bead (database, bead_id);

-- +goose Down
drop table session_bead;
drop table agent_session;
drop table api_token;
