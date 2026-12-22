-- +goose Up
-- Bead boards (changes/bead-boards.md, 1. Data): every bead of a database is
-- cached, not only those pointing into docver, with more of its fields and its
-- dependency edges; each database's issue prefix, for linking bead ids in text.

alter table bead_source add column prefix text not null default ''; -- bd's issue_prefix

alter table bead
  add column description  text not null default '',   -- cut at 4 kB; bd show has it whole
  add column acceptance   text not null default '',   -- cut at 4 kB
  add column labels       text[] not null default '{}',
  add column estimate     integer,                    -- estimated_minutes
  add column created_at   timestamptz,
  add column closed_at    timestamptz,
  add column close_reason text not null default '';

create table bead_dep (
  database  text not null references bead_source on delete cascade,
  from_id   text not null,   -- the bead that depends
  to_id     text not null,   -- the bead it depends on
  type      text not null,   -- blocks, parent-child, discovered-from, related, supersedes, ...
  primary key (database, from_id, to_id, type)
);
create index bead_dep_to on bead_dep (database, to_id);

-- Read every database again at the next poll, so the new columns fill.
update bead_source set head = '';

-- +goose Down
drop table bead_dep;
alter table bead
  drop column description, drop column acceptance, drop column labels, drop column estimate,
  drop column created_at, drop column closed_at, drop column close_reason;
alter table bead_source drop column prefix;
