-- +goose Up
-- What a set's docver.yaml says about the code it belongs to (changes/project-onboarding.md,
-- The link): its repos, and the beads databases with their prefixes. Read at reindex.
alter table doc_set add column repos text[] not null default '{}';
alter table doc_set add column beads jsonb not null default '[]';

-- +goose Down
alter table doc_set drop column beads;
alter table doc_set drop column repos;
