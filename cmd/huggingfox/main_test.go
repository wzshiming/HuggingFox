package main

import (
	"strings"
	"testing"
	"time"

	"github.com/wzshiming/HuggingFox/internal/hubserver"
)

func TestParseFlagsDefaultsMatchDefaultConfig(t *testing.T) {
	cfg, err := parseFlags(nil, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	if cfg != hubserver.DefaultConfig() {
		t.Errorf("defaults drifted: %+v", cfg)
	}
}

func TestParseFlagsOverrides(t *testing.T) {
	cfg, err := parseFlags([]string{
		"-addr", "[::1]:9000", "-ssh-addr", "", "-data", "/tmp/hfx", "-username", "bob", "-password", "pw", "-token", "tk",
		"-sign-key", "sk", "-host-url", "https://hub.example", "-ssh-host-key", "/tmp/key", "-pull-mirror", "https://huggingface.co/",
		"-push-mirror", "https://push.example", "-proxy-token", "pt", "-proxy-cache-ttl", "90s",
		"-proxy-download-concurrency-per-file", "3", "-proxy-upload-concurrency-per-file", "5", "-proxy-max-concurrent-ingests", "6",
		"-proxy-prefetch-concurrency", "2", "-proxy-pull-policy", "on-demand", "-proxy-download-cache-size", "1024", "-proxy-upload-cache-size", "512",
		"-reconstruction-min-terms", "0", "-reconstruction-min-term-bytes", "4096", "-downloads-concurrency", "5",
		"-spaces-runner", "host", "-spaces-sandbox=false", "-spaces-docker", "/run/docker.sock", "-spaces-addr", ":9860", "-spaces-url-template", "https://{subdomain}.apps.example",
		"-spaces-network", "hfx", "-spaces-gpus", "0,1", "-spaces-amd-gpus", "renderD128", "-spaces-cuda-shim=false", "-spaces-build-network", "host", "-spaces-hub-url", "http://hub:8080", "-spaces-hf-mount", "",
		"-spaces-pip-index-url", "https://pypi.example/simple", "-spaces-pip-extra-index-url", "https://download.pytorch.org/whl/cpu",
	}, noEnv)
	if err != nil {
		t.Fatal(err)
	}
	want := hubserver.Config{
		Addr: "[::1]:9000", SSHAddr: "", DataDir: "/tmp/hfx", Username: "bob", Password: "pw", Token: "tk", SignKey: "sk",
		HostURL: "https://hub.example", SSHHostKeyFile: "/tmp/key", PullMirrorURL: "https://huggingface.co/", PushMirrorURL: "https://push.example",
		ProxyToken: "pt", ProxyCacheTTL: 90 * time.Second,
		ProxyDownloadConcurrencyPerFile: 3, ProxyUploadConcurrencyPerFile: 5, ProxyMaxConcurrentIngests: 6, ProxyPrefetchConcurrency: 2,
		ProxyPullPolicy: "on-demand", ProxyDownloadCacheSize: 1024, ProxyUploadCacheSize: 512,
		ReconstructionMinTerms: 0, ReconstructionMinTermBytes: 4096, DownloadsConcurrency: 5,
		SpacesRunner: "host", SpacesSandbox: false, SpacesDocker: "/run/docker.sock", SpacesAddr: ":9860", SpacesURLTemplate: "https://{subdomain}.apps.example",
		SpacesNetwork: "hfx", SpacesGPUs: "0,1", SpacesAMDGPUs: "renderD128", SpacesCUDAShim: false, SpacesBuildNetwork: "host", SpacesHubURL: "http://hub:8080", SpacesHFMount: "",
		SpacesPipIndexURL: "https://pypi.example/simple", SpacesPipExtraIndexURL: "https://download.pytorch.org/whl/cpu",
	}
	if cfg != want {
		t.Errorf("got %+v\nwant %+v", cfg, want)
	}
}

func noEnv(string) (string, bool) { return "", false }

func TestParseFlagsReadsEnvironmentBelowCommandLine(t *testing.T) {
	env := map[string]string{
		"HUGGINGFOX_DATA":                       "/env-data",
		"HUGGINGFOX_PULL_MIRROR":                "https://huggingface.co",
		"HUGGINGFOX_SPACES_DOCKER":              "/var/run/docker.sock",
		"HUGGINGFOX_PROXY_CACHE_TTL":            "2m",
		"HUGGINGFOX_SPACES_HUB_URL":             "http://huggingfox:8080",
		"HUGGINGFOX_SPACES_PIP_EXTRA_INDEX_URL": "",
	}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	cfg, err := parseFlags([]string{"-data", "/cli-data"}, lookup)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DataDir != "/cli-data" || cfg.PullMirrorURL != "https://huggingface.co" || cfg.SpacesDocker != "/var/run/docker.sock" ||
		cfg.ProxyCacheTTL != 2*time.Minute || cfg.SpacesHubURL != "http://huggingfox:8080" || cfg.SpacesPipExtraIndexURL != "" {
		t.Errorf("config %+v", cfg)
	}
	env["HUGGINGFOX_PROXY_CACHE_TTL"] = "soon"
	if _, err := parseFlags(nil, lookup); err == nil || !strings.Contains(err.Error(), "HUGGINGFOX_PROXY_CACHE_TTL") {
		t.Errorf("invalid environment value: %v", err)
	}
}

func TestParseFlagsRejectsUnknown(t *testing.T) {
	if _, err := parseFlags([]string{"-s3-bucket", "x"}, noEnv); err == nil {
		t.Error("unknown flag accepted")
	}
}
