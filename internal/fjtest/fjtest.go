// Package fjtest starts a throwaway Forgejo for tests (forgejo and git from PATH,
// SQLite, loopback): an admin bot "docver" with a token, and users "dan" and "eve"
// (not admins), as Rauthy sign-in would make them. Tests skip when forgejo isn't
// installed.
package fjtest

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type Forgejo struct {
	URL      string // http://127.0.0.1:<port>
	Token    string // the bot's
	dir      string
	config   string
	forgejo  string
	adminTok map[string]string
}

// BotScopes are the scopes of the bot's token, as the fleet's docver-token unit makes it.
const BotScopes = "write:admin,write:issue,write:organization,write:repository,write:user"

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func Start(t *testing.T) *Forgejo {
	t.Helper()
	bin, err := exec.LookPath("forgejo")
	if err != nil {
		t.Skip("forgejo not in PATH")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not in PATH")
	}
	dir := t.TempDir()
	port := freePort(t)
	f := &Forgejo{URL: fmt.Sprintf("http://127.0.0.1:%d", port), dir: dir, forgejo: bin, config: filepath.Join(dir, "app.ini")}
	ini := fmt.Sprintf(`APP_NAME = test
RUN_MODE = prod
WORK_PATH = %[1]s
[server]
HTTP_ADDR = 127.0.0.1
HTTP_PORT = %[2]d
ROOT_URL = %[3]s/
DISABLE_SSH = true
OFFLINE_MODE = true
LFS_START_SERVER = false
[database]
DB_TYPE = sqlite3
PATH = %[1]s/forgejo.db
[security]
INSTALL_LOCK = true
[service]
DISABLE_REGISTRATION = true
REQUIRE_SIGNIN_VIEW = true
[repository]
ROOT = %[1]s/repos
DEFAULT_BRANCH = main
[webhook]
ALLOWED_HOST_LIST = loopback
DELIVER_TIMEOUT = 10
[mailer]
ENABLED = false
[actions]
ENABLED = false
[packages]
ENABLED = false
[indexer]
REPO_INDEXER_ENABLED = false
[cron.update_checker]
ENABLED = false
[log]
MODE = console
LEVEL = warn
`, dir, port, f.URL)
	if err := os.WriteFile(f.config, []byte(ini), 0o600); err != nil {
		t.Fatal(err)
	}
	f.run(t, "migrate")
	f.run(t, "admin", "user", "create", "--username", "docver", "--email", "docver@example.com", "--admin", "--password", "bot-pass-123456", "--must-change-password=false")
	f.run(t, "admin", "user", "create", "--username", "dan", "--email", "dan@example.com", "--password", "dan-pass-123456", "--must-change-password=false")
	f.run(t, "admin", "user", "create", "--username", "eve", "--email", "eve@example.com", "--password", "eve-pass-123456", "--must-change-password=false")
	f.Token = strings.TrimSpace(f.run(t, "admin", "user", "generate-access-token", "--username", "docver", "--token-name", "docver", "--scopes", BotScopes, "--raw"))

	web := exec.Command(bin, "web", "--config", f.config, "--work-path", dir)
	web.Dir = dir
	web.Env = f.env()
	var logBuf bytes.Buffer
	web.Stdout, web.Stderr = &logBuf, &logBuf
	if os.Getenv("FJTEST_LOG") != "" {
		web.Stdout, web.Stderr = os.Stderr, os.Stderr
	}
	if err := web.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		web.Process.Signal(os.Interrupt)
		done := make(chan struct{})
		go func() { web.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			web.Process.Kill()
		}
		if t.Failed() && os.Getenv("FJTEST_LOG") == "" {
			t.Logf("forgejo log:\n%s", logBuf.String())
		}
	})
	for i := 0; ; i++ {
		resp, err := http.Get(f.URL + "/api/healthz")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
		if i > 300 {
			t.Fatalf("forgejo didn't start: %v\n%s", err, logBuf.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
	return f
}

func (f *Forgejo) env() []string {
	return append(os.Environ(), "HOME="+f.dir, "FORGEJO_WORK_DIR="+f.dir, "GITEA_WORK_DIR="+f.dir,
		"GIT_CONFIG_NOSYSTEM=1")
}

func (f *Forgejo) run(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command(f.forgejo, append(args, "--config", f.config, "--work-path", f.dir)...)
	cmd.Dir = f.dir
	cmd.Env = f.env()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("forgejo %s: %v\n%s%s", strings.Join(args, " "), err, out.String(), errb.String())
	}
	return out.String()
}

// UserToken makes a token for a user (all scopes), for acting as them directly.
func (f *Forgejo) UserToken(t *testing.T, user string) string {
	t.Helper()
	return strings.TrimSpace(f.run(t, "admin", "user", "generate-access-token", "--username", user, "--token-name", fmt.Sprintf("t%d", time.Now().UnixNano()), "--scopes", "all", "--raw"))
}

// Git runs git in dir with an identity.
func Git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// GitFails runs git and returns its output, failing the test if it succeeds.
func GitFails(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("git %s succeeded, want a failure\n%s", strings.Join(args, " "), out)
	}
	return string(out)
}
