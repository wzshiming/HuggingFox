package spaces

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"

	"github.com/gorilla/mux"
	"github.com/matrixhub-ai/hfd/pkg/authenticate"
)

// Handler serves the Space runtime API ahead of next and adds the runtime to Space info responses.
func (m *Manager) Handler(next http.Handler) http.Handler {
	r := mux.NewRouter().UseEncodedPath()
	base := "/api/spaces/{namespace}/{repo}"
	r.HandleFunc(base+"/runtime", m.handleRuntime).Methods(http.MethodGet)
	r.HandleFunc(base+"/restart", m.handleRestart).Methods(http.MethodPost)
	r.HandleFunc(base+"/pause", m.handlePause).Methods(http.MethodPost)
	r.HandleFunc(base+"/logs/{kind:build|run}", m.handleLogs).Methods(http.MethodGet)
	info := func(w http.ResponseWriter, req *http.Request) { m.handleInfo(w, req, next) }
	r.HandleFunc(base, info).Methods(http.MethodGet)
	r.HandleFunc(base+"/revision/{rev}", info).Methods(http.MethodGet)
	r.NotFoundHandler, r.MethodNotAllowedHandler = next, next
	return r
}

func spaceID(r *http.Request) (string, error) {
	vars := mux.Vars(r)
	ns, err1 := url.PathUnescape(vars["namespace"])
	repo, err2 := url.PathUnescape(vars["repo"])
	id := ns + "/" + repo
	if err1 != nil || err2 != nil || !idPattern.MatchString(id) {
		return "", errors.New("invalid Space id")
	}
	return id, nil
}

func respond(w http.ResponseWriter, v any, status int) {
	if err, ok := v.(error); ok {
		v = map[string]string{"error": err.Error()}
	}
	body, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (m *Manager) handleRuntime(w http.ResponseWriter, r *http.Request) {
	id, err := spaceID(r)
	if err != nil {
		respond(w, err, http.StatusBadRequest)
		return
	}
	respond(w, m.Runtime(id), http.StatusOK)
}

// Running a Space executes its code, so only authenticated callers may start or stop one.
func (m *Manager) writer(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := spaceID(r)
	if err != nil {
		respond(w, err, http.StatusBadRequest)
		return "", false
	}
	if authenticate.IsAnonymous(authenticate.IdentityFrom(r.Context())) {
		respond(w, errors.New("starting and stopping Spaces requires authentication"), http.StatusForbidden)
		return "", false
	}
	return id, true
}

func (m *Manager) handleRestart(w http.ResponseWriter, r *http.Request) {
	id, ok := m.writer(w, r)
	if !ok {
		return
	}
	if _, err := m.hub.revision(r.Context(), "spaces", id, "main"); err != nil {
		status := http.StatusBadGateway
		var he *hubError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			status = http.StatusNotFound
		}
		respond(w, fmt.Errorf("Space %s: %w", id, err), status)
		return
	}
	respond(w, m.Restart(id, r.URL.Query().Get("force") == "true"), http.StatusOK)
}

func (m *Manager) handlePause(w http.ResponseWriter, r *http.Request) {
	id, ok := m.writer(w, r)
	if !ok {
		return
	}
	rt, err := m.Pause(r.Context(), id)
	if err != nil {
		respond(w, err, http.StatusInternalServerError)
		return
	}
	respond(w, rt, http.StatusOK)
}

func (m *Manager) handleLogs(w http.ResponseWriter, r *http.Request) {
	id, err := spaceID(r)
	if err != nil {
		respond(w, err, http.StatusBadRequest)
		return
	}
	logs := m.BuildLog(id)
	if mux.Vars(r)["kind"] == "run" {
		if logs, err = m.RunLog(r.Context(), id); err != nil {
			respond(w, err, http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(logs))
}

// handleInfo adds runtime, host and subdomain to the info hfd answers, like huggingface.co does for Spaces.
func (m *Manager) handleInfo(w http.ResponseWriter, r *http.Request, next http.Handler) {
	id, err := spaceID(r)
	if err != nil {
		next.ServeHTTP(w, r)
		return
	}
	rec := &recorder{header: http.Header{}, status: http.StatusOK}
	next.ServeHTTP(rec, r)
	var info map[string]any
	if rec.status == http.StatusOK && json.Unmarshal(rec.body.Bytes(), &info) == nil && info != nil {
		rt := m.Runtime(id)
		info["runtime"], info["subdomain"] = rt, rt.Subdomain
		if rt.Stage == StageRunning && rt.Host != "" {
			info["host"] = rt.Host
		}
		if body, err := json.Marshal(info); err == nil {
			rec.body.Reset()
			rec.body.Write(body)
			rec.header.Del("Content-Length")
			rec.header.Del("Etag")
		}
	}
	for k, v := range rec.header {
		w.Header()[k] = v
	}
	w.WriteHeader(rec.status)
	_, _ = w.Write(rec.body.Bytes())
}

type recorder struct {
	header      http.Header
	status      int
	body        bytes.Buffer
	wroteHeader bool
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) WriteHeader(status int) {
	if !r.wroteHeader {
		r.status, r.wroteHeader = status, true
	}
}
func (r *recorder) Write(p []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.body.Write(p)
}

// AppProxy routes <subdomain>.<anything> to the app of the running Space with that subdomain.
// Each Space gets its own origin, so its scripts cannot read the hub's tokens.
func (m *Manager) AppProxy() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		sub, _, _ := strings.Cut(host, ".")
		sub = strings.ToLower(sub)
		id, addr, done, ok := m.visit(sub)
		if !ok {
			// A visit wakes a sleeping Space, and waits for one that is starting.
			switch m.wake(sub) {
			case StageBuilding, StageAppStarting:
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("Retry-After", "3")
				w.WriteHeader(http.StatusServiceUnavailable)
				fmt.Fprint(w, `<!doctype html><meta http-equiv="refresh" content="3"><title>Space starting</title><p>This Space is starting. This page reloads until it is ready.</p>`)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, "<!doctype html><title>Space not running</title><p>No running Space answers at <code>%s</code>. Start it from its page on the hub.</p>", html.EscapeString(r.Host))
			return
		}
		defer done()
		proxy := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.SetURL(&url.URL{Scheme: "http", Host: addr})
				pr.SetXForwarded()
				pr.Out.Host = pr.In.Host
			},
			FlushInterval: -1,
			ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
				http.Error(w, fmt.Sprintf("Space %s is unreachable: %v", id, err), http.StatusBadGateway)
			},
		}
		proxy.ServeHTTP(w, r)
	})
}
