-- +goose Up
-- Beads (bd) that point into doc sets, read from the fleet's Dolt server with
-- `bd --readonly` (changes/beads-integration.md, How docver reads beads). A cache:
-- beads stays the tracker. Shown "as of" bead_source.read_at when Dolt is down.

-- One row per Dolt database docver reads.
create table bead_source (
  database   text primary key,
  head       text not null default '', -- hashof('HEAD') the beads were read at
  read_at    timestamptz,              -- when they were last read
  checked_at timestamptz,              -- when the head was last checked
  error      text not null default ''  -- the last check's or read's error
);

create table bead (
  database    text not null references bead_source on delete cascade,
  id          text not null,             -- e.g. dv-a1b
  title       text not null,
  status      text not null,             -- as bd reports it
  priority    smallint,
  issue_type  text not null default 'task',
  assignee    text not null default '',
  parent      text not null default '',
  spec_id     text not null default '',
  external_ref text not null default '',
  ready       boolean not null default false, -- in `bd ready`
  updated_at  timestamptz not null,
  seen_head   text not null,              -- the database head it was read at
  primary key (database, id)
);

create table bead_ref (
  database    text not null,
  bead_id     text not null,
  doc_set_id  bigint not null references doc_set on delete cascade,
  ref         text not null,              -- as the bead has it
  path        text not null,              -- renames applied
  section     text not null default '',   -- slug now; '' = the whole document
  heading     text not null default '',
  rev         text not null default '',   -- '' = follows main
  item        text not null default '',   -- metadata.docver_item
  docver_sha  text not null default '',   -- the bead's base
  role        text not null check (role in ('spec', 'source', 'related')),
  drift       text not null default 'current'
              check (drift in ('current', 'behind', 'changed', 'moved', 'orphaned')),
  checked_at  timestamptz not null default now(), -- when drift was computed
  foreign key (database, bead_id) references bead on delete cascade,
  primary key (database, bead_id, doc_set_id, ref, role)
);
create index bead_ref_doc on bead_ref (doc_set_id, path);

-- +goose Down
drop table bead_ref;
drop table bead;
drop table bead_source;
