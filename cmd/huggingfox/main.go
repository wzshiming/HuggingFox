// Command huggingfox serves the hfd hub and the embedded web UI from one binary.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/wzshiming/HuggingFox"
	"github.com/wzshiming/HuggingFox/internal/hubserver"
	"github.com/wzshiming/HuggingFox/internal/spaces"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "space-entrypoint" {
		if err := spaces.Entrypoint(os.Args[2:]); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	cfg, err := parseFlags(os.Args[1:], os.LookupEnv)
	if err != nil {
		if err != flag.ErrHelp {
			fmt.Fprintln(os.Stderr, err)
		}
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv, err := hubserver.New(ctx, cfg, huggingfox.WebFS())
	if err != nil {
		slog.ErrorContext(ctx, "huggingfox: invalid configuration", "error", err)
		os.Exit(1)
	}
	if err := srv.Serve(ctx); err != nil {
		slog.ErrorContext(ctx, "huggingfox exited", "error", err)
		os.Exit(1)
	}
}

// parseFlags reads the command line over HUGGINGFOX_<FLAG> environment variables (dashes as underscores),
// so compose overrides can each add settings without replacing one another's command.
func parseFlags(args []string, lookupEnv func(string) (string, bool)) (hubserver.Config, error) {
	cfg := hubserver.DefaultConfig()
	fs := flag.NewFlagSet("huggingfox", flag.ContinueOnError)
	fs.StringVar(&cfg.Addr, "addr", cfg.Addr, "HTTP listen address")
	fs.StringVar(&cfg.HostURL, "host-url", cfg.HostURL, "External URL of the server; inferred from -addr when empty")
	fs.StringVar(&cfg.SSHAddr, "ssh-addr", cfg.SSHAddr, "SSH git server listen address; empty disables SSH")
	fs.StringVar(&cfg.SSHHostKeyFile, "ssh-host-key", cfg.SSHHostKeyFile, "PEM SSH host key; when empty a key is generated under -data")
	fs.StringVar(&cfg.DataDir, "data", cfg.DataDir, "Directory holding repositories and LFS content")
	fs.StringVar(&cfg.Username, "username", cfg.Username, "Username for basic auth, the static token and SSH password auth")
	fs.StringVar(&cfg.Password, "password", cfg.Password, "Password for basic auth and SSH password auth")
	fs.StringVar(&cfg.Token, "token", cfg.Token, "Static bearer token")
	fs.StringVar(&cfg.SignKey, "sign-key", cfg.SignKey, "Key signing per-request tokens and xet CAS grants")
	fs.StringVar(&cfg.PullMirrorURL, "pull-mirror", cfg.PullMirrorURL, "Pull mirror source base URL (e.g. https://huggingface.co)")
	fs.StringVar(&cfg.PushMirrorURL, "push-mirror", cfg.PushMirrorURL, "Push mirror destination base URL")
	fs.StringVar(&cfg.ProxyToken, "proxy-token", cfg.ProxyToken, "Token for the pull mirror source")
	fs.DurationVar(&cfg.ProxyCacheTTL, "proxy-cache-ttl", cfg.ProxyCacheTTL, "How long a pulled repository is trusted before re-syncing")
	fs.IntVar(&cfg.ProxyDownloadConcurrencyPerFile, "proxy-download-concurrency-per-file", cfg.ProxyDownloadConcurrencyPerFile, "Concurrent range fetches per file ingested from the pull mirror; 0 or less uses the xet default")
	fs.IntVar(&cfg.ProxyUploadConcurrencyPerFile, "proxy-upload-concurrency-per-file", cfg.ProxyUploadConcurrencyPerFile, "Concurrent uploads per file pushed to the push mirror; 0 or less uses the xet default")
	fs.IntVar(&cfg.ProxyMaxConcurrentIngests, "proxy-max-concurrent-ingests", cfg.ProxyMaxConcurrentIngests, "Files ingested from the pull mirror at once; 0 or less uses the xet default")
	fs.IntVar(&cfg.ProxyPrefetchConcurrency, "proxy-prefetch-concurrency", cfg.ProxyPrefetchConcurrency, "LFS objects a full-policy pull prefetches at once")
	fs.StringVar(&cfg.ProxyPullPolicy, "proxy-pull-policy", cfg.ProxyPullPolicy, "LFS objects a pull downloads: on-demand fetches an object on its first read; full prefetches every object at the ref tips after each pull")
	fs.Int64Var(&cfg.ProxyDownloadCacheSize, "proxy-download-cache-size", cfg.ProxyDownloadCacheSize, "Maximum bytes of the download chunk cache; 0 or less is unbounded")
	fs.Int64Var(&cfg.ProxyUploadCacheSize, "proxy-upload-cache-size", cfg.ProxyUploadCacheSize, "Maximum bytes of the upload chunk location cache; 0 or less is unbounded")
	fs.IntVar(&cfg.ReconstructionMinTerms, "reconstruction-min-terms", cfg.ReconstructionMinTerms, "Split large xet reconstruction terms until a response has this many; 0 disables splitting")
	fs.Int64Var(&cfg.ReconstructionMinTermBytes, "reconstruction-min-term-bytes", cfg.ReconstructionMinTermBytes, "Smallest piece a xet reconstruction term is split into")
	fs.IntVar(&cfg.DownloadsConcurrency, "downloads-concurrency", cfg.DownloadsConcurrency, "Initial number of simultaneous downloads in the hub-managed download queue (changeable from the Downloads page)")
	fs.StringVar(&cfg.SpacesRunner, "spaces-runner", cfg.SpacesRunner, "How Spaces run: docker (containers, with -spaces-docker) or host (processes on this computer in uv-made Python environments, e.g. on macOS for Apple GPUs)")
	fs.BoolVar(&cfg.SpacesSandbox, "spaces-sandbox", cfg.SpacesSandbox, "With -spaces-runner host on macOS, run each Space under sandbox-exec: writes stay in its own directory and the user's credentials are hidden")
	fs.StringVar(&cfg.SpacesDocker, "spaces-docker", cfg.SpacesDocker, "Docker Engine API socket (e.g. /var/run/docker.sock); set to build and run Spaces as containers")
	fs.StringVar(&cfg.SpacesAddr, "spaces-addr", cfg.SpacesAddr, "Listen address of the proxy serving running Spaces by subdomain")
	fs.StringVar(&cfg.SpacesURLTemplate, "spaces-url-template", cfg.SpacesURLTemplate, "Public URL of a running Space; {subdomain} is replaced, e.g. gradio-hello-world")
	fs.StringVar(&cfg.SpacesNetwork, "spaces-network", cfg.SpacesNetwork, "Docker network Space containers join; the hub must reach them on it (default bridge)")
	fs.StringVar(&cfg.SpacesBuildNetwork, "spaces-build-network", cfg.SpacesBuildNetwork, "Docker network for Space build steps (e.g. host when builds must reach a proxy on the host); Docker's default when empty")
	fs.StringVar(&cfg.SpacesHubURL, "spaces-hub-url", cfg.SpacesHubURL, "Hub URL as seen from Space containers, their HF_ENDPOINT; -host-url when empty")
	fs.StringVar(&cfg.SpacesHFMount, "spaces-hf-mount", cfg.SpacesHFMount, "hf-mount-fuse binary used to mount a Space's models and datasets into its container; empty disables mounting")
	fs.StringVar(&cfg.SpacesGPUs, "spaces-gpus", cfg.SpacesGPUs, "NVIDIA GPUs for Space containers: all, or comma-separated device IDs; needs the NVIDIA Container Toolkit on the Docker host")
	fs.StringVar(&cfg.SpacesAMDGPUs, "spaces-amd-gpus", cfg.SpacesAMDGPUs, "AMD GPUs for Space containers through ROCm: all, or comma-separated /dev/dri render nodes (renderD128); build with a ROCm PyTorch index")
	fs.BoolVar(&cfg.SpacesCUDAShim, "spaces-cuda-shim", cfg.SpacesCUDAShim, "Map CUDA calls (.cuda(), torch.autocast(\"cuda\")) to the CPU, or to Apple's MPS with -spaces-runner host, when Spaces have no usable CUDA GPU")
	fs.StringVar(&cfg.SpacesPipIndexURL, "spaces-pip-index-url", cfg.SpacesPipIndexURL, "PIP_INDEX_URL for Space builds")
	fs.StringVar(&cfg.SpacesPipExtraIndexURL, "spaces-pip-extra-index-url", cfg.SpacesPipExtraIndexURL, "PIP_EXTRA_INDEX_URL for Space builds, e.g. https://download.pytorch.org/whl/cpu for CPU-only torch")
	var envErr error
	fs.VisitAll(func(f *flag.Flag) {
		name := "HUGGINGFOX_" + strings.ToUpper(strings.ReplaceAll(f.Name, "-", "_"))
		if v, ok := lookupEnv(name); ok && envErr == nil {
			if err := fs.Set(f.Name, v); err != nil {
				envErr = fmt.Errorf("%s: %w", name, err)
			}
		}
	})
	if envErr != nil {
		return cfg, envErr
	}
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	return cfg, nil
}
