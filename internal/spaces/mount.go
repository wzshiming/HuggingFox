package spaces

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func validMount(m Mount) error {
	if !idPattern.MatchString(m.ID) || (m.Type != "models" && m.Type != "datasets") || m.Revision == "" || strings.ContainsAny(m.Revision, "/.") {
		return fmt.Errorf("invalid mount %+v", m)
	}
	return nil
}

// cacheName is a repository's directory in a Hugging Face cache.
func cacheName(m Mount) string {
	kind := "models"
	if m.Type == "datasets" {
		kind = "datasets"
	}
	return kind + "--" + strings.ReplaceAll(m.ID, "/", "--")
}

// linkSnapshot makes a mounted repository the cached snapshot of its revision in a Hugging Face cache,
// so huggingface_hub reads the mount instead of downloading.
func linkSnapshot(cache string, m Mount, mp string) error {
	dir := filepath.Join(cache, cacheName(m))
	for _, d := range []string{"refs", "snapshots"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "refs", "main"), []byte(m.Revision), 0o644); err != nil {
		return err
	}
	link := filepath.Join(dir, "snapshots", m.Revision)
	_ = os.Remove(link)
	return os.Symlink(mp, link)
}
