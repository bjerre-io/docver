-- Sets indexed before 00010 have repos and beads unread, and Reindex skips a head it has
-- indexed: forget the heads so the next resync reads every set's docver.yaml again.
-- +goose Up
update doc_index set commit_sha = '';
-- +goose Down
select 1;
