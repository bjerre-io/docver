package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestShares covers share links: writers make and revoke them; with one, anyone
// reads the document and comments as a named guest, without signing in.
func TestShares(t *testing.T) {
	e := setupEnv(t)
	dan := e.token(audience, "dan@example.com", "docs-write", "docs-accept")
	rita := e.token(audience, "rita@example.com", "docs")
	e.want(e.call("POST", "/sets", dan, map[string]any{"kind": "project", "title": "Shop", "slug": "shop"}), 201)

	// Only writers make links, of documents that exist.
	e.want(e.call("POST", "/sets/shop/shares", rita, map[string]any{"path": "spec/design.md"}), 403)
	e.want(e.call("POST", "/sets/shop/shares", dan, map[string]any{"path": "spec/nope.md"}), 404)
	e.want(e.call("POST", "/sets/shop/shares", dan, map[string]any{"path": "spec/design.md", "days": 400}), 400)
	r := e.want(e.call("POST", "/sets/shop/shares", dan, map[string]any{"path": "spec/design.md", "days": 7}), 201)
	tok := r.body["token"].(string)
	id := int64(r.body["id"].(float64))
	if len(tok) < 30 {
		t.Fatalf("token: %q", tok)
	}

	// A guest reads it, with no token at all.
	d := e.want(e.call("GET", "/shared/"+tok, "", nil), 200)
	if d.body["path"] != "spec/design.md" || d.body["set_title"] != "Shop" || !strings.Contains(d.body["content"].(string), "# ") {
		t.Fatalf("shared doc: %s", d.raw)
	}
	e.want(e.call("GET", "/shared/"+tok+"x", "", nil), 404)
	// The rest of the API still needs signing in.
	e.want(e.call("GET", "/sets/shop", "", nil), 401)

	// Guest comments: named, marked as a guest's, on this document only.
	e.want(e.call("POST", "/shared/"+tok+"/comments", "", map[string]any{"name": " ", "body": "Hi"}), 400)
	th := e.want(e.call("POST", "/shared/"+tok+"/comments", "", map[string]any{"name": "Ann  Lee", "quote": "Design", "body": "Unclear.", "path": "spec/overview.md"}), 201)
	if th.body["author"] != "Ann Lee" || th.body["guest"] != true || th.body["via"] != "share" || th.body["path"] != "spec/design.md" {
		t.Fatalf("guest thread: %s", th.raw)
	}
	tid := int64(th.body["id"].(float64))
	e.want(e.call("POST", "/shared/"+tok+"/comments/"+jsonNum(tid)+"/replies", "", map[string]any{"name": "Ann Lee", "body": "Also the title."}), 201)
	// Not a thread on another document.
	other := e.want(e.call("POST", "/sets/shop/comments", dan, map[string]any{"path": "spec/overview.md", "body": "Mine"}), 201)
	e.want(e.call("POST", "/shared/"+tok+"/comments/"+jsonNum(int64(other.body["id"].(float64)))+"/replies", "", map[string]any{"name": "Ann", "body": "x"}), 404)
	// Signed-in readers see the guest's comments; the guest sees the thread.
	var ts struct {
		Threads []struct {
			Author  string
			Replies []struct{ Author string }
		}
	}
	json.Unmarshal([]byte(e.want(e.call("GET", "/shared/"+tok+"/comments", "", nil), 200).raw), &ts)
	if len(ts.Threads) != 1 || ts.Threads[0].Author != "Ann Lee" || len(ts.Threads[0].Replies) != 1 {
		t.Fatalf("guest view: %+v", ts)
	}
	json.Unmarshal([]byte(e.want(e.call("GET", "/comments?set=shop&path=spec/design.md", rita, nil), 200).raw), &ts)
	if len(ts.Threads) != 1 {
		t.Fatalf("reader view: %+v", ts)
	}

	// The list counts comments and never shows tokens; revoking ends the link.
	l := e.want(e.call("GET", "/sets/shop/shares?path=spec/design.md", rita, nil), 200)
	if strings.Contains(l.raw, tok) || !strings.Contains(l.raw, `"comments":2`) {
		t.Fatalf("list: %s", l.raw)
	}
	e.want(e.call("POST", "/shares/"+jsonNum(id)+"/revoke", rita, nil), 403)
	e.want(e.call("POST", "/shares/"+jsonNum(id)+"/revoke", dan, nil), 200)
	e.want(e.call("GET", "/shared/"+tok, "", nil), 404)
	e.want(e.call("POST", "/shared/"+tok+"/comments", "", map[string]any{"name": "Ann", "body": "late"}), 404)
}

func jsonNum(n int64) string { b, _ := json.Marshal(n); return string(b) }
