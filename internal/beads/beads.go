// Package beads reads beads (bd) from the fleet's Dolt server: the head of each
// database with one SQL query, the issues with `bd --readonly` in a workspace per
// database (changes/beads-integration.md, How docver reads beads). bd's JSON is the
// contract; docver never reads beads' tables itself.
package beads

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Config says where the Dolt server is and how docver signs in.
type Config struct {
	Bin       string   // bd
	Dir       string   // workspaces: <Dir>/<database>/.beads
	Host      string   // the Dolt server
	Port      int      // 3307
	User      string   // docver
	Password  string   // from a credential file, never on a command line
	Databases []string // the databases docver reads
}

// Issue is a bead as `bd list --json` gives it (the fields docver uses).
type Issue struct {
	ID           string          `json:"id"`
	Title        string          `json:"title"`
	Description  string          `json:"description"`
	Acceptance   string          `json:"acceptance_criteria"`
	Status       string          `json:"status"`
	Priority     *int            `json:"priority"`
	IssueType    string          `json:"issue_type"`
	Assignee     string          `json:"assignee"`
	Labels       []string        `json:"labels"`
	Parent       string          `json:"parent"`
	SpecID       string          `json:"spec_id"`
	ExternalRef  string          `json:"external_ref"`
	Estimate     *int            `json:"estimated_minutes"`
	CreatedAt    time.Time       `json:"created_at"`
	UpdatedAt    time.Time       `json:"updated_at"`
	ClosedAt     *time.Time      `json:"closed_at"`
	CloseReason  string          `json:"close_reason"`
	Metadata     json.RawMessage `json:"metadata"`
	Dependencies []Dependency    `json:"dependencies"`
}

// Dependency is an edge as `bd list --json` gives it: the issue depends on
// DependsOnID (blocks, parent-child, discovered-from, related, ...).
type Dependency struct {
	DependsOnID string `json:"depends_on_id"`
	Type        string `json:"type"`
}

// Comment is a comment on a bead, as `bd show --include-comments` gives it.
type Comment struct {
	Author    string    `json:"author"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"created_at"`
}

// Shown is what `bd show` adds to the cached bead: the long, often-changing text.
type Shown struct {
	Description string    `json:"description"`
	Acceptance  string    `json:"acceptance_criteria"`
	Notes       string    `json:"notes"`
	Design      string    `json:"design"`
	Comments    []Comment `json:"comments"`
}

// Meta is what docver reads from a bead's metadata.
type Meta struct {
	SHA     string   `json:"docver_sha"`
	Item    string   `json:"docver_item"`
	Comment string   `json:"docver_comment"`
	Refs    []string `json:"docver_refs"`
}

// Meta decodes the docver keys of the bead's metadata; others are ignored.
func (i Issue) Meta() Meta {
	var m Meta
	if len(i.Metadata) > 0 {
		_ = json.Unmarshal(i.Metadata, &m)
	}
	return m
}

// Client reads beads. Safe for concurrent use.
type Client struct {
	cfg Config
	mu  sync.Mutex
	dbs map[string]*sql.DB
}

var (
	dbName = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
	beadID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

func New(cfg Config) (*Client, error) {
	if cfg.Bin == "" {
		cfg.Bin = "bd"
	}
	if cfg.Port == 0 {
		cfg.Port = 3307
	}
	for _, d := range cfg.Databases {
		if !dbName.MatchString(d) {
			return nil, fmt.Errorf("beads database %q: letters, digits and _ only", d)
		}
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	c := &Client{cfg: cfg, dbs: map[string]*sql.DB{}}
	// bd reads the password from this file (INI, one section per server).
	cred := fmt.Sprintf("[%s]\npassword = %s\n", c.addr(), cfg.Password)
	if err := os.WriteFile(c.credFile(), []byte(cred), 0o600); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Client) Databases() []string { return c.cfg.Databases }

// Existing is the databases on the server, without Dolt's and MySQL's own.
func (c *Client) Existing(ctx context.Context) (map[string]bool, error) {
	d, err := c.db("")
	if err != nil {
		return nil, err
	}
	rows, err := d.QueryContext(ctx, `show databases`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		switch n {
		case "information_schema", "mysql", "performance_schema", "sys":
		default:
			have[n] = true
		}
	}
	return have, rows.Err()
}
func (c *Client) addr() string     { return fmt.Sprintf("%s:%d", c.cfg.Host, c.cfg.Port) }
func (c *Client) credFile() string { return filepath.Join(c.cfg.Dir, "credentials") }

func (c *Client) db(name string) (*sql.DB, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d, ok := c.dbs[name]; ok {
		return d, nil
	}
	mc := mysql.NewConfig()
	mc.User, mc.Passwd, mc.Net, mc.Addr, mc.DBName = c.cfg.User, c.cfg.Password, "tcp", c.addr(), name
	mc.Timeout, mc.ReadTimeout = 5*time.Second, 10*time.Second
	conn, err := mysql.NewConnector(mc)
	if err != nil {
		return nil, err
	}
	d := sql.OpenDB(conn)
	d.SetMaxOpenConns(2)
	d.SetConnMaxIdleTime(time.Minute)
	c.dbs[name] = d
	return d, nil
}

// Head is the database's Dolt head: beads commits on every write, so a new head
// means something changed.
func (c *Client) Head(ctx context.Context, database string) (string, error) {
	d, err := c.db(database)
	if err != nil {
		return "", err
	}
	var h string
	err = d.QueryRowContext(ctx, `select hashof('HEAD')`).Scan(&h)
	return h, err
}

func (c *Client) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, d := range c.dbs {
		d.Close()
	}
}

// run runs bd in a directory with docver's environment: its own HOME, the
// credentials file, no telemetry.
func (c *Client) run(ctx context.Context, dir string, extraEnv []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.cfg.Bin, args...)
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second // a child bd leaves behind mustn't hold the output open
	cmd.Env = append([]string{
		"HOME=" + c.cfg.Dir,
		"PATH=" + os.Getenv("PATH"),
		"BEADS_CREDENTIALS_FILE=" + c.credFile(),
		"NO_COLOR=1",
	}, extraEnv...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if i := strings.LastIndex(msg, "\nError:"); i >= 0 {
			msg = msg[i+1:]
		}
		return nil, fmt.Errorf("bd %s: %w: %s", args[0], err, msg)
	}
	return out.Bytes(), nil
}

// Initialized says whether bd has set the database up (its issues table exists).
// docver never initializes a database itself: bd init on an empty one would give
// it docver's placeholder prefix.
func (c *Client) Initialized(ctx context.Context, database string) (bool, error) {
	d, err := c.db("")
	if err != nil {
		return false, err
	}
	var n int
	err = d.QueryRowContext(ctx, `select count(*) from information_schema.tables where table_schema = ? and table_name = 'issues'`, database).Scan(&n)
	return n > 0, err
}

// workspace makes the database's workspace the first time: `bd init --server
// --external` against the existing, initialized database (whose prefix it keeps),
// without hooks or agent files.
func (c *Client) workspace(ctx context.Context, database string) (string, error) {
	if !dbName.MatchString(database) {
		return "", fmt.Errorf("beads database %q: letters, digits and _ only", database)
	}
	dir := filepath.Join(c.cfg.Dir, database)
	if _, err := os.Stat(filepath.Join(dir, ".beads", "metadata.json")); err == nil {
		return dir, nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// bd init takes the password from the environment, not the credentials file.
	_, err := c.run(ctx, dir, []string{"BEADS_DOLT_PASSWORD=" + c.cfg.Password},
		"init", "--server", "--external", "--server-host", c.cfg.Host,
		"--server-port", strconv.Itoa(c.cfg.Port), "--server-user", c.cfg.User,
		"--database", database, "--prefix", "x", "--quiet", "--skip-agents", "--skip-hooks")
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

// ErrNotInitialized: bd hasn't set the database up yet; it has no beads.
var ErrNotInitialized = fmt.Errorf("beads: database not initialized by bd yet")

// Prepare makes the database's workspace if it isn't there: bd init writes to the
// database, so do it before reading the head. A database bd hasn't initialized
// gives ErrNotInitialized and is left alone.
func (c *Client) Prepare(ctx context.Context, database string) error {
	if !dbName.MatchString(database) {
		return fmt.Errorf("beads database %q: letters, digits and _ only", database)
	}
	if _, err := os.Stat(filepath.Join(c.cfg.Dir, database, ".beads", "metadata.json")); err == nil {
		return nil
	}
	ok, err := c.Initialized(ctx, database)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotInitialized
	}
	_, err = c.workspace(ctx, database)
	return err
}

// Prefix is the database's issue prefix, from bd's config.
func (c *Client) Prefix(ctx context.Context, database string) (string, error) {
	dir, err := c.workspace(ctx, database)
	if err != nil {
		return "", err
	}
	out, err := c.run(ctx, dir, nil, "--readonly", "config", "get", "issue_prefix", "--json")
	if err != nil {
		return "", err
	}
	var v struct {
		Value string `json:"value"`
	}
	if err := json.Unmarshal(jsonPart(out), &v); err != nil {
		return "", fmt.Errorf("bd config get: unexpected output: %w", err)
	}
	return v.Value, nil
}

// Show is a bead's notes, design and comments from `bd show`: not cached, since
// they are long and change often.
func (c *Client) Show(ctx context.Context, database, id string) (*Shown, error) {
	if !beadID.MatchString(id) {
		return nil, fmt.Errorf("bead id %q: letters, digits, '.', '_' and '-'", id)
	}
	dir, err := c.workspace(ctx, database)
	if err != nil {
		return nil, err
	}
	out, err := c.run(ctx, dir, nil, "--readonly", "show", id, "--json", "--include-comments")
	if err != nil {
		return nil, err
	}
	var is []Shown
	if err := json.Unmarshal(jsonPart(out), &is); err != nil || len(is) == 0 {
		return nil, fmt.Errorf("bd show: unexpected output: %v", err)
	}
	return &is[0], nil
}

// List is every bead in the database, open and closed.
func (c *Client) List(ctx context.Context, database string) ([]Issue, error) {
	dir, err := c.workspace(ctx, database)
	if err != nil {
		return nil, err
	}
	out, err := c.run(ctx, dir, nil, "--readonly", "list", "--all", "--json", "--limit", "0")
	if err != nil {
		return nil, err
	}
	var is []Issue
	if err := json.Unmarshal(jsonPart(out), &is); err != nil {
		return nil, fmt.Errorf("bd list: unexpected output: %w", err)
	}
	return is, nil
}

// Ready is the ids `bd ready` gives: docver never decides readiness itself.
func (c *Client) Ready(ctx context.Context, database string) (map[string]bool, error) {
	dir, err := c.workspace(ctx, database)
	if err != nil {
		return nil, err
	}
	out, err := c.run(ctx, dir, nil, "--readonly", "ready", "--json", "--limit", "0")
	if err != nil {
		return nil, err
	}
	var is []Issue
	if err := json.Unmarshal(jsonPart(out), &is); err != nil {
		return nil, fmt.Errorf("bd ready: unexpected output: %w", err)
	}
	ready := map[string]bool{}
	for _, i := range is {
		ready[i.ID] = true
	}
	return ready, nil
}

// Version is `bd version`'s number.
func (c *Client) Version(ctx context.Context) (string, error) {
	out, err := c.run(ctx, c.cfg.Dir, nil, "version")
	if err != nil {
		return "", err
	}
	f := strings.Fields(string(out))
	if len(f) >= 3 {
		return f[2], nil
	}
	return strings.TrimSpace(string(out)), nil
}

// jsonPart skips anything bd prints before the JSON (warnings go to stderr, but be safe).
func jsonPart(b []byte) []byte {
	if i := bytes.IndexAny(b, "[{"); i > 0 {
		return b[i:]
	}
	return b
}
