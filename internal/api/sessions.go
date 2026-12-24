package api

import (
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/bjerre-io/docver/internal/auth"
	"github.com/bjerre-io/docver/internal/service"
)

// SessionsHandler serves /v1/sessions (changes/agent-runs.md, 4. Transcripts). The
// api-auth Worker lets this path through, because the plugin's SessionEnd hook signs
// in with a personal token (dvp_…), which only docver can check; a Rauthy access
// token (the web app's) works as on the rest of the API.
func (a *API) SessionsHandler(rauthy func(token string) (*auth.Who, error)) http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("POST /v1/sessions", handle(a, 200, func(r *http.Request, in service.SessionIn) (any, error) {
		return a.S.PutSession(r.Context(), who(r), in)
	}))
	m.HandleFunc("PUT /v1/sessions/{id}/transcript", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(io.LimitReader(r.Body, 128<<20+1))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		if len(body) > 128<<20 {
			a.fail(w, r, &service.Problem{Status: 413, Title: "Too large", Detail: "at most 128 MiB gzipped"})
			return
		}
		if err := a.S.PutTranscript(r.Context(), who(r), r.PathValue("id"), body); err != nil {
			a.fail(w, r, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	m.HandleFunc("GET /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		ss, err := a.S.Sessions(r.Context(), who(r), service.SessionQuery{
			Database: q.Get("database"), Bead: q.Get("bead"), Q: q.Get("q"), Repo: q.Get("repo"), Limit: limit})
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"sessions": ss})
	})
	m.HandleFunc("GET /v1/sessions/costs", func(w http.ResponseWriter, r *http.Request) {
		cs, err := a.S.BeadCosts(r.Context(), who(r), r.URL.Query().Get("database"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, map[string]any{"beads": cs})
	})
	m.HandleFunc("GET /v1/sessions/{id}", func(w http.ResponseWriter, r *http.Request) {
		x, err := a.S.GetSession(r.Context(), who(r), r.PathValue("id"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		writeJSON(w, r, 200, x)
	})
	m.HandleFunc("GET /v1/sessions/{id}/transcript", func(w http.ResponseWriter, r *http.Request) {
		items, err := a.S.Transcript(r.Context(), who(r), r.PathValue("id"))
		if err != nil {
			a.fail(w, r, err)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		writeJSON(w, r, 200, map[string]any{"items": items})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		var c *auth.Who
		var err error
		switch {
		case !ok || tok == "":
			err = errMissing
		case service.IsPersonalToken(tok):
			c, err = a.S.TokenWho(r.Context(), tok, "sessions")
		default:
			c, err = rauthy(tok)
		}
		if err != nil {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			writeProblem(w, &service.Problem{Status: 401, Title: "Unauthorized", Detail: "a personal token or a Rauthy access token"})
			return
		}
		m.ServeHTTP(w, r.WithContext(auth.WithWho(r.Context(), c)))
	})
}

var errMissing = &service.Problem{Status: 401, Title: "Unauthorized", Detail: "missing bearer token"}
