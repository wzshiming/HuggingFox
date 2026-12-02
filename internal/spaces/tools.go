package spaces

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
)

// tool is a program the host runner needs, found on PATH or downloaded from a pinned, checksummed release.
type tool struct {
	name    string
	version string
	// assets maps GOOS/GOARCH to the release file and its sha256.
	assets map[string][2]string
	url    func(asset string) string
	// member is the path of the program inside a .tar.gz asset; empty for a bare binary.
	member func(asset string) string
}

var (
	uvTool = tool{
		name: "uv", version: "0.13.12",
		assets: map[string][2]string{
			"darwin/arm64": {"uv-aarch64-apple-darwin.tar.gz", "d905e1a64548255c3ed1235fc933e5f7d0d5b7351d2b458c715d47577fe1412c"},
			"darwin/amd64": {"uv-x86_64-apple-darwin.tar.gz", "ed4e96c5b2c69dc1d3f0866ad5e3b659eeb6bd3e0f2dcf60b7c7d8fa39e77e72"},
			"linux/amd64":  {"uv-x86_64-unknown-linux-musl.tar.gz", "0161ae6528adaf5e9d4520bdbe8d55f88de35a3ee6e1ec2db6da9b0358e859f1"},
			"linux/arm64":  {"uv-aarch64-unknown-linux-musl.tar.gz", "a7045ebd5c321a7682c7e4c0eb7e091ac5ce3596967323c5e408962197f34bfd"},
		},
		url: func(asset string) string {
			return "https://github.com/astral-sh/uv/releases/download/0.13.12/" + asset
		},
		member: func(asset string) string { return asset[:len(asset)-len(".tar.gz")] + "/uv" },
	}
	hfMountNFSTool = tool{
		name: "hf-mount-nfs", version: "v0.13.1",
		assets: map[string][2]string{
			"darwin/arm64": {"hf-mount-nfs-arm64-apple-darwin", "9883db44ca685b34c5c6fbee7b3060f86344bf45b95b929ff729ca687ce8576e"},
			"linux/amd64":  {"hf-mount-nfs-x86_64-linux", "049e5e5e98963485cd8196a5eeeaf21b25d0e7446303d09b048939c8fa689ccd"},
			"linux/arm64":  {"hf-mount-nfs-aarch64-linux", "b7fadff90a5371b5d6609dc45d9469c13ba4b6dda5f165622113f18da97d45e4"},
		},
		url: func(asset string) string {
			return "https://github.com/huggingface/hf-mount/releases/download/v0.13.1/" + asset
		},
	}
)

// toolBox resolves tools once per process; downloads land in dir.
type toolBox struct {
	dir    string
	client *http.Client
	mu     sync.Mutex
	found  map[string]string
}

func newToolBox(dir string) *toolBox {
	return &toolBox{dir: dir, client: http.DefaultClient, found: map[string]string{}}
}

// supported reports whether t has a release for this platform (or might be on PATH).
func (t tool) supported() bool {
	_, ok := t.assets[runtime.GOOS+"/"+runtime.GOARCH]
	return ok
}

// path returns the tool's program: on PATH, already downloaded, or downloaded now into the tool box.
func (b *toolBox) path(ctx context.Context, t tool, log io.Writer) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if p, ok := b.found[t.name]; ok {
		return p, nil
	}
	if p, err := exec.LookPath(t.name); err == nil {
		b.found[t.name] = p
		return p, nil
	}
	asset, ok := t.assets[runtime.GOOS+"/"+runtime.GOARCH]
	if !ok {
		return "", fmt.Errorf("%s is not on PATH and has no release for %s/%s", t.name, runtime.GOOS, runtime.GOARCH)
	}
	dst := filepath.Join(b.dir, t.name+"-"+t.version, t.name)
	if _, err := os.Stat(dst); err == nil {
		b.found[t.name] = dst
		return dst, nil
	}
	fmt.Fprintf(log, "Downloading %s %s\n", t.name, t.version)
	if err := b.download(ctx, t, asset[0], asset[1], dst); err != nil {
		return "", fmt.Errorf("download %s: %w", t.name, err)
	}
	b.found[t.name] = dst
	return dst, nil
}

func (b *toolBox) download(ctx context.Context, t tool, asset, sum, dst string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.url(asset), nil)
	if err != nil {
		return err
	}
	res, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", req.URL, res.Status)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".download-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), res.Body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return fmt.Errorf("%s: checksum %s, want %s", asset, got, sum)
	}
	if t.member == nil {
		if err := os.Chmod(tmp.Name(), 0o755); err != nil {
			return err
		}
		return os.Rename(tmp.Name(), dst)
	}
	return extractMember(tmp.Name(), t.member(asset), dst)
}

// extractMember copies one file out of a .tar.gz.
func extractMember(archive, member, dst string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%s is not in the archive", member)
		}
		if err != nil {
			return err
		}
		if hdr.Name != member && hdr.Name != "./"+member {
			continue
		}
		tmp := dst + ".tmp"
		out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil {
			out.Close()
			return err
		}
		if err := out.Close(); err != nil {
			return err
		}
		return os.Rename(tmp, dst)
	}
}
