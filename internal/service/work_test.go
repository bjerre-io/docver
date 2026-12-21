package service

import "testing"

func TestWorkText(t *testing.T) {
	if got := stageOf(map[string]string{"status": "In Progress"}); got != "in-progress" {
		t.Fatalf("stage: %s", got)
	}
	if got := stageOf(map[string]string{"status": "curated"}); got != "proposed" {
		t.Fatalf("unknown stage: %s", got)
	}
	for _, c := range []struct{ in, want string }{
		{"---\nstatus: proposed\ntitle: X\n---\n\n# X\n", "---\nstatus: done\ntitle: X\n---\n\n# X\n"},
		{"---\ntitle: X\n---\n# X\n", "---\ntitle: X\nstatus: done\n---\n# X\n"},
		{"# X\n", "---\nstatus: done\n---\n\n# X\n"},
		{"---\nlist:\n  status: nested\n---\n", "---\nlist:\n  status: nested\nstatus: done\n---\n"},
	} {
		if got := setFrontmatter(c.in, "status", "done"); got != c.want {
			t.Fatalf("setFrontmatter(%q) = %q, want %q", c.in, got, c.want)
		}
	}

	doc := "# QA\n\n## Steps\n\n1. x\n\n## Runs\n\n- 2026-12-01 · fail · dan — flaky\n\n## Notes\n\nn\n"
	doc = appendRun(doc, "- 2026-12-21 · pass · dan")
	want := "# QA\n\n## Steps\n\n1. x\n\n## Runs\n\n- 2026-12-01 · fail · dan — flaky\n- 2026-12-21 · pass · dan\n\n## Notes\n\nn\n"
	if doc != want {
		t.Fatalf("appendRun:\n%s\nwant:\n%s", doc, want)
	}
	if d, r := lastRun(doc); d == nil || d.Format("2006-01-02") != "2026-12-21" || r != "pass" {
		t.Fatalf("lastRun: %v %s", d, r)
	}
	if got := appendRun("# QA\n\n## Runs\n", "- 2026-12-21 · pass"); got != "# QA\n\n## Runs\n\n- 2026-12-21 · pass\n" {
		t.Fatalf("empty section: %q", got)
	}
	if got := appendRun("# QA\n", "- 2026-12-21 · pass"); got != "# QA\n\n## Runs\n\n- 2026-12-21 · pass\n" {
		t.Fatalf("no section: %q", got)
	}
	// Table rows count too; runs outside the section don't; nor do code blocks.
	if d, r := lastRun("## Runs\n\n| Date | Result |\n| --- | --- |\n| 2026-11-02 | partial |\n\n## Other\n\n- 2027-01-01 pass\n"); d == nil || r != "partial" {
		t.Fatalf("table: %v %s", d, r)
	}
	if d, _ := lastRun("# QA\n\n```\n## Runs\n- 2026-01-01 pass\n```\n"); d != nil {
		t.Fatalf("code block counted: %v", d)
	}
}
