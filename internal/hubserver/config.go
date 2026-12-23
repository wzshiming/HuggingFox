package hubserver

import (
	"fmt"
	"net"
	"time"

	"github.com/matrixhub-ai/hfd/pkg/mirror"
	xetdownload "github.com/wzshiming/xet/download"
	xetupload "github.com/wzshiming/xet/upload"
)

// Config mirrors the upstream hfd command flags for local storage.
type Config struct {
	Addr    string
	HostURL string

	SSHAddr        string
	SSHHostKeyFile string

	DataDir string

	Username string
	Password string
	Token    string
	SignKey  string // empty: no signed bearer tokens, per-process xet CAS key

	ProxyToken                      string
	PullMirrorURL                   string
	PushMirrorURL                   string
	ProxyCacheTTL                   time.Duration
	ProxyDownloadConcurrencyPerFile int
	ProxyUploadConcurrencyPerFile   int
	ProxyMaxConcurrentIngests       int
	ProxyPrefetchConcurrency        int
	ProxyPullPolicy                 string
	ProxyDownloadCacheSize          int64
	ProxyUploadCacheSize            int64

	ReconstructionMinTerms     int
	ReconstructionMinTermBytes int64

	DownloadsConcurrency int // the hub-managed download queue's simultaneous downloads

	// Spaces run as processes on this computer, each in its own uv-made Python environment, and are
	// served by subdomain on SpacesAddr; an empty SpacesAddr turns them off.
	SpacesAddr             string        // listener of the app proxy that serves running Spaces by subdomain
	SpacesURLTemplate      string        // public app URL; {subdomain} is replaced
	SpacesSandbox          bool          // on macOS, run each Space under sandbox-exec
	SpacesCUDAShim         bool          // map CUDA calls to MPS or the CPU when there is no usable CUDA GPU
	SpacesIdleTimeout      time.Duration // how long a running Space without visitors keeps running; 0 means forever
	SpacesPipIndexURL      string
	SpacesPipExtraIndexURL string
}

// Upstream hfd defaults, minus the sign key: its well-known value would let anyone mint tokens.
func DefaultConfig() Config {
	return Config{
		Addr:                            ":8080",
		SSHAddr:                         ":2222",
		DataDir:                         "./data",
		Username:                        "admin",
		ProxyCacheTTL:                   time.Minute,
		ProxyDownloadConcurrencyPerFile: 4,
		ProxyUploadConcurrencyPerFile:   4,
		ProxyMaxConcurrentIngests:       16,
		ProxyPrefetchConcurrency:        1,
		ProxyPullPolicy:                 string(mirror.PullOnDemand),
		ProxyDownloadCacheSize:          xetdownload.DefaultCacheSize,
		ProxyUploadCacheSize:            xetupload.DefaultCacheSize,
		ReconstructionMinTerms:          16,
		ReconstructionMinTermBytes:      1 << 20,
		DownloadsConcurrency:            2,
		SpacesAddr:                      ":7860",
		SpacesURLTemplate:               "http://{subdomain}.localhost:7860",
		SpacesCUDAShim:                  true,
		SpacesSandbox:                   true,
		SpacesIdleTimeout:               30 * time.Minute,
	}
}

// localURL is the hub's own HTTP address on this computer, which Space apps use as HF_ENDPOINT.
func (c Config) localURL() (string, error) {
	host, port, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", c.Addr, err)
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port), nil
}

func (c Config) hostURL() (string, error) {
	if c.HostURL != "" {
		return c.HostURL, nil
	}
	host, port, err := net.SplitHostPort(c.Addr)
	if err != nil {
		return "", fmt.Errorf("invalid listen address %q: %w", c.Addr, err)
	}
	if host == "" {
		host = "localhost"
	}
	return "http://" + net.JoinHostPort(host, port), nil
}

func (c Config) validate() error {
	if _, err := mirror.ParsePullPolicy(c.ProxyPullPolicy); err != nil {
		return fmt.Errorf("proxy pull policy: %w", err)
	}
	if c.ReconstructionMinTerms < 0 || c.ReconstructionMinTermBytes < 0 {
		return fmt.Errorf("reconstruction term split must not be negative, got %d terms, %d bytes", c.ReconstructionMinTerms, c.ReconstructionMinTermBytes)
	}
	return nil
}
