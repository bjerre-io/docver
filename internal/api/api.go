// Package api is docver's JSON API (api.bjerre.io/docver/api/v1), for the web app
// docver-web. JSON in and out; errors as application/problem+json (RFC 9457) with
// gate, conflict or create members; ETag on reads; Idempotency-Key on POSTs.
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bjerre-io/docver/internal/auth"
	"github.com/bjerre-io/docver/internal/service"
	"github.com/jackc/pgx/v5"
)

type API struct {
	S   *service.Service
	Log *slog.Logger
}

// Handler serves the routes below the prefix (strip it first): /v1/...
// SharedHandler serves share links: no sign-in, the token in the path is the
// permission (one document: read it, read and add comments as a named guest).
func (a *API) SharedHandler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /v1/shared/{token}", func(w http.ResponseWriter, r *http.Request) {
		d, err := a.S.SharedDoc(r.Context(), r.PathValue("token"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("GET /v1/shared/{token}/comments", func(w http.ResponseWriter, r *http.Request) {
		ts, err := a.S.SharedThreads(r.Context(), r.PathValue("token"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"threads": ts})
	})
	m.HandleFunc("POST /v1/shared/{token}/comments", handle(a, 201, func(r *http.Request, in struct {
		Name string `json:"name"`
		service.NewThread
	}) (any, error) {
		return a.S.SharedComment(r.Context(), r.PathValue("token"), in.Name, in.NewThread)
	}))
	m.HandleFunc("POST /v1/shared/{token}/comments/{id}/replies", handle(a, 201, func(r *http.Request, in struct {
		Name string `json:"name"`
		Body string `json:"body"`
	}) (any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return nil, &service.Problem{Status: 400, Title: "Bad request", Detail: "thread id"}
		}
		return a.S.SharedReply(r.Context(), r.PathValue("token"), in.Name, id, service.NewReply{Body: in.Body})
	}))
	// Guests send a name and a comment: no need for more than 64 KiB.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		m.ServeHTTP(w, r)
	})
}

func (a *API) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /v1/sets", a.listSets)
	m.HandleFunc("POST /v1/sets", a.idempotent(a.createSet))
	m.HandleFunc("GET /v1/sets/{set}", a.getSet)
	m.HandleFunc("PATCH /v1/sets/{set}", a.patchSet)
	m.HandleFunc("GET /v1/lookup", a.lookup)
	m.HandleFunc("GET /v1/docs", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		docs, err := a.S.Docs(r.Context(), service.DocQuery{Q: q.Get("q"), Kind: q.Get("kind"), Set: q.Get("set"), Status: q.Get("status"), Stage: q.Get("stage"), Limit: limit})
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"docs": docs})
	})
	m.HandleFunc("GET /v1/sets/{set}/organize", func(w http.ResponseWriter, r *http.Request) {
		plan, err := a.S.OrganizePlan(r.Context(), r.PathValue("set"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, plan)
	})
	m.HandleFunc("POST /v1/sets/{set}/organize", handle(a, 201, func(r *http.Request, in struct {
		Commit string `json:"commit"`
	}) (any, error) {
		return a.S.Organize(r.Context(), who(r), r.PathValue("set"), in.Commit)
	}))
	m.HandleFunc("POST /v1/sets/{set}/change-stage", handle(a, 201, func(r *http.Request, in struct {
		Path  string `json:"path"`
		Stage string `json:"stage"`
	}) (any, error) {
		return a.S.SetChangeStage(r.Context(), who(r), r.PathValue("set"), in.Path, in.Stage)
	}))
	m.HandleFunc("POST /v1/sets/{set}/runs", handle(a, 201, func(r *http.Request, in struct {
		Path   string `json:"path"`
		Result string `json:"result"`
		Note   string `json:"note"`
	}) (any, error) {
		return a.S.RecordRun(r.Context(), who(r), r.PathValue("set"), in.Path, in.Result, in.Note)
	}))
	m.HandleFunc("GET /v1/sets/{set}/coverage", func(w http.ResponseWriter, r *http.Request) {
		c, err := a.S.Coverage(r.Context(), r.PathValue("set"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"spec": c})
	})
	m.HandleFunc("POST /v1/sets/{set}/shares", handle(a, 201, func(r *http.Request, in struct {
		Path string `json:"path"`
		Days int    `json:"days"`
	}) (any, error) {
		return a.S.CreateShare(r.Context(), who(r), r.PathValue("set"), in.Path, in.Days)
	}))
	m.HandleFunc("GET /v1/sets/{set}/shares", func(w http.ResponseWriter, r *http.Request) {
		sh, err := a.S.Shares(r.Context(), r.PathValue("set"), r.URL.Query().Get("path"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"shares": sh})
	})
	m.HandleFunc("POST /v1/shares/{id}/revoke", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			a.fail(w, r, &service.Problem{Status: 400, Title: "Bad request", Detail: "link id"})
			return
		}
		if err := a.S.RevokeShare(r.Context(), who(r), id); err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"revoked": id})
	})
	m.HandleFunc("GET /v1/comments", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		ts, err := a.S.Threads(r.Context(), service.CommentQuery{Set: q.Get("set"), Path: q.Get("path"), Open: q.Get("open") == "true", Limit: limit})
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"threads": ts})
	})
	m.HandleFunc("POST /v1/sets/{set}/comments", a.idempotent(handle(a, 201, func(r *http.Request, in service.NewThread) (any, error) {
		return a.S.StartThread(r.Context(), who(r), r.PathValue("set"), in)
	})))
	m.HandleFunc("POST /v1/comments/{id}/replies", a.idempotent(handle(a, 201, func(r *http.Request, in service.NewReply) (any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return nil, &service.Problem{Status: 400, Title: "Bad request", Detail: "comment id"}
		}
		return a.S.Reply(r.Context(), who(r), id, in)
	})))
	m.HandleFunc("POST /v1/comments/{id}/resolve", handle(a, 200, func(r *http.Request, in struct {
		Resolved *bool `json:"resolved"`
	}) (any, error) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			return nil, &service.Problem{Status: 400, Title: "Bad request", Detail: "comment id"}
		}
		return a.S.Resolve(r.Context(), who(r), id, in.Resolved == nil || *in.Resolved)
	}))
	m.HandleFunc("GET /v1/sets/{set}/backlinks", func(w http.ResponseWriter, r *http.Request) {
		bl, err := a.S.Backlinks(r.Context(), r.PathValue("set"), r.URL.Query().Get("path"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"backlinks": bl})
	})
	// References (docver:<set>/<path>[@<rev>][#<section>]) and sections.
	m.HandleFunc("GET /v1/resolve", func(w http.ResponseWriter, r *http.Request) {
		res, err := a.S.ResolveDocRef(r.Context(), r.URL.Query().Get("ref"), r.URL.Query().Get("sha"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, res)
	})
	m.HandleFunc("GET /v1/sets/{set}/section-diff", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		d, err := a.S.SectionDiff(r.Context(), r.PathValue("set"), q.Get("path"), q.Get("section"), q.Get("base"), q.Get("head"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("GET /v1/sets/{set}/beads", func(w http.ResponseWriter, r *http.Request) {
		f, err := service.BeadFilterFromQuery(r.URL.Query())
		if err != nil {
			a.fail(w, r, err)
			return
		}
		d, err := a.S.SetBeads(r.Context(), r.PathValue("set"), f)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("GET /v1/sets/{set}/beads/graph", func(w http.ResponseWriter, r *http.Request) {
		f, err := service.BeadFilterFromQuery(r.URL.Query())
		if err != nil {
			a.fail(w, r, err)
			return
		}
		g, err := a.S.SetBeadGraph(r.Context(), r.PathValue("set"), f)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, g)
	})
	// The bead gateway: bd for the caller (changes/beads-integration.md, From docver itself).
	m.HandleFunc("GET /v1/sets/{set}/beads/ready", func(w http.ResponseWriter, r *http.Request) {
		d, err := a.S.BeadsReady(r.Context(), r.PathValue("set"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("GET /v1/beads/{database}/{id}/bd", func(w http.ResponseWriter, r *http.Request) {
		d, err := a.S.BeadShow(r.Context(), r.PathValue("database"), r.PathValue("id"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("GET /v1/beads/{database}/{id}/history", func(w http.ResponseWriter, r *http.Request) {
		d, err := a.S.BeadHistory(r.Context(), r.PathValue("database"), r.PathValue("id"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("POST /v1/beads/{database}", a.idempotent(handle(a, 201, func(r *http.Request, in service.BeadNew) (any, error) {
		return a.S.BeadCreate(r.Context(), who(r), r.PathValue("database"), in)
	})))
	m.HandleFunc("PATCH /v1/beads/{database}/{id}", handle(a, 200, func(r *http.Request, in service.BeadChange) (any, error) {
		return a.S.BeadUpdate(r.Context(), who(r), r.PathValue("database"), r.PathValue("id"), in)
	}))
	m.HandleFunc("POST /v1/beads/{database}/{id}/claim", func(w http.ResponseWriter, r *http.Request) {
		d, err := a.S.BeadClaim(r.Context(), who(r), r.PathValue("database"), r.PathValue("id"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("POST /v1/beads/{database}/{id}/close", handle(a, 200, func(r *http.Request, in struct {
		Reason string `json:"reason"`
	}) (any, error) {
		return a.S.BeadClose(r.Context(), who(r), r.PathValue("database"), r.PathValue("id"), in.Reason)
	}))
	m.HandleFunc("GET /v1/beads/prefixes", func(w http.ResponseWriter, r *http.Request) {
		d, err := a.S.BeadPrefixes(r.Context())
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"prefixes": d})
	})
	m.HandleFunc("GET /v1/beads/{database}/{id}", func(w http.ResponseWriter, r *http.Request) {
		d, err := a.S.BeadDetail(r.Context(), r.PathValue("database"), r.PathValue("id"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("GET /v1/beads/{id}", func(w http.ResponseWriter, r *http.Request) {
		d, err := a.S.BeadDocs(r.Context(), r.PathValue("id"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, d)
	})
	// The change signal (changes/live-updates.md, 2): what changed in the set since the
	// cursor; without one, the cursor to start from.
	m.HandleFunc("GET /v1/sets/{set}/events", func(w http.ResponseWriter, r *http.Request) {
		after := int64(-1)
		if v := r.URL.Query().Get("after"); v != "" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n < 0 {
				a.fail(w, r, &service.Problem{Status: 400, Title: "Bad request", Detail: "after: an event id (the cursor)"})
				return
			}
			after = n
		}
		ev, err := a.S.Events(r.Context(), r.PathValue("set"), after)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, ev)
	})
	m.HandleFunc("GET /v1/sets/{set}/timeline", a.timeline)
	m.HandleFunc("GET /v1/sets/{set}/branches", a.branches)
	m.HandleFunc("GET /v1/sets/{set}/tree", a.tree)
	m.HandleFunc("GET /v1/sets/{set}/files/{path...}", a.file)
	m.HandleFunc("GET /v1/sets/{set}/history", a.history)
	m.HandleFunc("GET /v1/sets/{set}/compare/{spec...}", a.compare)
	m.HandleFunc("GET /v1/sets/{set}/changes", a.changes)
	m.HandleFunc("GET /v1/sets/{set}/changes/{n}", a.change)
	m.HandleFunc("GET /v1/changes", a.changesAcross)

	// Drafts (the caller's own). branch and path are query parameters: both may hold /.
	m.HandleFunc("GET /v1/sets/{set}/drafts", func(w http.ResponseWriter, r *http.Request) {
		d, err := a.S.Drafts(r.Context(), who(r), r.PathValue("set"), r.URL.Query().Get("branch"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("GET /v1/sets/{set}/drafts/file", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		d, err := a.S.GetDraft(r.Context(), who(r), r.PathValue("set"), q.Get("branch"), q.Get("path"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf(`"%d"`, d.Version))
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("PUT /v1/sets/{set}/drafts/file", func(w http.ResponseWriter, r *http.Request) {
		var in service.DraftSave
		if err := decode(r, &in); err != nil {
			a.fail(w, r, err)
			return
		}
		q := r.URL.Query()
		d, err := a.S.SaveDraft(r.Context(), who(r), r.PathValue("set"), q.Get("branch"), q.Get("path"), r.Header.Get("If-Match"), in)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		w.Header().Set("ETag", fmt.Sprintf(`"%d"`, d.Version))
		d.Content = nil // the editor has it
		writeJSON(w, r, 200, d)
	})
	m.HandleFunc("DELETE /v1/sets/{set}/drafts/file", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if err := a.S.DiscardDraft(r.Context(), who(r), r.PathValue("set"), q.Get("branch"), q.Get("path")); err != nil {
			a.fail(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	m.HandleFunc("POST /v1/sets/{set}/drafts/commit", a.idempotent(handle(a, 201, func(r *http.Request, in service.DraftCommit) (any, error) {
		return a.S.CommitDrafts(r.Context(), who(r), r.PathValue("set"), in)
	})))

	// Images: the body is the image itself.
	m.HandleFunc("POST /v1/assets", func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(io.LimitReader(r.Body, 10<<20+1))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		as, err := a.S.Upload(r.Context(), who(r), data, r.Header.Get("Content-Type"), r.URL.Query().Get("alt"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 201, as)
	})
	// Personal tokens (for the plugin's SessionEnd hook), managed signed in.
	m.HandleFunc("GET /v1/tokens", func(w http.ResponseWriter, r *http.Request) {
		ts, err := a.S.Tokens(r.Context(), who(r))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"tokens": ts})
	})
	m.HandleFunc("POST /v1/tokens", handle(a, 201, func(r *http.Request, in struct {
		Name string `json:"name"`
	}) (any, error) {
		return a.S.CreateToken(r.Context(), who(r), in.Name)
	}))
	m.HandleFunc("POST /v1/tokens/{id}/revoke", func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err == nil {
			err = a.S.RevokeToken(r.Context(), who(r), id)
		} else {
			err = &service.Problem{Status: 400, Title: "Bad request", Detail: "token id"}
		}
		if err != nil {
			a.fail(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	m.HandleFunc("GET /v1/assets/{sha}", func(w http.ResponseWriter, r *http.Request) {
		as, err := a.S.GetAsset(r.Context(), r.PathValue("sha"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, as)
	})

	// Writes. Every POST takes an Idempotency-Key.
	m.HandleFunc("POST /v1/sets/{set}/branches", a.idempotent(handle(a, 201, func(r *http.Request, in service.NewBranch) (any, error) {
		return a.S.StartBranch(r.Context(), who(r), r.PathValue("set"), in)
	})))
	m.HandleFunc("POST /v1/sets/{set}/branches/{branch...}", a.idempotent(a.branchAction))
	m.HandleFunc("POST /v1/sets/{set}/commits", a.idempotent(handle(a, 201, func(r *http.Request, in service.NewCommit) (any, error) {
		return a.S.Commit(r.Context(), who(r), r.PathValue("set"), in)
	})))
	m.HandleFunc("POST /v1/sets/{set}/changes", a.idempotent(handle(a, 201, func(r *http.Request, in service.NewChange) (any, error) {
		return a.S.OpenChange(r.Context(), who(r), r.PathValue("set"), in)
	})))
	m.HandleFunc("POST /v1/sets/{set}/changes/{n}/rounds", a.idempotent(handle(a, 201, func(r *http.Request, in struct {
		Note string `json:"note"`
	}) (any, error) {
		n, err := changeNumber(r)
		if err != nil {
			return nil, err
		}
		return a.S.SubmitRound(r.Context(), who(r), r.PathValue("set"), n, in.Note)
	})))
	m.HandleFunc("POST /v1/sets/{set}/changes/{n}/comments", a.idempotent(handle(a, 201, func(r *http.Request, in service.NewComment) (any, error) {
		n, err := changeNumber(r)
		if err != nil {
			return nil, err
		}
		return a.S.AddComment(r.Context(), who(r), r.PathValue("set"), n, in)
	})))
	m.HandleFunc("POST /v1/sets/{set}/changes/{n}/reviews", a.idempotent(handle(a, 201, func(r *http.Request, in service.NewReview) (any, error) {
		n, err := changeNumber(r)
		if err != nil {
			return nil, err
		}
		return a.S.Review(r.Context(), who(r), r.PathValue("set"), n, in)
	})))
	m.HandleFunc("POST /v1/sets/{set}/changes/{n}/accept", a.idempotent(handle(a, 200, func(r *http.Request, in service.AcceptRequest) (any, error) {
		n, err := changeNumber(r)
		if err != nil {
			return nil, err
		}
		return a.S.Accept(r.Context(), who(r), r.PathValue("set"), n, in)
	})))
	m.HandleFunc("POST /v1/sets/{set}/changes/{n}/abandon", a.idempotent(handle(a, 200, func(r *http.Request, in struct {
		Reason string `json:"reason"`
	}) (any, error) {
		n, err := changeNumber(r)
		if err != nil {
			return nil, err
		}
		return a.S.Abandon(r.Context(), who(r), r.PathValue("set"), n, in.Reason)
	})))
	m.HandleFunc("POST /v1/sets/{set}/stages", a.idempotent(handle(a, 201, func(r *http.Request, in service.StageRequest) (any, error) {
		return a.S.SetStage(r.Context(), who(r), r.PathValue("set"), in)
	})))
	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, &service.Problem{Status: 404, Title: "Not found", Detail: "no such route"})
	})
	return m
}

func writeProblem(w http.ResponseWriter, p *service.Problem) {
	body := map[string]any{"title": p.Title, "status": p.Status, "detail": p.Detail}
	for k, v := range p.Extra {
		body[k] = v
	}
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	json.NewEncoder(w).Encode(body)
}

func (a *API) fail(w http.ResponseWriter, r *http.Request, err error) {
	var p *service.Problem
	if errors.As(err, &p) {
		writeProblem(w, p)
		return
	}
	if errors.Is(err, context.Canceled) {
		return
	}
	a.Log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	writeProblem(w, &service.Problem{Status: 500, Title: "Internal error", Detail: "the request failed; see docver's log"})
}

// writeJSON sends v with an ETag; a matching If-None-Match gets 304.
func writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		writeProblem(w, &service.Problem{Status: 500, Title: "Internal error", Detail: err.Error()})
		return
	}
	// A handler may have set its own ETag (a draft's version, for If-Match).
	etag := w.Header().Get("ETag")
	if etag == "" {
		sum := sha256.Sum256(b)
		etag = `"` + hex.EncodeToString(sum[:12]) + `"`
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	if r.Method == http.MethodGet && r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(b)
	w.Write([]byte("\n"))
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 8<<20)) // a commit may carry 5 MB of files, JSON-escaped
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return &service.Problem{Status: 400, Title: "Bad request", Detail: "body: " + err.Error()}
	}
	return nil
}

func intParam(r *http.Request, k string) (int, error) {
	v := r.URL.Query().Get(k)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, &service.Problem{Status: 400, Title: "Bad request", Detail: k + " must be a positive number"}
	}
	return n, nil
}

// recorder captures a response so idempotent POSTs can replay it.
type recorder struct {
	http.ResponseWriter
	status int
	body   []byte
}

func (r *recorder) WriteHeader(s int) { r.status = s; r.ResponseWriter.WriteHeader(s) }
func (r *recorder) Write(b []byte) (int, error) {
	r.body = append(r.body, b...)
	return r.ResponseWriter.Write(b)
}

// idempotent replays the stored response of an earlier POST with the same
// Idempotency-Key (per user, 24 h). Only successful responses are stored, so a
// request that failed can be retried with the same key.
func (a *API) idempotent(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		who := auth.FromContext(r.Context())
		if key == "" || who == nil {
			next(w, r)
			return
		}
		if len(key) > 200 {
			writeProblem(w, &service.Problem{Status: 400, Title: "Bad request", Detail: "Idempotency-Key is too long"})
			return
		}
		k := who.Subject + ":" + key
		db := a.S.DB
		db.Exec(r.Context(), `delete from idempotency where at < now() - interval '24 hours'`)
		var status int
		var body []byte
		err := db.QueryRow(r.Context(), `select status, response from idempotency where key = $1`, k).Scan(&status, &body)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Idempotent-Replayed", "true")
			w.WriteHeader(status)
			w.Write(body)
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			a.fail(w, r, err)
			return
		}
		rec := &recorder{ResponseWriter: w, status: 200}
		next(rec, r)
		if rec.status/100 == 2 && json.Valid(rec.body) {
			if _, err := db.Exec(context.WithoutCancel(r.Context()), `insert into idempotency (key, status, response) values ($1, $2, $3) on conflict do nothing`, k, rec.status, rec.body); err != nil {
				a.Log.Error("idempotency record", "err", err)
			}
		}
	}
}

func who(r *http.Request) *auth.Who { return auth.FromContext(r.Context()) }

// handle decodes the body into T, calls the service and writes the result.
func handle[T any](a *API, status int, call func(r *http.Request, in T) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var in T
		if err := decode(r, &in); err != nil {
			a.fail(w, r, err)
			return
		}
		out, err := call(r, in)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, status, out)
	}
}

func changeNumber(r *http.Request) (int, error) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n <= 0 {
		return 0, &service.Problem{Status: 400, Title: "Bad request", Detail: "change number"}
	}
	return n, nil
}

// branchAction is POST /sets/{set}/branches/{branch}/update (branch names have a /).
func (a *API) branchAction(w http.ResponseWriter, r *http.Request) {
	branch, ok := strings.CutSuffix(r.PathValue("branch"), "/update")
	if !ok {
		writeProblem(w, &service.Problem{Status: 404, Title: "Not found", Detail: "POST /sets/{set}/branches/{branch}/update"})
		return
	}
	var in struct {
		Style string `json:"style"`
	}
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			a.fail(w, r, err)
			return
		}
	}
	c, err := a.S.UpdateBranch(r.Context(), who(r), r.PathValue("set"), branch, in.Style)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, c)
}

func (a *API) listSets(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := service.Filter{Kind: q.Get("kind"), Stage: q.Get("stage"), Q: q.Get("q")}
	var err error
	if f.Design, err = intParam(r, "design"); err != nil {
		a.fail(w, r, err)
		return
	}
	if f.Devlog, err = intParam(r, "devlog"); err != nil {
		a.fail(w, r, err)
		return
	}
	if f.Limit, err = intParam(r, "limit"); err != nil {
		a.fail(w, r, err)
		return
	}
	c, err := intParam(r, "cursor")
	if err != nil {
		a.fail(w, r, err)
		return
	}
	f.Cursor = int64(c)
	page, err := a.S.ListSets(r.Context(), f)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, page)
}

func (a *API) createSet(w http.ResponseWriter, r *http.Request) {
	var in service.NewSet
	if err := decode(r, &in); err != nil {
		a.fail(w, r, err)
		return
	}
	st, err := a.S.CreateSet(r.Context(), who(r), in)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	w.Header().Set("Location", "v1/sets/"+st.Slug)
	writeJSON(w, r, http.StatusCreated, st)
}

func (a *API) getSet(w http.ResponseWriter, r *http.Request) {
	st, err := a.S.GetSet(r.Context(), r.PathValue("set"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, st)
}

func (a *API) patchSet(w http.ResponseWriter, r *http.Request) {
	var p service.SetPatch
	if err := decode(r, &p); err != nil {
		a.fail(w, r, err)
		return
	}
	// If-Match, when sent, must be the set's current ETag.
	if im := r.Header.Get("If-Match"); im != "" {
		cur, err := a.S.GetSet(r.Context(), r.PathValue("set"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		b, _ := json.Marshal(cur)
		sum := sha256.Sum256(b)
		if im != `"`+hex.EncodeToString(sum[:12])+`"` {
			writeProblem(w, &service.Problem{Status: 412, Title: "Precondition failed", Detail: "the set changed since you read it", Extra: map[string]any{"conflict": "etag"}})
			return
		}
	}
	st, err := a.S.PatchSet(r.Context(), who(r), r.PathValue("set"), p)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, st)
}

func (a *API) lookup(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	kind, val := "design", q.Get("design")
	if val == "" {
		kind, val = "devlog", q.Get("devlog")
	}
	n, err := strconv.Atoi(val)
	if err != nil {
		writeProblem(w, &service.Problem{Status: 400, Title: "Bad request", Detail: "give ?design=<n> or ?devlog=<n>"})
		return
	}
	sets, err := a.S.Lookup(r.Context(), kind, n)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, map[string]any{"sets": sets})
}

func (a *API) timeline(w http.ResponseWriter, r *http.Request) {
	ev, err := a.S.Timeline(r.Context(), r.PathValue("set"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, map[string]any{"events": ev})
}

func (a *API) branches(w http.ResponseWriter, r *http.Request) {
	bs, err := a.S.Branches(r.Context(), r.PathValue("set"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, map[string]any{"branches": bs})
}

func (a *API) tree(w http.ResponseWriter, r *http.Request) {
	t, err := a.S.Tree(r.Context(), r.PathValue("set"), r.URL.Query().Get("ref"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, t)
}

func (a *API) file(w http.ResponseWriter, r *http.Request) {
	if sec := r.URL.Query().Get("section"); sec != "" {
		sr, err := a.S.ReadSection(r.Context(), r.PathValue("set"), r.PathValue("path"), r.URL.Query().Get("ref"), sec)
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, sr)
		return
	}
	f, err := a.S.File(r.Context(), r.PathValue("set"), r.PathValue("path"), r.URL.Query().Get("ref"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, f)
}

func (a *API) history(w http.ResponseWriter, r *http.Request) {
	limit, err := intParam(r, "limit")
	if err != nil {
		a.fail(w, r, err)
		return
	}
	h, err := a.S.History(r.Context(), r.PathValue("set"), r.URL.Query().Get("ref"), r.URL.Query().Get("path"), limit)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, map[string]any{"commits": h})
}

func (a *API) compare(w http.ResponseWriter, r *http.Request) {
	base, head, ok := strings.Cut(r.PathValue("spec"), "...")
	if !ok || base == "" || head == "" {
		writeProblem(w, &service.Problem{Status: 400, Title: "Bad request", Detail: "compare/<base>...<head>"})
		return
	}
	c, err := a.S.Compare(r.Context(), r.PathValue("set"), base, head, r.URL.Query().Get("content") != "false")
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, c)
}

func (a *API) changes(w http.ResponseWriter, r *http.Request) {
	cs, err := a.S.Changes(r.Context(), r.PathValue("set"), r.URL.Query().Get("state"))
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, map[string]any{"changes": cs})
}

func (a *API) change(w http.ResponseWriter, r *http.Request) {
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil {
		writeProblem(w, &service.Problem{Status: 400, Title: "Bad request", Detail: "change number"})
		return
	}
	c, err := a.S.GetChange(r.Context(), r.PathValue("set"), n)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, c)
}

func (a *API) changesAcross(w http.ResponseWriter, r *http.Request) {
	by := ""
	if r.URL.Query().Get("mine") == "true" {
		by = who(r).Username
	}
	cs, err := a.S.ChangesAcross(r.Context(), r.URL.Query().Get("state"), by)
	if err != nil {
		a.fail(w, r, err)
		return
	}
	writeJSON(w, r, 200, map[string]any{"changes": cs})
}

// Hook is the webhook listener's handler (port 8107): Forgejo's deliveries, signed with
// the secret Setup gave Forgejo (X-Forgejo-Signature: hex HMAC-SHA256 of the body).
func Hook(s *service.Service, log *slog.Logger, verify func(body []byte, sig string) bool) http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /hook", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil {
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		sig := r.Header.Get("X-Forgejo-Signature")
		if sig == "" {
			sig = r.Header.Get("X-Gitea-Signature")
		}
		if !verify(body, sig) {
			log.Warn("webhook with a bad signature", "remote", r.RemoteAddr)
			http.Error(w, "bad signature", http.StatusUnauthorized)
			return
		}
		event := r.Header.Get("X-Forgejo-Event")
		if event == "" {
			event = r.Header.Get("X-Gitea-Event")
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		log.Debug("webhook", "event", event, "bytes", len(body))
		if err := s.Hook(ctx, event, body); err != nil {
			log.Error("webhook", "event", event, "err", err)
			http.Error(w, "failed", http.StatusInternalServerError)
			return
		}
		fmt.Fprintln(w, "ok")
	})
	return m
}
