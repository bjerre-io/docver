package service

import "testing"

func TestParseSetLinks(t *testing.T) {
	l, err := parseSetLinks("order:\n  spec: [a.md]\nrepo: ssh://git@x/r.git\nbeads:\n  database: sxsw\n  prefix: sx\n")
	if err != nil || len(l.Repos) != 1 || l.Repos[0] != "ssh://git@x/r.git" || len(l.Beads) != 1 || l.Beads[0] != (BeadsLink{"sxsw", "sx"}) {
		t.Fatalf("mapping: %+v %v", l, err)
	}
	if l, err := parseSetLinks("repo: [a, b]\n"); err != nil || len(l.Repos) != 2 {
		t.Fatalf("repos: %+v %v", l, err)
	}
	l, err = parseSetLinks("beads:\n  - database: a\n    prefix: aa\n  - database: b\n  - database: a\n")
	if err != nil || len(l.Beads) != 2 || l.Beads[1].Database != "b" {
		t.Fatalf("list: %+v %v", l, err)
	}
	if l, err := parseSetLinks("order: {}\n"); err != nil || l.Beads != nil || string(l.beadsJSON()) != "[]" {
		t.Fatalf("none: %+v %v", l, err)
	}
	for _, bad := range []string{"beads:\n  database: \"x; drop\"\n", "beads:\n  database: ok\n  prefix: Bad-1\n", "beads: 3\n", ": :\n"} {
		if _, err := parseSetLinks(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}
