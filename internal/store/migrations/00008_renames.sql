-- +goose Up
-- File renames on main, seen at reindex, so references, [[links]] and URLs to an old
-- path still resolve (changes/beads-integration.md, Resolving).
create table doc_rename (
  doc_set_id bigint not null references doc_set on delete cascade,
  old_path   text not null,
  new_path   text not null,
  commit_sha text not null, -- the head the rename was first indexed at
  at         timestamptz not null default now(),
  primary key (doc_set_id, old_path, commit_sha)
);
create index doc_rename_new on doc_rename (doc_set_id, new_path);

-- +goose Down
drop table doc_rename;
