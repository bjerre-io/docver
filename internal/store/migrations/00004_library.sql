-- +goose Up
-- The library index: the documents on each set's main and the [[links]] between
-- them, rebuilt from git whenever main moves (so it can always be rebuilt).
create table doc (
  doc_set_id  bigint not null references doc_set on delete cascade,
  path        text not null,
  blob_sha    text not null,
  kind        text not null,            -- doc_type, or qa / research by folder, else note
  title       text not null,
  status      text not null,            -- frontmatter status: draft (default) or curated
  summary     text not null,            -- the first paragraph, plain text
  updated_at  timestamptz not null default now(),
  primary key (doc_set_id, path)
);
create index doc_kind on doc (kind);

create table doc_link (
  doc_set_id     bigint not null,
  path           text not null,
  heading        text not null default '',   -- the section of the source the link is in
  target_set_id  bigint,                      -- null: a set that doesn't exist
  target         text not null,               -- lower-case path or file name, without .md
  target_heading text not null default '',
  foreign key (doc_set_id, path) references doc on delete cascade
);
create index doc_link_target on doc_link (target_set_id, target);

create table doc_index (
  doc_set_id  bigint primary key references doc_set on delete cascade,
  commit_sha  text not null,
  at          timestamptz not null default now()
);

grant select on doc, doc_link, doc_index to docs_read;

-- +goose Down
drop table doc_index, doc_link, doc;
