package hub

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func pointerFor(oid string, size int) string {
	return "version https://git-lfs.github.com/spec/v1\noid sha256:" + oid + "\nsize " + strconv.Itoa(size) + "\n"
}

func TestLFSEntriesCarryXetHashAndMirrorProgress(t *testing.T) {
	stored, pending, unknown := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	var repos []string
	h, st := newHub(t, Options{ObjectStatus: func(ctx context.Context, repoName, oid string) ObjectStatus {
		repos = append(repos, repoName)
		switch oid {
		case stored:
			return ObjectStatus{XetHash: "xet-" + oid[:4]}
		case pending:
			return ObjectStatus{Pending: true, Downloaded: 1 << 30} // clamped to the object's size
		}
		return ObjectStatus{}
	}})
	seed(t, st, "alice/m1", map[string]string{
		"README.md":      "# m1\n",
		"stored.bin":     pointerFor(stored, 1000),
		"sub/pending.gz": pointerFor(pending, 2000),
		"unknown.bin":    pointerFor(unknown, 3000),
	}, day1)

	var entries []map[string]any
	decode(t, do(t, h, http.MethodGet, "/api/models/alice/m1/tree/main?recursive=true", ""), http.StatusOK, &entries)
	byPath := map[string]map[string]any{}
	for _, e := range entries {
		byPath[e["path"].(string)] = e
	}
	if byPath["stored.bin"]["xetHash"] != "xet-aaaa" || byPath["stored.bin"]["downloaded"] != nil {
		t.Errorf("stored entry %v", byPath["stored.bin"])
	}
	if byPath["sub/pending.gz"]["downloaded"] != float64(2000) || byPath["sub/pending.gz"]["xetHash"] != nil {
		t.Errorf("pending entry %v", byPath["sub/pending.gz"])
	}
	for _, p := range []string{"unknown.bin", "README.md"} {
		if byPath[p]["xetHash"] != nil || byPath[p]["downloaded"] != nil {
			t.Errorf("%s annotated: %v", p, byPath[p])
		}
	}
	if len(repos) == 0 || repos[0] != "alice/m1" {
		t.Errorf("status asked for %v", repos)
	}

	var infos []map[string]any
	decode(t, do(t, h, http.MethodPost, "/api/models/alice/m1/paths-info/main", `{"paths":["stored.bin","sub/pending.gz"]}`, "Content-Type", "application/json"), http.StatusOK, &infos)
	if len(infos) != 2 || infos[0]["xetHash"] != "xet-aaaa" || infos[1]["downloaded"] != float64(2000) {
		t.Errorf("paths-info %v", infos)
	}
}

func TestLFSEntriesWithoutObjectStatus(t *testing.T) {
	h, st := newHub(t, Options{})
	seed(t, st, "alice/m1", map[string]string{"w.bin": pointerFor(strings.Repeat("a", 64), 10)}, day1)
	rec := do(t, h, http.MethodGet, "/api/models/alice/m1/tree/main", "")
	if strings.Contains(rec.Body.String(), "xetHash") || strings.Contains(rec.Body.String(), "downloaded") {
		t.Errorf("annotated without a status hook: %s", rec.Body)
	}
}
