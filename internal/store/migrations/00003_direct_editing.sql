-- +goose Up
-- Direct editing: a set's main is edited in place, so drafts may be on main.
alter table draft drop constraint draft_branch_check;

-- +goose Down
delete from draft where branch = 'main';
alter table draft add constraint draft_branch_check check (branch <> 'main');
