-- +goose Up
-- Live updates (changes/live-updates.md, 1. Events in docver): one row each time docver
-- learns of a change to a set, so an open page can ask "what changed since <id>?"
-- with one indexed query. Kept 24 h (Service.Housekeep).
create table set_event (
  id          bigserial primary key,
  doc_set_id  bigint not null references doc_set on delete cascade,
  kind        text not null check (kind in ('commit', 'beads', 'comments', 'drafts')),
  branch      text not null default '',     -- commit, drafts: the branch
  head        text not null default '',     -- commit: the new head; beads: the database head
  paths       text[] not null default '{}', -- commit: the files it touched; comments, drafts: the document
  author      text not null default '',     -- commit: the docver user or bot; comments, drafts: who
  via         text not null default '',     -- commit: web, mcp, git (a push not through docver)
  database    text not null default '',     -- beads: the database that moved
  at          timestamptz not null default now()
);
create index on set_event (doc_set_id, id);
create index on set_event (at);
-- A commit is recorded once, whoever sees it first (docver making it, the webhook,
-- reindex); docver's own record then names the person and the way in.
create unique index set_event_commit on set_event (doc_set_id, branch, head) where kind = 'commit';

-- +goose Down
drop table set_event;
