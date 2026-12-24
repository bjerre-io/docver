package service

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bjerre-io/docver/internal/assets"
	"github.com/bjerre-io/docver/internal/auth"
	"github.com/jackc/pgx/v5"
)

// Agent sessions (changes/agent-runs.md, Phase 1): every agent session that touches
// beads is uploaded (its index; its transcript unless the repo is index-only), linked
// to the beads it worked, and priced. Raw transcripts live in R2 (Service.Transcripts,
// bucket docver-transcripts, deleted after a year by the bucket's lifecycle rule);
// the index, links and cost stay in Postgres.

const (
	sessionsKept      = 365 * 24 * time.Hour
	maxSessionMsgs    = 50000
	maxTranscript     = 512 << 20 // uncompressed
	maxTranscriptText = 400 << 10 // of user and assistant text, for search
)

// SessionBeadIn is the uploader's evidence that a session worked a bead: "run" (it came
// from a flywheel run), "claim" (it claimed or closed the bead: bd update --claim, bd
// close, or the bead_claim and bead_close tools, at those times).
type SessionBeadIn struct {
	BeadID string     `json:"bead_id"`
	How    string     `json:"how"`
	FromAt time.Time  `json:"from_at"`
	ToAt   *time.Time `json:"to_at,omitempty"`
}

// SessionIn is POST /v1/sessions: a session's index. Uploading the same id again
// replaces it (a session uploads at every SessionEnd, whole).
type SessionIn struct {
	ID        string           `json:"id"`
	Agent     string           `json:"agent"`
	Repo      string           `json:"repo"`
	StartedAt time.Time        `json:"started_at"`
	EndedAt   *time.Time       `json:"ended_at"`
	Turns     int              `json:"turns"`
	IndexOnly bool             `json:"index_only"`
	Messages  []SessionMessage `json:"messages"`
	Beads     []SessionBeadIn  `json:"beads"`
	// Mentions are words in the session that look like bead ids; docver keeps the ones
	// that are beads it knows.
	Mentions []string `json:"mentions"`
}

type SessionBead struct {
	Database string     `json:"database"`
	BeadID   string     `json:"bead_id"`
	Title    string     `json:"title,omitempty"`
	How      string     `json:"how"`
	FromAt   time.Time  `json:"from_at"`
	ToAt     *time.Time `json:"to_at,omitempty"`
	CostUSD  *float64   `json:"cost_usd,omitempty"`
}

type ModelUsage struct {
	Messages     int     `json:"messages"`
	Input        int64   `json:"input"`
	Output       int64   `json:"output"`
	CacheWrite5m int64   `json:"cache_write_5m"`
	CacheWrite1h int64   `json:"cache_write_1h"`
	CacheRead    int64   `json:"cache_read"`
	CostUSD      float64 `json:"cost_usd"`
}

// Session is a session's index, as the API returns it.
type Session struct {
	ID            string                `json:"id"`
	Agent         string                `json:"agent"`
	Actor         string                `json:"actor"`
	Repo          string                `json:"repo"`
	Models        []string              `json:"models"`
	StartedAt     time.Time             `json:"started_at"`
	EndedAt       *time.Time            `json:"ended_at,omitempty"`
	Turns         int                   `json:"turns"`
	Usage         map[string]ModelUsage `json:"usage"`
	CostUSD       *float64              `json:"cost_usd,omitempty"`
	Unpriced      []string              `json:"unpriced,omitempty"`
	IndexOnly     bool                  `json:"index_only"`
	HasTranscript bool                  `json:"has_transcript"`
	UploadedAt    time.Time             `json:"uploaded_at"`
	Beads         []SessionBead         `json:"beads"`
	// BeadCostUSD: with ?bead=, what of this session's cost that bead owns.
	BeadCostUSD *float64 `json:"bead_cost_usd,omitempty"`
}

var sessionIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func sessionsAllowed(who *auth.Who) error {
	if who == nil || who.Email == "" {
		return problem(401, "Unauthorized", "sign in, or use a personal token")
	}
	if who.Via != "token" && !who.CanRead {
		return problem(403, "Forbidden", "needs the Rauthy group docs", "gate", "docs")
	}
	return nil
}

func round4(f float64) float64 { return math.Round(f*1e4) / 1e4 }

// PutSession stores a session's index, prices it and links it to beads.
func (s *Service) PutSession(ctx context.Context, who *auth.Who, in SessionIn) (*Session, error) {
	if err := sessionsAllowed(who); err != nil {
		return nil, err
	}
	in.Agent = strings.TrimSpace(in.Agent)
	switch {
	case !sessionIDRe.MatchString(in.ID):
		return nil, problem(400, "Bad request", "id: letters, digits and _.:- (at most 128)")
	case in.Agent == "" || len(in.Agent) > 40:
		return nil, problem(400, "Bad request", "agent: e.g. claude-code")
	case in.StartedAt.IsZero():
		return nil, problem(400, "Bad request", "started_at is required")
	case len(in.Messages) > maxSessionMsgs:
		return nil, problem(413, "Too large", fmt.Sprintf("at most %d messages", maxSessionMsgs))
	case len(in.Beads) > 1000 || len(in.Mentions) > 5000:
		return nil, problem(413, "Too large", "too many beads or mentions")
	}
	if len(in.Repo) > 200 {
		in.Repo = in.Repo[:200]
	}

	// Price every message; sum per model.
	usage := map[string]ModelUsage{}
	var total float64
	unpriced := map[string]bool{}
	sort.SliceStable(in.Messages, func(i, j int) bool { return in.Messages[i].At.Before(in.Messages[j].At) })
	end := in.StartedAt
	for i := range in.Messages {
		m := &in.Messages[i]
		m.Model = baseModel(m.Model)
		c, ok := m.cost()
		if ok {
			c = round4(c)
			m.CostUSD = &c
			total += c
		} else {
			m.CostUSD = nil
			unpriced[m.Model] = true
		}
		u := usage[m.Model]
		u.Messages++
		u.Input += m.Input
		u.Output += m.Output
		u.CacheWrite5m += m.CacheWrite5m
		u.CacheWrite1h += m.CacheWrite1h
		u.CacheRead += m.CacheRead
		u.CostUSD = round4(u.CostUSD + c)
		usage[m.Model] = u
		if m.At.After(end) {
			end = m.At
		}
	}
	if in.EndedAt != nil && in.EndedAt.After(end) {
		end = *in.EndedAt
	}
	models := make([]string, 0, len(usage))
	for m, u := range usage {
		if u.Input+u.Output+u.CacheRead+u.CacheWrite5m+u.CacheWrite1h > 0 {
			models = append(models, m)
		}
	}
	sort.Strings(models)
	var cost *float64
	if len(unpriced) == 0 {
		t := round4(total)
		cost = &t
	}
	unp := make([]string, 0, len(unpriced))
	for m := range unpriced {
		unp = append(unp, m)
	}
	sort.Strings(unp)

	links, err := s.sessionLinks(ctx, in, end)
	if err != nil {
		return nil, err
	}

	usageJSON, _ := json.Marshal(usage)
	msgsJSON, _ := json.Marshal(in.Messages)
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var actor string
	err = tx.QueryRow(ctx, `insert into agent_session (id, agent, actor, repo, models, started_at, ended_at, turns, usage, messages, cost_usd, unpriced, index_only)
		values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		on conflict (id) do update set agent = excluded.agent, repo = excluded.repo, models = excluded.models,
			started_at = excluded.started_at, ended_at = excluded.ended_at, turns = excluded.turns, usage = excluded.usage,
			messages = excluded.messages, cost_usd = excluded.cost_usd, unpriced = excluded.unpriced,
			index_only = excluded.index_only, uploaded_at = now(),
			r2_key = case when excluded.index_only then null else agent_session.r2_key end,
			text = case when excluded.index_only then null else agent_session.text end
		where agent_session.actor = excluded.actor
		returning actor`,
		in.ID, in.Agent, who.Email, in.Repo, models, in.StartedAt, in.EndedAt, in.Turns, usageJSON, msgsJSON, cost, unp, in.IndexOnly).Scan(&actor)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, problem(409, "Conflict", "another user uploaded a session with this id")
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, `delete from session_bead where session_id = $1`, in.ID); err != nil {
		return nil, err
	}
	for _, l := range links {
		if _, err := tx.Exec(ctx, `insert into session_bead (session_id, database, bead_id, how, from_at, to_at, cost_usd)
			values ($1, $2, $3, $4, $5, $6, $7) on conflict do nothing`,
			in.ID, l.Database, l.BeadID, l.How, l.FromAt, l.ToAt, l.CostUSD); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, who, in.ID)
}

// sessionLinks works out which beads a session worked and what each owns
// (changes/agent-runs.md, 4. Linking and 5. Cost): a run or a claim owns the messages
// from its start to its close (or the session's end); two at once split their overlap
// evenly; a mention owns nothing. Only beads docver knows are linked.
func (s *Service) sessionLinks(ctx context.Context, in SessionIn, end time.Time) ([]SessionBead, error) {
	ids := map[string]bool{}
	for _, b := range in.Beads {
		ids[b.BeadID] = true
	}
	for _, m := range in.Mentions {
		ids[m] = true
	}
	if len(ids) == 0 {
		return nil, nil
	}
	list := make([]string, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	rows, err := s.DB.Query(ctx, `select database, id from bead where id = any($1)`, list)
	if err != nil {
		return nil, err
	}
	known := map[string]string{} // id → database
	for rows.Next() {
		var db, id string
		if err := rows.Scan(&db, &id); err != nil {
			return nil, err
		}
		known[id] = db
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Stretches: one per bead and kind (run beats claim), from the first evidence to
	// the last close.
	type key struct{ id, how string }
	st := map[key]*SessionBead{}
	for _, b := range in.Beads {
		db, ok := known[b.BeadID]
		if !ok || (b.How != "run" && b.How != "claim") || b.FromAt.IsZero() {
			continue
		}
		k := key{b.BeadID, b.How}
		to := b.ToAt
		if cur := st[k]; cur != nil {
			if b.FromAt.Before(cur.FromAt) {
				cur.FromAt = b.FromAt
			}
			if to == nil || (cur.ToAt != nil && to.After(*cur.ToAt)) {
				cur.ToAt = to
			}
			continue
		}
		st[k] = &SessionBead{Database: db, BeadID: b.BeadID, How: b.How, FromAt: b.FromAt, ToAt: to}
	}
	for k := range st {
		if k.how == "claim" && st[key{k.id, "run"}] != nil {
			delete(st, k)
		}
	}
	owners := make([]*SessionBead, 0, len(st))
	for _, v := range st {
		zero := 0.0
		v.CostUSD = &zero
		owners = append(owners, v)
	}
	inStretch := func(b *SessionBead, at time.Time) bool {
		to := end
		if b.ToAt != nil {
			to = *b.ToAt
		}
		return !at.Before(b.FromAt) && !at.After(to)
	}
	var mine []*SessionBead
	for _, m := range in.Messages {
		if m.CostUSD == nil || *m.CostUSD == 0 {
			continue
		}
		mine = mine[:0]
		for _, b := range owners {
			if inStretch(b, m.At) {
				mine = append(mine, b)
			}
		}
		for _, b := range mine {
			*b.CostUSD += *m.CostUSD / float64(len(mine))
		}
	}
	out := make([]SessionBead, 0, len(owners)+len(in.Mentions))
	linked := map[string]bool{}
	for _, b := range owners {
		c := round4(*b.CostUSD)
		b.CostUSD = &c
		out = append(out, *b)
		linked[b.BeadID] = true
	}
	for _, id := range in.Mentions {
		if db, ok := known[id]; ok && !linked[id] {
			linked[id] = true
			out = append(out, SessionBead{Database: db, BeadID: id, How: "mention", FromAt: in.StartedAt})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FromAt.Before(out[j].FromAt) })
	return out, nil
}

const sessionColumns = `s.id, s.agent, s.actor, s.repo, s.models, s.started_at, s.ended_at, s.turns, s.usage,
	s.cost_usd::float8, s.unpriced, s.index_only, s.r2_key is not null, s.uploaded_at`

func scanSession(r pgx.Row, extra ...any) (*Session, error) {
	var x Session
	var usage []byte
	err := r.Scan(append([]any{&x.ID, &x.Agent, &x.Actor, &x.Repo, &x.Models, &x.StartedAt, &x.EndedAt, &x.Turns, &usage,
		&x.CostUSD, &x.Unpriced, &x.IndexOnly, &x.HasTranscript, &x.UploadedAt}, extra...)...)
	if err != nil {
		return nil, err
	}
	json.Unmarshal(usage, &x.Usage)
	x.Beads = []SessionBead{}
	return &x, nil
}

// canSeeSession: the owner always; with a personal token only the owner; signed-in
// readers see any session's index (not its transcript).
func canSeeSession(who *auth.Who, actor string) bool {
	return who.Email == actor || who.Via != "token"
}

func (s *Service) fillSessionBeads(ctx context.Context, ss []*Session) error {
	if len(ss) == 0 {
		return nil
	}
	ids := make([]string, len(ss))
	byID := map[string]*Session{}
	for i, x := range ss {
		ids[i] = x.ID
		byID[x.ID] = x
	}
	rows, err := s.DB.Query(ctx, `select sb.session_id, sb.database, sb.bead_id, coalesce(b.title, ''), sb.how, sb.from_at, sb.to_at, sb.cost_usd::float8
		from session_bead sb left join bead b on b.database = sb.database and b.id = sb.bead_id
		where sb.session_id = any($1) order by sb.from_at, sb.bead_id`, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sid string
		var b SessionBead
		if err := rows.Scan(&sid, &b.Database, &b.BeadID, &b.Title, &b.How, &b.FromAt, &b.ToAt, &b.CostUSD); err != nil {
			return err
		}
		byID[sid].Beads = append(byID[sid].Beads, b)
	}
	return rows.Err()
}

func (s *Service) GetSession(ctx context.Context, who *auth.Who, id string) (*Session, error) {
	if err := sessionsAllowed(who); err != nil {
		return nil, err
	}
	x, err := scanSession(s.DB.QueryRow(ctx, `select `+sessionColumns+` from agent_session s where s.id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !canSeeSession(who, x.Actor)) {
		return nil, problem(404, "Not found", "no such session")
	}
	if err != nil {
		return nil, err
	}
	return x, s.fillSessionBeads(ctx, []*Session{x})
}

type SessionQuery struct {
	Database, Bead string // with Bead: the sessions linked to that bead
	Q              string // search the sessions' text
	Repo           string
	Limit          int
}

// Sessions lists sessions, newest first.
func (s *Service) Sessions(ctx context.Context, who *auth.Who, q SessionQuery) ([]*Session, error) {
	if err := sessionsAllowed(who); err != nil {
		return nil, err
	}
	if q.Limit <= 0 || q.Limit > 200 {
		q.Limit = 50
	}
	where := []string{"true"}
	args := []any{}
	arg := func(v any) string { args = append(args, v); return fmt.Sprintf("$%d", len(args)) }
	if who.Via == "token" {
		where = append(where, "s.actor = "+arg(who.Email))
	}
	extra := "null::float8"
	if q.Bead != "" {
		if q.Database == "" {
			return nil, problem(400, "Bad request", "bead needs database")
		}
		cond := "sb.session_id = s.id and sb.database = " + arg(q.Database) + " and sb.bead_id = " + arg(q.Bead)
		where = append(where, "exists (select 1 from session_bead sb where "+cond+")")
		extra = "(select sum(sb.cost_usd)::float8 from session_bead sb where " + cond + ")"
	}
	if q.Repo != "" {
		where = append(where, "s.repo = "+arg(q.Repo))
	}
	if strings.TrimSpace(q.Q) != "" {
		where = append(where, "s.text @@ websearch_to_tsquery('simple', "+arg(q.Q)+")")
	}
	rows, err := s.DB.Query(ctx, `select `+sessionColumns+`, `+extra+` from agent_session s where `+strings.Join(where, " and ")+
		` order by s.started_at desc limit `+arg(q.Limit), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Session{}
	for rows.Next() {
		var bc *float64
		x, err := scanSession(rows, &bc)
		if err != nil {
			return nil, err
		}
		x.BeadCostUSD = bc
		out = append(out, x)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, s.fillSessionBeads(ctx, out)
}

// BeadCost is what one bead's sessions cost (5. Cost, per bead): web rolls these up
// into epics and change documents.
type BeadCost struct {
	BeadID   string    `json:"bead_id"`
	CostUSD  float64   `json:"cost_usd"`
	Sessions int       `json:"sessions"`
	Last     time.Time `json:"last"`
}

// BeadCosts lists the cost of every bead of a database that has sessions.
func (s *Service) BeadCosts(ctx context.Context, who *auth.Who, database string) ([]BeadCost, error) {
	if err := sessionsAllowed(who); err != nil {
		return nil, err
	}
	if who.Via == "token" {
		return nil, problem(403, "Forbidden", "sign in to the web app for costs")
	}
	rows, err := s.DB.Query(ctx, `select sb.bead_id, coalesce(sum(sb.cost_usd), 0)::float8, count(distinct sb.session_id), max(s.started_at)
		from session_bead sb join agent_session s on s.id = sb.session_id
		where sb.database = $1 group by sb.bead_id order by sb.bead_id`, database)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (BeadCost, error) {
		var c BeadCost
		err := r.Scan(&c.BeadID, &c.CostUSD, &c.Sessions, &c.Last)
		c.CostUSD = round4(c.CostUSD)
		return c, err
	})
}

func transcriptKey(actor, id string) string {
	h := sha256.Sum256([]byte(actor))
	return "sessions/" + hex.EncodeToString(h[:8]) + "/" + id + ".jsonl.gz"
}

func (s *Service) ownSession(ctx context.Context, who *auth.Who, id string) (indexOnly bool, key *string, err error) {
	var actor string
	err = s.DB.QueryRow(ctx, `select actor, index_only, r2_key from agent_session where id = $1`, id).Scan(&actor, &indexOnly, &key)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && actor != who.Email) {
		return false, nil, problem(404, "Not found", "no such session of yours")
	}
	return indexOnly, key, err
}

// PutTranscript stores a session's raw transcript (gzipped JSONL), redacted again,
// and indexes its user and assistant text for search.
func (s *Service) PutTranscript(ctx context.Context, who *auth.Who, id string, gz []byte) error {
	if err := sessionsAllowed(who); err != nil {
		return err
	}
	if s.Transcripts == nil {
		return problem(503, "Unavailable", "transcript storage isn't configured")
	}
	indexOnly, _, err := s.ownSession(ctx, who, id)
	if err != nil {
		return err
	}
	if indexOnly {
		return problem(409, "Conflict", "this session's repo is index-only: no transcript is kept")
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return problem(400, "Bad request", "the body must be gzipped JSONL")
	}
	raw, err := io.ReadAll(io.LimitReader(zr, maxTranscript+1))
	if err != nil {
		return problem(400, "Bad request", "the body must be gzipped JSONL")
	}
	if len(raw) > maxTranscript {
		return problem(413, "Too large", "transcripts are kept up to 512 MiB")
	}
	raw = Redact(raw)
	var buf bytes.Buffer
	zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	zw.Write(raw)
	zw.Close()
	key := transcriptKey(who.Email, id)
	if err := s.Transcripts.PutPrivate(ctx, key, buf.Bytes(), "application/gzip"); err != nil {
		return err
	}
	text := transcriptText(raw)
	_, err = s.DB.Exec(ctx, `update agent_session set r2_key = $2, bytes = $3, text = to_tsvector('simple', $4), uploaded_at = now() where id = $1`,
		id, key, len(raw), text)
	return err
}

// TranscriptItem is one entry of the transcript viewer: plain text, never HTML.
type TranscriptItem struct {
	At   *time.Time `json:"at,omitempty"`
	Role string     `json:"role"` // user, assistant
	Kind string     `json:"kind"` // text, tool_use, tool_result
	Name string     `json:"name,omitempty"`
	Text string     `json:"text"`
	More int        `json:"more,omitempty"` // characters left out
	Side bool       `json:"side,omitempty"` // from a subagent
}

type transcriptLine struct {
	Type        string     `json:"type"`
	Timestamp   *time.Time `json:"timestamp"`
	IsSidechain bool       `json:"isSidechain"`
	Message     struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"message"`
}

type contentBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
}

func blocks(raw json.RawMessage) []contentBlock {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return []contentBlock{{Type: "text", Text: str}}
	}
	var bs []contentBlock
	json.Unmarshal(raw, &bs)
	return bs
}

func clipText(s string, n int) (string, int) {
	if len(s) <= n {
		return s, 0
	}
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut], len(s) - cut
}

func eachLine(raw []byte, f func(transcriptLine)) {
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var l transcriptLine
		if json.Unmarshal(sc.Bytes(), &l) != nil || (l.Type != "user" && l.Type != "assistant") {
			continue
		}
		f(l)
	}
}

// transcriptText is the user and assistant text of a transcript, for search.
func transcriptText(raw []byte) string {
	var b strings.Builder
	eachLine(raw, func(l transcriptLine) {
		for _, c := range blocks(l.Message.Content) {
			if c.Type == "text" && b.Len() < maxTranscriptText {
				b.WriteString(c.Text)
				b.WriteByte('\n')
			}
		}
	})
	t, _ := clipText(b.String(), maxTranscriptText)
	return t
}

func toolResultText(raw json.RawMessage) string {
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str
	}
	var parts []string
	for _, c := range blocks(raw) {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		} else if c.Type != "" {
			parts = append(parts, "["+c.Type+"]")
		}
	}
	return strings.Join(parts, "\n")
}

// Transcript is a session's transcript for the viewer: messages and tool calls as
// plain text, tool input and output clipped. Only its owner reads it.
func (s *Service) Transcript(ctx context.Context, who *auth.Who, id string) ([]TranscriptItem, error) {
	if err := sessionsAllowed(who); err != nil {
		return nil, err
	}
	indexOnly, key, err := s.ownSession(ctx, who, id)
	if err != nil {
		return nil, err
	}
	if indexOnly || key == nil {
		return nil, problem(404, "Not found", "no transcript is kept for this session (index-only, not uploaded, or past a year)")
	}
	if s.Transcripts == nil {
		return nil, problem(503, "Unavailable", "transcript storage isn't configured")
	}
	gz, err := s.Transcripts.Get(ctx, *key, 256<<20)
	if errors.Is(err, assets.ErrNotFound) {
		return nil, problem(404, "Not found", "the transcript has expired")
	}
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(zr, maxTranscript))
	if err != nil {
		return nil, err
	}
	out := []TranscriptItem{}
	eachLine(raw, func(l transcriptLine) {
		role := l.Message.Role
		if role == "" {
			role = l.Type
		}
		for _, c := range blocks(l.Message.Content) {
			it := TranscriptItem{At: l.Timestamp, Role: role, Kind: c.Type, Name: c.Name, Side: l.IsSidechain}
			switch c.Type {
			case "text":
				it.Text, it.More = clipText(c.Text, 20000)
			case "tool_use":
				it.Text, it.More = clipText(string(c.Input), 2000)
			case "tool_result":
				it.Text, it.More = clipText(toolResultText(c.Content), 4000)
			default:
				continue // thinking, images
			}
			if strings.TrimSpace(it.Text) == "" && it.Kind == "text" {
				continue
			}
			out = append(out, it)
		}
	})
	return out, nil
}

// housekeepSessions forgets raw transcripts past a year (the bucket's lifecycle rule
// deletes the objects): the index, links and cost stay.
func (s *Service) housekeepSessions(ctx context.Context) error {
	_, err := s.DB.Exec(ctx, `update agent_session set r2_key = null, text = null
		where r2_key is not null and started_at < now() - $1::interval`, seconds(sessionsKept))
	return err
}
