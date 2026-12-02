// Package hubserver assembles the hfd hub with the web UI as the HTTP chain tail.
package hubserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/handlers"
	"github.com/matrixhub-ai/hfd/pkg/authenticate"
	backendhf "github.com/matrixhub-ai/hfd/pkg/backend/hf"
	backendhttp "github.com/matrixhub-ai/hfd/pkg/backend/http"
	backendlfs "github.com/matrixhub-ai/hfd/pkg/backend/lfs"
	backendssh "github.com/matrixhub-ai/hfd/pkg/backend/ssh"
	"github.com/matrixhub-ai/hfd/pkg/mirror"
	"github.com/matrixhub-ai/hfd/pkg/repository"
	pkgssh "github.com/matrixhub-ai/hfd/pkg/ssh"
	"github.com/matrixhub-ai/hfd/pkg/storage"
	xetauth "github.com/wzshiming/xet/auth"
	xetclient "github.com/wzshiming/xet/client"
	xetmirror "github.com/wzshiming/xet/mirror"
	"github.com/wzshiming/xet/mirror/spool"
	xetserver "github.com/wzshiming/xet/server"

	"github.com/wzshiming/HuggingFox/internal/hub"
	"github.com/wzshiming/HuggingFox/internal/spaces"
	"github.com/wzshiming/HuggingFox/internal/webui"
)

type Server struct {
	cfg           Config
	handler       http.Handler
	ssh           *backendssh.Server
	mirror        *mirror.Mirror
	spaces        *spaces.Manager
	manage        *management
	shutdownGrace time.Duration
}

func New(ctx context.Context, cfg Config, webFS fs.FS) (*Server, error) {
	if cfg.ProxyPullPolicy == "" {
		cfg.ProxyPullPolicy = string(mirror.PullOnDemand)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	hostURL, err := cfg.hostURL()
	if err != nil {
		return nil, err
	}
	cfg.HostURL = hostURL
	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory %q: %w", cfg.DataDir, err)
	}
	cfg.DataDir = dataDir
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data directory: %w", err)
	}

	st, err := storage.NewStorage(storage.WithRootDir(dataDir))
	if err != nil {
		return nil, fmt.Errorf("create storage: %w", err)
	}
	cache := xetclient.NewCache(st.XETMirrorDir(), cfg.ProxyDownloadCacheSize, cfg.ProxyUploadCacheSize)
	sp, err := spool.NewSpool(st.XETSpoolDir(), st.XETStorage())
	if err != nil {
		return nil, fmt.Errorf("create xet spool: %w", err)
	}
	engine, err := newXETMirror(cfg, st, cache, sp)
	if err != nil {
		return nil, fmt.Errorf("create xet mirror engine: %w", err)
	}
	issuer, err := xetauth.NewIssuer([]byte(cfg.SignKey), time.Hour, nil)
	if err != nil {
		return nil, fmt.Errorf("create xet issuer: %w", err)
	}
	h := &hooks{storage: st, proxyToken: cfg.ProxyToken, pullTTL: cfg.ProxyCacheTTL}
	m, err := newMirror(ctx, cfg, st, h, cache, engine, issuer.Sign)
	if err != nil {
		return nil, fmt.Errorf("create mirror: %w", err)
	}
	h.mirror = m

	auth := newAuthenticators(cfg)
	if cfg.Token == "" && cfg.Password == "" && cfg.SignKey == "" {
		slog.WarnContext(ctx, "No token, password or sign key is configured: nobody can sign in or write; set -token (HUGGINGFOX_TOKEN)")
	}
	s := &Server{cfg: cfg, mirror: m, shutdownGrace: 5 * time.Second}
	if cfg.SpacesDocker != "" || cfg.SpacesRunner == "host" {
		// The runner reads Spaces through the finished chain, so mirrors pull and LFS resolves as for any client.
		s.spaces, err = newSpaces(ctx, cfg, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }))
		if err != nil {
			return nil, err
		}
	}
	if s.manage, err = newManagement(cfg, st, m, sp, engine, cache, h); err != nil {
		return nil, fmt.Errorf("prepare management: %w", err)
	}
	h.onChange = s.manage.usage.Invalidate
	s.handler = newHTTPHandler(st, m, auth, issuer, h, cfg, s.spaces, s.manage, webui.Handler(webFS))
	if cfg.SSHAddr != "" {
		signer, err := hostKey(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("prepare SSH server: %w", err)
		}
		s.ssh = backendssh.NewServer(
			backendssh.WithStorage(st),
			backendssh.WithHostKey(signer),
			backendssh.WithPreOpenHookFunc(h.preOpen),
			backendssh.WithPreReceiveHookFunc(h.preReceive),
			backendssh.WithPostReceiveHookFunc(h.postReceive),
			backendssh.WithLFSURL(cfg.HostURL),
			backendssh.WithBasicAuthValidator(auth.BasicAuth),
			backendssh.WithPublicKeyValidator(auth.PublicKey),
			backendssh.WithAnonymousAccess(),
			backendssh.WithTokenSignValidator(auth.TokenSign),
		)
	}
	return s, nil
}

func (s *Server) Handler() http.Handler {
	return s.handler
}

// newHTTPHandler assembles hfd's HTTP chain as upstream's server does, with the hub extensions
// behind authentication: access log, xet CAS, authentication, Spaces runtime, hub, git, LFS, HF API, web UI.
func newHTTPHandler(st *storage.Storage, m *mirror.Mirror, auth *authenticate.Authenticators, casAuth xetauth.Authorizer, h *hooks, cfg Config, sm *spaces.Manager, mg *management, tail http.Handler) http.Handler {
	hf := backendhf.NewHandler(
		backendhf.WithStorage(st),
		backendhf.WithNext(tail),
		backendhf.WithMirror(m),
		backendhf.WithPreOpenHookFunc(h.preOpen),
		backendhf.WithPreReceiveHookFunc(h.preReceive),
		backendhf.WithPostReceiveHookFunc(h.postReceive),
		backendhf.WithCreateRepoFunc(h.createRepo),
		backendhf.WithDeleteRepoFunc(h.deleteRepo),
		backendhf.WithMoveRepoFunc(h.moveRepo),
		backendhf.WithDuplicateRepoFunc(h.duplicateRepo),
		backendhf.WithUpdateRepoSettingsFunc(h.updateRepoSettings),
		backendhf.WithWhoamiFunc(h.whoami),
	)
	lfs := backendlfs.NewHandler(
		backendlfs.WithStorage(st),
		backendlfs.WithNext(hf),
		backendlfs.WithMirror(m),
		backendlfs.WithPreOpenHookFunc(h.preOpen),
		backendlfs.WithTokenSignValidator(auth.TokenSign),
	)
	git := backendhttp.NewHandler(
		backendhttp.WithStorage(st),
		backendhttp.WithNext(lfs),
		backendhttp.WithPreOpenHookFunc(h.preOpen),
		backendhttp.WithPreReceiveHookFunc(h.preReceive),
		backendhttp.WithPostReceiveHookFunc(h.postReceive),
	)
	var api http.Handler = hub.New(hub.Options{Storage: st, Authorize: h.authorize, PreOpen: h.preOpen, ObjectStatus: objectStatus(m, st.XETSpoolDir(), mg.queued), Next: git})
	if sm != nil {
		api = sm.Handler(api)
	}
	if mg != nil {
		api = mg.handler(api)
	}
	if h.namespaces != nil {
		api = h.namespaces.explainSourceOwners(api)
	}
	authn := authenticate.NewHandler(
		authenticate.WithNext(api),
		authenticate.WithBasicAuthValidator(auth.BasicAuth),
		authenticate.WithTokenValidator(auth.Token),
		authenticate.WithTokenSignValidator(auth.TokenSign),
	)
	// CAS credentials authorize transfers without becoming user identities, so CAS precedes authentication.
	cas := xetserver.NewHandler(
		xetserver.WithStorage(st.XETStorage()),
		xetserver.WithAuthorizer(casAuth),
		xetserver.WithTermSplit(cfg.ReconstructionMinTerms, cfg.ReconstructionMinTermBytes),
		xetserver.WithNext(authn),
	)
	return handlers.CombinedLoggingHandler(os.Stderr, cas)
}

// All listeners bind before any serves; the first failure stops them all, cancel returns nil.
func (s *Server) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var lc net.ListenConfig
	httpLn, err := lc.Listen(ctx, "tcp", s.cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen HTTP %s: %w", s.cfg.Addr, err)
	}
	var sshLn *trackedListener
	if s.ssh != nil {
		ln, err := lc.Listen(ctx, "tcp", s.cfg.SSHAddr)
		if err != nil {
			_ = httpLn.Close()
			return fmt.Errorf("listen SSH %s: %w", s.cfg.SSHAddr, err)
		}
		sshLn = newTrackedListener(ln)
	}

	var appsLn net.Listener
	if s.spaces != nil {
		if appsLn, err = lc.Listen(ctx, "tcp", s.cfg.SpacesAddr); err != nil {
			_ = httpLn.Close()
			if sshLn != nil {
				_ = sshLn.Close()
			}
			return fmt.Errorf("listen Spaces %s: %w", s.cfg.SpacesAddr, err)
		}
	}

	if s.manage != nil && s.manage.downloads != nil {
		s.manage.downloads.Start(ctx)
		defer s.manage.downloads.Close()
	}
	httpSrv := &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 30 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	errs := make(chan error, 3)
	running := 1
	go func() { errs <- fmt.Errorf("HTTP server: %w", httpSrv.Serve(httpLn)) }()
	attrs := []any{"http", httpLn.Addr().String(), "data", s.cfg.DataDir}
	var appsSrv *http.Server
	if appsLn != nil {
		appsSrv = &http.Server{
			Handler:           s.spaces.AppProxy(),
			ReadHeaderTimeout: 30 * time.Second,
			BaseContext:       func(net.Listener) context.Context { return ctx },
		}
		running++
		go func() { errs <- fmt.Errorf("Spaces server: %w", appsSrv.Serve(appsLn)) }()
		attrs = append(attrs, "spaces", appsLn.Addr().String())
	}
	if sshLn != nil {
		running++
		go func() { errs <- fmt.Errorf("SSH server: %w", s.ssh.Serve(ctx, sshLn)) }()
		attrs = append(attrs, "ssh", sshLn.Addr().String())
	}
	slog.InfoContext(ctx, "Serving", attrs...)

	var failure error
	select {
	case <-ctx.Done():
	case failure = <-errs:
		running--
		cancel()
	}
	shutdownCtx, release := context.WithTimeout(context.Background(), s.shutdownGrace)
	defer release()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		_ = httpSrv.Close()
	}
	if appsSrv != nil {
		if err := appsSrv.Shutdown(shutdownCtx); err != nil {
			_ = appsSrv.Close()
		}
	}
	if sshLn != nil {
		_ = sshLn.Close()
	}
	for ; running > 0; running-- {
		<-errs
	}
	s.mirror.Wait()
	return failure
}

// Closes accepted conns with the listener: hfd's SSH server only closes them after a handshake.
type trackedListener struct {
	net.Listener
	mu     sync.Mutex
	conns  map[*trackedConn]struct{}
	closed bool
}

func newTrackedListener(ln net.Listener) *trackedListener {
	return &trackedListener{Listener: ln, conns: map[*trackedConn]struct{}{}}
}

func (l *trackedListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	c := &trackedConn{Conn: conn, ln: l}
	l.conns[c] = struct{}{}
	return c, nil
}

func (l *trackedListener) Close() error {
	err := l.Listener.Close()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for c := range l.conns {
		_ = c.Conn.Close()
	}
	return err
}

type trackedConn struct {
	net.Conn
	ln *trackedListener
}

func (c *trackedConn) Close() error {
	c.ln.mu.Lock()
	delete(c.ln.conns, c)
	c.ln.mu.Unlock()
	return c.Conn.Close()
}

func newAuthenticators(cfg Config) *authenticate.Authenticators {
	auth := &authenticate.Authenticators{}
	if cfg.Password != "" {
		auth.BasicAuth = authenticate.NewSimpleBasicAuthValidator(cfg.Username, cfg.Password)
	}
	if cfg.Token != "" {
		auth.Token = authenticate.NewSimpleTokenValidator(cfg.Username, cfg.Token)
	}
	if cfg.SignKey != "" {
		auth.TokenSign = authenticate.NewTokenSignValidator([]byte(cfg.SignKey))
	}
	return auth
}

// A nil engine means "no upstream" to the hfd mirror.
func newXETMirror(cfg Config, st *storage.Storage, cache *xetclient.Cache, sp *spool.Spool) (*xetmirror.Mirror, error) {
	if cfg.PullMirrorURL == "" {
		return nil, nil
	}
	clientOpts := []xetclient.Options{xetclient.WithCache(cache)}
	if cfg.ProxyDownloadConcurrencyPerFile > 0 {
		clientOpts = append(clientOpts, xetclient.WithConcurrency(cfg.ProxyDownloadConcurrencyPerFile))
	}
	return xetmirror.NewMirror(
		xetmirror.WithStorage(st.XETStorage()),
		xetmirror.WithCacheDir(st.XETMirrorDir()),
		xetmirror.WithSpool(sp),
		xetmirror.WithMaxConcurrentIngests(cfg.ProxyMaxConcurrentIngests),
		xetmirror.WithClientOptions(clientOpts...),
	)
}

func newMirror(ctx context.Context, cfg Config, st *storage.Storage, h *hooks, cache *xetclient.Cache, engine *xetmirror.Mirror, mint func(xetauth.Grant) (string, int64, error)) (*mirror.Mirror, error) {
	opts := []mirror.Option{
		mirror.WithXETStorage(st.XETStorage()),
		mirror.WithXETCache(cache),
		mirror.WithDataDir(st.XETDir()),
		mirror.WithXETMirror(engine),
		mirror.WithMintToken(mint),
		// No external URL: casUrl follows the host each client used, so the browser (localhost) and Space
		// containers (the hub's name on their network) both get an address they can reach.
		mirror.WithConcurrency(cfg.ProxyUploadConcurrencyPerFile),
		mirror.WithPrefetchConcurrency(cfg.ProxyPrefetchConcurrency),
		mirror.WithPullPolicy(mirror.PullPolicy(cfg.ProxyPullPolicy)),
		mirror.WithPreReceiveHookFunc(h.preReceive),
		mirror.WithPostReceiveHookFunc(h.postReceive),
		mirror.WithRepositoriesFS(st.RepositoriesFS()),
		mirror.WithGitOutputFunc(h.gitOutput),
		mirror.WithSyncUserInfoFunc(h.syncUserInfo),
		mirror.WithMirrorRefFilterFunc(h.mirrorRefFilter),
	}
	if base := strings.TrimSuffix(cfg.PullMirrorURL, "/"); base != "" {
		slog.InfoContext(ctx, "Pull mirror enabled", "policy", cfg.ProxyPullPolicy)
		ns, err := newNamespaces(base, cfg.ProxyToken, filepath.Join(cfg.DataDir, "mirror-namespaces.json"))
		if err != nil {
			return nil, fmt.Errorf("load mirror namespaces: %w", err)
		}
		ns.existsLocally = func(repoName string) bool {
			p := repository.ResolvePath(repoName)
			return p != "" && repository.IsRepository(st.RepositoriesFS(), p)
		}
		h.namespaces = ns
		opts = append(opts, mirror.WithMirrorSourceFunc(sourceFor(base, ns)))
	}
	if base := strings.TrimSuffix(cfg.PushMirrorURL, "/"); base != "" {
		slog.InfoContext(ctx, "Push mirror enabled")
		opts = append(opts, mirror.WithMirrorDestinationFunc(remoteFor(base)))
	}
	return mirror.NewMirror(opts...)
}

// sourceFor mirrors the repositories of owners that exist at the source; other owners are local.
func sourceFor(base string, ns *namespaces) func(context.Context, string) (string, bool, error) {
	return func(ctx context.Context, repoName string) (string, bool, error) {
		src, err := ns.fromSource(ctx, repoName)
		if err != nil || !src {
			return "", false, err
		}
		return base + "/" + strings.TrimPrefix(repoName, "/"), true, nil
	}
}

func remoteFor(base string) func(context.Context, string) (string, bool, error) {
	return func(_ context.Context, repoName string) (string, bool, error) {
		return base + "/" + strings.TrimPrefix(repoName, "/"), true, nil
	}
}

// The generated key is persisted so restarts keep the same host identity.
func hostKey(ctx context.Context, cfg Config) (pkgssh.Signer, error) {
	path := cfg.SSHHostKeyFile
	if path == "" {
		path = filepath.Join(cfg.DataDir, "ssh_host_rsa_key")
	}
	data, err := os.ReadFile(path)
	if err == nil {
		signer, err := pkgssh.ParseHostKeyFile(data)
		if err != nil {
			return nil, fmt.Errorf("parse SSH host key %q: %w", path, err)
		}
		return signer, nil
	}
	if cfg.SSHHostKeyFile != "" || !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read SSH host key %q: %w", path, err)
	}
	signer, err := pkgssh.GenerateAndSaveHostKey(path, pkgssh.KeyTypeRSA)
	if err != nil {
		return nil, fmt.Errorf("generate SSH host key %q: %w", path, err)
	}
	slog.InfoContext(ctx, "Generated SSH host key", "path", path)
	return signer, nil
}

// newSpaces prepares the Space runner and adopts Spaces a previous run left running.
func newSpaces(ctx context.Context, cfg Config, hubHandler http.Handler) (*spaces.Manager, error) {
	switch cfg.SpacesRunner {
	case "", "docker", "host":
	default:
		return nil, fmt.Errorf("unknown Spaces runner %q: want docker or host", cfg.SpacesRunner)
	}
	hubURL := cfg.SpacesHubURL
	if hubURL == "" {
		hubURL = cfg.HostURL
	}
	scfg := spaces.Config{
		Runner:       cfg.SpacesRunner,
		Sandbox:      cfg.SpacesSandbox,
		Docker:       cfg.SpacesDocker,
		Network:      cfg.SpacesNetwork,
		BuildNetwork: cfg.SpacesBuildNetwork,
		GPUs:         cfg.SpacesGPUs,
		AMDGPUs:      cfg.SpacesAMDGPUs,
		CUDAShim:     cfg.SpacesCUDAShim,
		HubURL:       strings.TrimSuffix(hubURL, "/"),
		URLTemplate:  cfg.SpacesURLTemplate,
		WorkDir:      filepath.Join(cfg.DataDir, "spaces"),
		BuildArgs:    map[string]string{},
	}
	if cfg.SpacesGPUs != "" && cfg.SpacesAMDGPUs != "" {
		return nil, spaces.ErrTwoGPUVendors
	}
	// ROCm needs this on GPUs it does not officially support; pass the hub's setting through.
	if v := os.Getenv("HSA_OVERRIDE_GFX_VERSION"); v != "" && cfg.SpacesAMDGPUs != "" {
		scfg.ExtraEnv = append(scfg.ExtraEnv, "HSA_OVERRIDE_GFX_VERSION="+v)
	}
	if cfg.SpacesPipIndexURL != "" {
		scfg.BuildArgs["PIP_INDEX_URL"] = cfg.SpacesPipIndexURL
	}
	if cfg.SpacesPipExtraIndexURL != "" {
		scfg.BuildArgs["PIP_EXTRA_INDEX_URL"] = cfg.SpacesPipExtraIndexURL
	}
	if cfg.SpacesHFMount != "" && cfg.SpacesRunner != "host" {
		self, err := os.Executable()
		if _, statErr := os.Stat(cfg.SpacesHFMount); statErr != nil || err != nil {
			slog.WarnContext(ctx, "Spaces will download linked repositories instead of mounting them", "hf-mount", cfg.SpacesHFMount, "error", errors.Join(statErr, err))
		} else {
			scfg.HFMount, scfg.Entrypoint = cfg.SpacesHFMount, self
		}
	}
	m := spaces.NewManager(scfg, hubHandler)
	if cfg.SpacesRunner == "host" {
		if err := m.Reconcile(ctx); err != nil {
			return nil, fmt.Errorf("Spaces: adopt running Spaces: %w", err)
		}
		slog.InfoContext(ctx, "Spaces enabled on this computer", "hub", scfg.HubURL, "apps", cfg.SpacesURLTemplate, "sandbox", scfg.Sandbox && runtime.GOOS == "darwin", "dir", scfg.WorkDir)
		return m, nil
	}
	if err := m.Reconcile(ctx); err != nil {
		return nil, fmt.Errorf("Spaces: Docker at %s: %w", cfg.SpacesDocker, err)
	}
	slog.InfoContext(ctx, "Spaces enabled", "docker", cfg.SpacesDocker, "network", cmp.Or(scfg.Network, "bridge"), "hub", scfg.HubURL, "apps", cfg.SpacesURLTemplate, "mounts", scfg.HFMount != "")
	return m, nil
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// objectStatus reports LFS content from xet storage once stored, and for a pull mirror's repository
// the bytes its download has spooled so far, or the download queue holds.
func objectStatus(m *mirror.Mirror, spoolDir string, queued func(oid string) int64) hub.ObjectStatusFunc {
	return func(ctx context.Context, repoName, oid string) hub.ObjectStatus {
		if h := m.FileHash(ctx, oid); h != "" {
			return hub.ObjectStatus{XetHash: h}
		}
		if src, err := m.IsMirrorSource(ctx, repoName); err != nil || !src {
			return hub.ObjectStatus{}
		}
		n := spooledBytes(spoolDir, oid)
		if queued != nil {
			n = max(n, queued(oid))
		}
		return hub.ObjectStatus{Pending: true, Downloaded: n}
	}
}

// spooledBytes reads a download's progress off the xet mirror's spool: a download whose upstream ETag is
// the content's SHA-256 (as for LFS on huggingface.co) spools to <origin>-<sha256>.spool, which grows as
// bytes land and is removed once the content is stored. Small downloads stay in memory and read as 0.
func spooledBytes(dir, oid string) int64 {
	if !sha256Hex.MatchString(oid) {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	var n int64
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), "-"+oid+".spool") {
			continue
		}
		if fi, err := e.Info(); err == nil {
			n = max(n, fi.Size())
		}
	}
	return n
}
