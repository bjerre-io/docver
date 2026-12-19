-- +goose Up
-- Review verdicts as docver records them. Forgejo refuses an author's verdict on their
-- own pull request, and its reviewers' Rauthy groups are unknown to it, so these rows
-- (not Forgejo's reviews) decide acceptance. Each is also posted to the pull request.
create type review_verdict as enum ('approve', 'request_changes', 'comment');
create table review (
  id          bigint generated always as identity primary key,
  doc_set_id  bigint not null,
  number      integer not null,
  reviewer    text not null,
  verdict     review_verdict not null,
  head_sha    text not null,
  body        text not null default '',
  via         text not null default 'web',
  forgejo_id  bigint,
  at          timestamptz not null default now(),
  foreign key (doc_set_id, number) references change on delete cascade
);
create index review_change on review (doc_set_id, number, at);
grant select on review to docs_read;

-- +goose Down
drop table review;
drop type review_verdict;
