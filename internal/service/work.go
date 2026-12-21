package service

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bjerre-io/docver/internal/auth"
)

// Stages a change document goes through, in order (its frontmatter status).
var ChangeStages = []string{"proposed", "ready", "in-progress", "done", "dropped"}

// Results a QA run can have.
var Results = []string{"pass", "fail", "partial", "blocked"}

func isChange(p, kind string) bool { return kind == "change" || spaceOf(p) == "changes" }
func isQA(p, kind string) bool {
	return kind == "qa" || kind == "test-plan" || spaceOf(p) == "qa"
}

// stageOf is a change's stage from its frontmatter: proposed unless it says otherwise.
func stageOf(fm map[string]string) string {
	s := strings.ToLower(strings.TrimSpace(fm["status"]))
	s = strings.ReplaceAll(strings.ReplaceAll(s, " ", "-"), "_", "-")
	for _, x := range ChangeStages {
		if s == x {
			return x
		}
	}
	return "proposed"
}

var (
	runItem = regexp.MustCompile(`(?i)^\s*[-*]\s+(\d{4}-\d{2}-\d{2})\b[^a-z]*(pass|fail|partial|blocked)\b`)
	runRow  = regexp.MustCompile(`(?i)^\s*\|\s*(\d{4}-\d{2}-\d{2})\s*\|\s*(pass|fail|partial|blocked)\b`)
)

// heading gives a Markdown heading's level and text (level 0: not a heading).
func heading(line string) (int, string) {
	t := strings.TrimRight(line, " \t")
	n := 0
	for n < len(t) && n < 7 && t[n] == '#' {
		n++
	}
	if n == 0 || n > 6 || (len(t) > n && t[n] != ' ') {
		return 0, ""
	}
	return n, strings.TrimSpace(t[n:])
}

// runsSection finds the lines of the document's Runs section: the heading's index
// and the end (exclusive); -1 when there is none. Code blocks are skipped.
func runsSection(lines []string) (int, int) {
	start, level, fence := -1, 0, false
	for i, l := range lines {
		t := strings.TrimSpace(l)
		if strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fence = !fence
			continue
		}
		if fence {
			continue
		}
		n, h := heading(l)
		if n == 0 {
			continue
		}
		if start >= 0 && n <= level {
			return start, i
		}
		if start < 0 && strings.EqualFold(h, "runs") {
			start, level = i, n
		}
	}
	return start, len(lines)
}

// lastRun is the newest run under a QA document's Runs heading.
func lastRun(doc string) (*time.Time, string) {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	start, end := runsSection(lines)
	if start < 0 {
		return nil, ""
	}
	var best *time.Time
	result := ""
	for _, l := range lines[start+1 : end] {
		m := runItem.FindStringSubmatch(l)
		if m == nil {
			m = runRow.FindStringSubmatch(l)
		}
		if m == nil {
			continue
		}
		d, err := time.Parse("2006-01-02", m[1])
		if err != nil {
			continue
		}
		if best == nil || !d.Before(*best) {
			best, result = &d, strings.ToLower(m[2])
		}
	}
	return best, result
}

// appendRun adds a run line at the end of the Runs section, making the section if
// the document has none.
func appendRun(doc, line string) string {
	doc = strings.ReplaceAll(doc, "\r\n", "\n")
	lines := strings.Split(strings.TrimRight(doc, "\n"), "\n")
	start, end := runsSection(lines)
	if start < 0 {
		return strings.TrimRight(doc, "\n") + "\n\n## Runs\n\n" + line + "\n"
	}
	at := end
	for at > start+1 && strings.TrimSpace(lines[at-1]) == "" {
		at--
	}
	ins := []string{line}
	if at == start+1 {
		ins = []string{"", line}
	}
	if at < len(lines) && strings.TrimSpace(lines[at]) != "" {
		ins = append(ins, "")
	}
	out := append(append(append([]string{}, lines[:at]...), ins...), lines[at:]...)
	return strings.Join(out, "\n") + "\n"
}

// setFrontmatter sets one key of the document's frontmatter, adding the key or the
// frontmatter if missing.
func setFrontmatter(doc, key, value string) string {
	doc = strings.ReplaceAll(doc, "\r\n", "\n")
	if strings.HasPrefix(doc, "---\n") {
		if end := strings.Index(doc[3:], "\n---"); end >= 0 {
			head, rest := doc[4:3+end], doc[3+end:]
			var lines []string
			if head != "" {
				lines = strings.Split(head, "\n")
			}
			for i, l := range lines {
				if l == "" || l[0] == ' ' || l[0] == '\t' {
					continue
				}
				if k, _, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == key {
					lines[i] = key + ": " + value
					return "---\n" + strings.Join(lines, "\n") + rest
				}
			}
			lines = append(lines, key+": "+value)
			return "---\n" + strings.Join(lines, "\n") + rest
		}
	}
	return "---\n" + key + ": " + value + "\n---\n\n" + doc
}

// editOnMain changes one document on a direct set's main as one commit by the caller,
// refusing while anyone has uncommitted edits to it.
func (s *Service) editOnMain(ctx context.Context, who *auth.Who, slug, p, msg string, edit func(content string) (string, error)) (*CommitResult, error) {
	if _, ed, err := s.editing(ctx, slug); err != nil {
		return nil, err
	} else if ed != EditDirect {
		return nil, problem(409, "Conflict", "only a set edited in place is changed on main", "conflict", "main")
	}
	setID, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	var busy bool
	if err := s.DB.QueryRow(ctx, `select exists (select 1 from draft where doc_set_id = $1 and branch = 'main' and path = $2)`, setID, p).Scan(&busy); err != nil {
		return nil, err
	}
	if busy {
		return nil, problem(409, "Conflict", "uncommitted edits to "+p+": commit or discard them first", "conflict", "drafts", "paths", []string{p})
	}
	b, err := s.FJ.Branch(ctx, s.Cfg.Org, slug, "main")
	if err != nil {
		return nil, fjErr(err, "main")
	}
	f, err := s.FJ.File(ctx, s.Cfg.Org, slug, p, b.Commit.ID)
	if err != nil {
		return nil, fjErr(err, p)
	}
	out, err := edit(f.Content)
	if err != nil {
		return nil, err
	}
	return s.Commit(ctx, who, slug, NewCommit{Branch: "main", BaseCommit: b.Commit.ID, Message: msg,
		Changes: []FileOp{{Op: "put", Path: p, Content: &out, BlobSHA: f.SHA}}})
}

// SetChangeStage moves a change document to a stage (its frontmatter status), on main.
func (s *Service) SetChangeStage(ctx context.Context, who *auth.Who, slug, p, stage string) (*CommitResult, error) {
	stage = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(stage), " ", "-"))
	ok := false
	for _, x := range ChangeStages {
		ok = ok || x == stage
	}
	if !ok {
		return nil, badRequest("stage is one of " + strings.Join(ChangeStages, ", "))
	}
	if spaceOf(p) != "changes" {
		return nil, badRequest("a change document is under changes/")
	}
	return s.editOnMain(ctx, who, slug, p, fmt.Sprintf("%s: %s", strings.TrimSuffix(path.Base(p), ".md"), stage), func(c string) (string, error) {
		return setFrontmatter(c, "status", stage), nil
	})
}

// RecordRun adds a run of a QA procedure under its Runs heading, on main.
func (s *Service) RecordRun(ctx context.Context, who *auth.Who, slug, p, result, note string) (*CommitResult, error) {
	result = strings.ToLower(strings.TrimSpace(result))
	ok := false
	for _, x := range Results {
		ok = ok || x == result
	}
	if !ok {
		return nil, badRequest("result is one of " + strings.Join(Results, ", "))
	}
	if spaceOf(p) != "qa" {
		return nil, badRequest("a QA document is under qa/")
	}
	note = strings.Join(strings.Fields(note), " ")
	line := fmt.Sprintf("- %s · %s · %s", time.Now().UTC().Format("2006-01-02"), result, who.Username)
	if note != "" {
		line += " — " + note
	}
	return s.editOnMain(ctx, who, slug, p, fmt.Sprintf("QA run of %s: %s", strings.TrimSuffix(path.Base(p), ".md"), result), func(c string) (string, error) {
		return appendRun(c, line), nil
	})
}

// Covered is a spec document and the QA documents that link to it.
type Covered struct {
	Path      string  `json:"path"`
	Title     string  `json:"title"`
	CoveredBy []QARef `json:"covered_by"`
}

// QARef is a QA document and its last run.
type QARef struct {
	Path       string     `json:"path"`
	Title      string     `json:"title"`
	LastRun    *time.Time `json:"last_run,omitempty"`
	LastResult string     `json:"last_result,omitempty"`
}

// Coverage lists a set's spec documents (main) with the QA documents linking to each.
func (s *Service) Coverage(ctx context.Context, slug string) ([]Covered, error) {
	id, err := s.setID(ctx, slug)
	if err != nil {
		return nil, err
	}
	qa := map[string]QARef{}
	rows, err := s.DB.Query(ctx, `select path, title, last_run, last_result from doc where doc_set_id = $1 and path like 'qa/%'`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var q QARef
		if err := rows.Scan(&q.Path, &q.Title, &q.LastRun, &q.LastResult); err != nil {
			rows.Close()
			return nil, err
		}
		qa[q.Path] = q
	}
	rows.Close()
	byTarget := map[string][]string{}
	rows, err = s.DB.Query(ctx, `select distinct path, target from doc_link where doc_set_id = $1 and target_set_id = $1 and path like 'qa/%'`, id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var p, t string
		if err := rows.Scan(&p, &t); err != nil {
			rows.Close()
			return nil, err
		}
		byTarget[t] = append(byTarget[t], p)
	}
	rows.Close()
	out := []Covered{}
	rows, err = s.DB.Query(ctx, `select path, title from doc where doc_set_id = $1 and path like 'spec/%' order by path`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c := Covered{CoveredBy: []QARef{}}
		if err := rows.Scan(&c.Path, &c.Title); err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		parts := strings.Split(linkTarget(c.Path), "/")
		for i := range parts {
			for _, q := range byTarget[strings.Join(parts[i:], "/")] {
				if !seen[q] {
					seen[q] = true
					c.CoveredBy = append(c.CoveredBy, qa[q])
				}
			}
		}
		sort.Slice(c.CoveredBy, func(i, j int) bool { return c.CoveredBy[i].Path < c.CoveredBy[j].Path })
		out = append(out, c)
	}
	return out, rows.Err()
}
