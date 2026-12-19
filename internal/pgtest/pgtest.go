// Package pgtest starts a throwaway PostgreSQL cluster for tests (initdb + postgres
// from PATH, Unix socket only), with the roles the fleet creates: docs owns database
// docs and is a member of docs_read. Tests skip when PostgreSQL isn't installed.
package pgtest

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Start returns a connection string for role docs on database docs.
func Start(t *testing.T) string {
	t.Helper()
	initdb, err := exec.LookPath("initdb")
	if err != nil {
		t.Skip("PostgreSQL (initdb) not in PATH")
	}
	dir := t.TempDir()
	data, sock := filepath.Join(dir, "data"), filepath.Join(dir, "s")
	os.Mkdir(sock, 0o700)
	if out, err := exec.Command(initdb, "-D", data, "-U", "postgres", "--auth=trust", "-E", "UTF8", "--locale=C").CombinedOutput(); err != nil {
		t.Fatalf("initdb: %v\n%s", err, out)
	}
	pg := exec.Command("postgres", "-D", data, "-k", sock, "-c", "listen_addresses=", "-c", "fsync=off")
	if os.Getenv("PGTEST_LOG") != "" {
		pg.Stderr = os.Stderr
	}
	if err := pg.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Process.Signal(os.Interrupt); pg.Wait() })

	admin := fmt.Sprintf("host=%s user=postgres dbname=postgres", sock)
	ctx := context.Background()
	var c *pgx.Conn
	for i := 0; ; i++ {
		if c, err = pgx.Connect(ctx, admin); err == nil {
			break
		}
		if i > 100 {
			t.Fatalf("postgres didn't start: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	defer c.Close(ctx)
	for _, q := range []string{
		"CREATE ROLE docs LOGIN",
		"CREATE ROLE docs_read NOLOGIN",
		"GRANT docs_read TO docs",
		"CREATE DATABASE docs OWNER docs",
	} {
		if _, err := c.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return fmt.Sprintf("host=%s user=docs dbname=docs", sock)
}
