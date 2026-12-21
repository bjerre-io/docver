-- +goose Up
-- Comments on documents, anchored to the text they are about (W3C Web Annotation's
-- text quote selector: the quote with some text before and after it), plus the commit
-- and the source line of the block, as a fallback when the quote is gone. The browser
-- finds the quote in the rendered document; a quote it can't find is shown as orphaned.
create table comment (
  id          bigint generated always as identity primary key,
  doc_set_id  bigint not null references doc_set on delete cascade,
  path        text not null,
  thread_id   bigint references comment on delete cascade,  -- null: the thread's first comment
  author      text not null,                                -- username, or the guest's name
  guest       boolean not null default false,               -- made through a share link
  via         text not null default 'web',                  -- web, mcp or share
  body        text not null check (length(body) between 1 and 10000),
  quote       text not null default '' check (length(quote) <= 2000),
  prefix      text not null default '' check (length(prefix) <= 200),
  suffix      text not null default '' check (length(suffix) <= 200),
  line        integer,                                      -- source line of the quoted block
  commit_sha  text not null default '',                     -- the version commented on
  resolved_at timestamptz,
  resolved_by text,
  created_at  timestamptz not null default now()
);
create index comment_doc on comment (doc_set_id, path);
create index comment_open on comment (created_at desc) where thread_id is null and resolved_at is null;

grant select on comment to docs_read;

-- +goose Down
drop table comment;
