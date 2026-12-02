// Package usage reports how much storage each repository and organization takes on the hub,
// and evicts a pull mirror's stored copies so they are fetched again on demand.
package usage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/util"
	"github.com/matrixhub-ai/hfd/pkg/repository"

	"github.com/wzshiming/HuggingFox/internal/hub"
)

// Objects is the LFS object store as the report needs it.
type Objects interface {
	// FileHash returns the xet hash of a stored object, "" when absent.
	FileHash(ctx context.Context, oid string) string
	// Unlink drops a stored object so the next GC sweep reclaims its data.
	Unlink(ctx context.Context, oid string) (bool, error)
	// IsMirror reports whether a repository is pulled from a mirror source, so its content can be fetched again.
	IsMirror(ctx context.Context, repoName string) bool
}

// Count is a number of objects and their bytes.
type Count struct {
	Count int   `json:"count"`
	Bytes int64 `json:"bytes"`
}

func (c *Count) add(o Count) { c.Count += o.Count; c.Bytes += o.Bytes }

// Repo is one repository's footprint.
type Repo struct {
	Type   string `json:"type"` // model, dataset or space
	ID     string `json:"id"`
	Mirror bool   `json:"mirror"`
	Git    int64  `json:"git"`    // the git repository on disk
	LFS    Count  `json:"lfs"`    // LFS objects its history names
	Stored Count  `json:"stored"` // of those, held in Xet storage
	// Exclusive is the stored bytes no other repository names: what deleting or evicting it frees.
	Exclusive int64 `json:"exclusive"`

	name string // storage name
	oids map[string]int64
}

// Org sums its repositories.
type Org struct {
	Name      string `json:"name"`
	Repos     int    `json:"repos"`
	Git       int64  `json:"git"`
	LFS       Count  `json:"lfs"`
	Stored    Count  `json:"stored"`
	Exclusive int64  `json:"exclusive"`
}

type Report struct {
	GeneratedAt time.Time `json:"generatedAt"`
	Orgs        []Org     `json:"orgs"`  // most stored first
	Repos       []Repo    `json:"repos"` // most stored first
}

// Scanner computes reports and caches the latest for TTL.
type Scanner struct {
	fs      billy.Filesystem
	objects Objects
	ttl     time.Duration

	mu     sync.Mutex
	report *Report
}

func NewScanner(fs billy.Filesystem, objects Objects, ttl time.Duration) *Scanner {
	return &Scanner{fs: fs, objects: objects, ttl: ttl}
}

var types = []struct{ dir, typ string }{{"models", "model"}, {"datasets", "dataset"}, {"spaces", "space"}}

// StorageName maps a repository type and id to its name on disk.
func StorageName(typ, id string) string {
	switch typ {
	case "dataset":
		return "datasets/" + id
	case "space":
		return "spaces/" + id
	}
	return id
}

// Invalidate drops the cached report.
func (s *Scanner) Invalidate() {
	s.mu.Lock()
	s.report = nil
	s.mu.Unlock()
}

// Report returns the cached report while fresh, else scans every repository.
func (s *Scanner) Report(ctx context.Context) (*Report, error) {
	s.mu.Lock()
	r := s.report
	s.mu.Unlock()
	if r != nil && time.Since(r.GeneratedAt) < s.ttl {
		return r, nil
	}
	r, err := s.scan(ctx)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.report = r
	s.mu.Unlock()
	return r, nil
}

func (s *Scanner) scan(ctx context.Context) (*Report, error) {
	var repos []Repo
	for _, t := range types {
		refs, err := hub.ListRepos(ctx, s.fs, t.dir)
		if err != nil {
			return nil, err
		}
		for _, ref := range refs {
			r, err := s.repo(ctx, t.typ, ref.ID, ref.Path)
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				continue // a broken repository does not hide the others
			}
			repos = append(repos, r)
		}
	}
	refs := map[string]int{}
	for _, r := range repos {
		for oid := range r.oids {
			refs[oid]++
		}
	}
	orgs := map[string]*Org{}
	for i := range repos {
		r := &repos[i]
		for oid, size := range r.oids {
			if refs[oid] == 1 && s.objects.FileHash(ctx, oid) != "" {
				r.Exclusive += size
			}
		}
		owner, _, _ := strings.Cut(r.ID, "/")
		o := orgs[owner]
		if o == nil {
			o = &Org{Name: owner}
			orgs[owner] = o
		}
		o.Repos++
		o.Git += r.Git
		o.LFS.add(r.LFS)
		o.Stored.add(r.Stored)
		o.Exclusive += r.Exclusive
	}
	report := &Report{GeneratedAt: time.Now().UTC(), Repos: repos, Orgs: make([]Org, 0, len(orgs))}
	if report.Repos == nil {
		report.Repos = []Repo{}
	}
	for _, o := range orgs {
		report.Orgs = append(report.Orgs, *o)
	}
	footprint := func(stored, git int64) int64 { return stored + git }
	slices.SortFunc(report.Repos, func(a, b Repo) int {
		return cmpDesc(footprint(a.Stored.Bytes, a.Git), footprint(b.Stored.Bytes, b.Git), a.ID, b.ID)
	})
	slices.SortFunc(report.Orgs, func(a, b Org) int {
		return cmpDesc(footprint(a.Stored.Bytes, a.Git), footprint(b.Stored.Bytes, b.Git), a.Name, b.Name)
	})
	return report, nil
}

func cmpDesc(a, b int64, ka, kb string) int {
	switch {
	case a > b:
		return -1
	case a < b:
		return 1
	}
	return strings.Compare(ka, kb)
}

// repo measures one repository; Exclusive needs the whole hub and stays 0.
func (s *Scanner) repo(ctx context.Context, typ, id, path string) (Repo, error) {
	r := Repo{Type: typ, ID: id, name: StorageName(typ, id), oids: map[string]int64{}}
	err := util.Walk(s.fs, path, func(_ string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			r.Git += fi.Size()
		}
		return ctx.Err()
	})
	if err != nil {
		return r, err
	}
	repo, err := repository.Open(s.fs, path)
	if err != nil {
		return r, err
	}
	ptrs, err := repo.ScanLFSPointers(ctx)
	if err != nil {
		return r, err
	}
	for _, p := range ptrs {
		if _, seen := r.oids[p.OID()]; seen {
			continue
		}
		r.oids[p.OID()] = p.Size()
		r.LFS.add(Count{1, p.Size()})
		if s.objects.FileHash(ctx, p.OID()) != "" {
			r.Stored.add(Count{1, p.Size()})
		}
	}
	r.Mirror = s.objects.IsMirror(ctx, r.name)
	return r, nil
}

// Repo measures a single repository without the hub-wide Exclusive figure.
func (s *Scanner) Repo(ctx context.Context, typ, id string) (Repo, error) {
	path := repository.ResolvePath(StorageName(typ, id))
	if path == "" || !repository.IsRepository(s.fs, path) {
		return Repo{}, repository.ErrRepositoryNotExists
	}
	return s.repo(ctx, typ, id, path)
}

// Evicted reports what Evict dropped.
type Evicted struct {
	Unlinked Count `json:"unlinked"`
}

var ErrNotMirror = errors.New("only a pull mirror's repositories can be evicted: their content can be fetched again")

// Evict drops the stored objects only this pull-mirrored repository names; a GC sweep then reclaims their
// data, and the mirror fetches them again on their next read.
func (s *Scanner) Evict(ctx context.Context, typ, id string) (Evicted, error) {
	name := StorageName(typ, id)
	if !s.objects.IsMirror(ctx, name) {
		return Evicted{}, ErrNotMirror
	}
	s.Invalidate()
	report, err := s.Report(ctx)
	if err != nil {
		return Evicted{}, err
	}
	refs := map[string]int{}
	var target *Repo
	for i := range report.Repos {
		r := &report.Repos[i]
		for oid := range r.oids {
			refs[oid]++
		}
		if r.name == name {
			target = r
		}
	}
	if target == nil {
		return Evicted{}, fmt.Errorf("%s %s: %w", typ, id, repository.ErrRepositoryNotExists)
	}
	var out Evicted
	for oid, size := range target.oids {
		if refs[oid] != 1 {
			continue
		}
		ok, err := s.objects.Unlink(ctx, oid)
		if err != nil {
			return out, err
		}
		if ok {
			out.Unlinked.add(Count{1, size})
		}
	}
	s.Invalidate()
	return out, nil
}
