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

	// Spaces runs Spaces as Docker containers when SpacesDocker names the Engine API socket,
	// or as processes on this computer when SpacesRunner is "host".
	SpacesRunner           string // "docker" (default) or "host"
	SpacesSandbox          bool   // host runner on macOS: run each Space under sandbox-exec
	SpacesDocker           string
	SpacesAddr             string // listener of the app proxy that serves running Spaces by subdomain
	SpacesURLTemplate      string // public app URL; {subdomain} is replaced
	SpacesNetwork          string // Docker network shared by the hub and Space containers
	SpacesBuildNetwork     string // Docker network for Space build steps; Docker's default when empty
	SpacesHubURL           string // hub URL as seen from Space containers; HostURL when empty
	SpacesHFMount          string // hf-mount-fuse binary; empty or missing disables mounting linked repositories
	SpacesGPUs             string // NVIDIA GPUs for Space containers: "all" or device IDs; empty for none
	SpacesAMDGPUs          string // AMD GPUs through ROCm: "all" or /dev/dri render nodes; empty for none
	SpacesCUDAShim         bool   // map CUDA calls to the CPU in Space containers without a usable GPU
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
		SpacesHFMount:                   "/usr/local/bin/hf-mount-fuse",
		SpacesCUDAShim:                  true,
		SpacesSandbox:                   true,
	}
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
