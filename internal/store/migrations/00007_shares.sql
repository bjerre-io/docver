-- +goose Up
-- Share links: anyone with the link reads one document (main) and comments on it as
-- a guest. Only a hash of the token is kept; the link is shown once, when made.
create table share (
  id          bigserial primary key,
  doc_set_id  bigint not null references doc_set on delete cascade,
  path        text not null,
  token_hash  text not null unique,
  created_by  text not null,
  created_at  timestamptz not null default now(),
  expires_at  timestamptz not null,
  revoked_at  timestamptz,
  revoked_by  text
);
create index share_doc on share (doc_set_id, path);
alter table comment add column share_id bigint references share on delete set null;
-- 00006 left the index to be read again at each set's next commit; read it now
-- (the resync at start reindexes a set whose index is missing).
delete from doc_index;

-- +goose Down
alter table comment drop column share_id;
drop table share;
