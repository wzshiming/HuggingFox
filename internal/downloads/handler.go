package downloads

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gorilla/mux"
)

// EnqueueRequest names files to download: a repository at a revision, all of its pending LFS files
// when Paths is empty.
type EnqueueRequest struct {
	Type     string   `json:"type"` // model, dataset or space
	ID       string   `json:"id"`
	Revision string   `json:"revision,omitempty"`
	Paths    []string `json:"paths,omitempty"`
}

// HandlerOptions plugs the hub into the API.
type HandlerOptions struct {
	// Authorize admits a request; its error carries the status (see StatusError).
	Authorize func(*http.Request) error
	// Expand resolves an enqueue request to the files still to download.
	Expand func(ctx context.Context, req EnqueueRequest) ([]Item, error)
	// Name fills repository, path and size of the mirror's own downloads when known.
	Name func(ctx context.Context, oid string) (repo, path string, size int64, ok bool)
	Next http.Handler
}

// StatusError is an error with the HTTP status it answers.
type StatusError struct {
	Status int
	Err    error
}

func (e *StatusError) Error() string { return e.Err.Error() }
func (e *StatusError) Unwrap() error { return e.Err }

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

func respondErr(w http.ResponseWriter, err error) {
	var se *StatusError
	switch {
	case errors.As(err, &se):
		respond(w, se.Err, se.Status)
	case errors.Is(err, ErrNotFound):
		respond(w, err, http.StatusNotFound)
	default:
		respond(w, err, http.StatusBadRequest)
	}
}

// Handler serves /api/hub/downloads ahead of next.
func (m *Manager) Handler(opts HandlerOptions) http.Handler {
	r := mux.NewRouter()
	guard := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			if opts.Authorize != nil {
				if err := opts.Authorize(req); err != nil {
					respondErr(w, err)
					return
				}
			}
			h(w, req)
		}
	}
	r.HandleFunc("/api/hub/downloads", guard(func(w http.ResponseWriter, req *http.Request) {
		v := m.Snapshot()
		if opts.Name != nil {
			for i, e := range v.Engine {
				if repo, path, size, ok := opts.Name(req.Context(), e.OID); ok {
					v.Engine[i].Repo, v.Engine[i].Path, v.Engine[i].Size = repo, path, size
				}
			}
		}
		respond(w, v, http.StatusOK)
	})).Methods(http.MethodGet)
	r.HandleFunc("/api/hub/downloads", guard(func(w http.ResponseWriter, req *http.Request) {
		var body EnqueueRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&body); err != nil {
			respond(w, err, http.StatusBadRequest)
			return
		}
		if opts.Expand == nil {
			respond(w, errors.New("downloads cannot be added"), http.StatusNotImplemented)
			return
		}
		items, err := opts.Expand(req.Context(), body)
		if err != nil {
			respondErr(w, err)
			return
		}
		added, err := m.Add(req.Context(), items)
		if err != nil {
			respondErr(w, err)
			return
		}
		if added == nil {
			added = []Job{}
		}
		respond(w, map[string]any{"added": added}, http.StatusOK)
	})).Methods(http.MethodPost)
	r.HandleFunc("/api/hub/downloads/concurrency", guard(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Concurrency int `json:"concurrency"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&body); err != nil || body.Concurrency < 1 {
			respond(w, errors.New("concurrency must be a positive number"), http.StatusBadRequest)
			return
		}
		respond(w, map[string]int{"concurrency": m.SetConcurrency(body.Concurrency)}, http.StatusOK)
	})).Methods(http.MethodPut)
	all := map[string]func(){"pause-all": m.PauseAll, "resume-all": m.ResumeAll, "clear": m.ClearFinished}
	r.HandleFunc("/api/hub/downloads/{action:pause-all|resume-all|clear}", guard(func(w http.ResponseWriter, req *http.Request) {
		all[mux.Vars(req)["action"]]()
		respond(w, m.Snapshot(), http.StatusOK)
	})).Methods(http.MethodPost)
	r.HandleFunc("/api/hub/downloads/{id}/{action:pause|resume|remove|move}", guard(func(w http.ResponseWriter, req *http.Request) {
		id := mux.Vars(req)["id"]
		var err error
		switch mux.Vars(req)["action"] {
		case "pause":
			err = m.Pause(id)
		case "resume":
			err = m.Resume(id)
		case "remove":
			err = m.Remove(id)
		case "move":
			var body struct {
				Where string `json:"where"`
			}
			if err = json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&body); err == nil {
				err = m.Move(id, body.Where)
			}
		}
		if err != nil {
			respondErr(w, err)
			return
		}
		respond(w, m.Snapshot(), http.StatusOK)
	})).Methods(http.MethodPost)
	next := opts.Next
	if next == nil {
		next = http.NotFoundHandler()
	}
	r.NotFoundHandler, r.MethodNotAllowedHandler = next, next
	return r
}
