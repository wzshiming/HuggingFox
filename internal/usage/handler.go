package usage

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/gorilla/mux"
	"github.com/matrixhub-ai/hfd/pkg/repository"
)

var pluralType = map[string]string{"models": "model", "datasets": "dataset", "spaces": "space"}

func respond(w http.ResponseWriter, v any, status int) {
	if err, ok := v.(error); ok {
		v = map[string]string{"error": err.Error()}
	}
	body, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// Handler serves the hub-wide report and eviction (behind authorize, which answers its own errors),
// and every repository's own footprint at /api/{type}s/{owner}/{name}/storage, ahead of next.
func (s *Scanner) Handler(authorize func(http.ResponseWriter, *http.Request) bool, next http.Handler) http.Handler {
	r := mux.NewRouter().UseEncodedPath()
	r.HandleFunc("/api/hub/storage", func(w http.ResponseWriter, req *http.Request) {
		if !authorize(w, req) {
			return
		}
		if req.URL.Query().Get("refresh") == "true" {
			s.Invalidate()
		}
		report, err := s.Report(req.Context())
		if err != nil {
			respond(w, err, http.StatusInternalServerError)
			return
		}
		respond(w, report, http.StatusOK)
	}).Methods(http.MethodGet)
	r.HandleFunc("/api/hub/storage/{type:model|dataset|space}/{namespace}/{repo}/evict", func(w http.ResponseWriter, req *http.Request) {
		if !authorize(w, req) {
			return
		}
		typ, id, ok := target(w, req)
		if !ok {
			return
		}
		out, err := s.Evict(req.Context(), typ, id)
		switch {
		case errors.Is(err, ErrNotMirror):
			respond(w, err, http.StatusConflict)
		case errors.Is(err, repository.ErrRepositoryNotExists):
			respond(w, err, http.StatusNotFound)
		case err != nil:
			respond(w, err, http.StatusInternalServerError)
		default:
			respond(w, out, http.StatusOK)
		}
	}).Methods(http.MethodPost)
	r.HandleFunc("/api/{types:models|datasets|spaces}/{namespace}/{repo}/storage", func(w http.ResponseWriter, req *http.Request) {
		typ, id, ok := target(w, req)
		if !ok {
			return
		}
		repo, err := s.Repo(req.Context(), typ, id)
		switch {
		case errors.Is(err, repository.ErrRepositoryNotExists):
			respond(w, errors.New("repository not found"), http.StatusNotFound)
		case err != nil:
			respond(w, err, http.StatusInternalServerError)
		default:
			respond(w, repo, http.StatusOK)
		}
	}).Methods(http.MethodGet)
	r.NotFoundHandler, r.MethodNotAllowedHandler = next, next
	return r
}

func validSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.Contains(s, "/")
}

func target(w http.ResponseWriter, req *http.Request) (typ, id string, ok bool) {
	vars := mux.Vars(req)
	ns, err1 := url.PathUnescape(vars["namespace"])
	name, err2 := url.PathUnescape(vars["repo"])
	if err1 != nil || err2 != nil || !validSegment(ns) || !validSegment(name) {
		respond(w, errors.New("invalid repository name"), http.StatusBadRequest)
		return "", "", false
	}
	typ = vars["type"]
	if typ == "" {
		typ = pluralType[vars["types"]]
	}
	return typ, ns + "/" + name, true
}
