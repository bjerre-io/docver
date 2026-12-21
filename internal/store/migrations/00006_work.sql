-- +goose Up
-- Where work stands: a change's stage (its frontmatter status) and a QA procedure's
-- last run (the newest line under its Runs heading). Both come from the documents.
alter table doc add column stage text not null default '';        -- changes: proposed, ready, in-progress, done, dropped
alter table doc add column last_run date;                         -- qa: the newest run's date
alter table doc add column last_result text not null default '';  -- qa: pass, fail, partial or blocked
-- Read every document again to fill them in.
update doc set blob_sha = '';

-- +goose Down
alter table doc drop column stage, drop column last_run, drop column last_result;
