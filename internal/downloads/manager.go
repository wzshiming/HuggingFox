// Package downloads runs the hub's own queue of LFS downloads from a pull mirror's source: ordered,
// pausable and resumable with Range requests, each finished file ingested into the hub's Xet storage.
package downloads

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"
)

type State string

const (
	Queued  State = "queued"
	Running State = "running"
	Paused  State = "paused"
	Waiting State = "waiting" // the mirror's own on-demand download of the same content is in flight
	Done    State = "done"
	Failed  State = "failed"
)

// Job downloads one LFS object; the queue's order is its priority.
type Job struct {
	ID         string     `json:"id"`
	Repo       string     `json:"repo"` // storage name: owner/name, datasets/owner/name, spaces/owner/name
	Commit     string     `json:"commit"`
	Path       string     `json:"path"`
	OID        string     `json:"oid"`
	Size       int64      `json:"size"`
	Downloaded int64      `json:"downloaded"`
	State      State      `json:"state"`
	Error      string     `json:"error,omitempty"`
	AddedAt    time.Time  `json:"addedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`

	cancel context.CancelFunc
}

func (j *Job) active() bool { return j.State == Running || j.State == Waiting }

// Item is a file to download.
type Item struct {
	Repo, Commit, Path, OID string
	Size                    int64
}

// Store holds finished objects.
type Store interface {
	// FileHash returns the xet hash of a stored object, "" when absent.
	FileHash(ctx context.Context, oid string) string
	// PutObject verifies the content against oid and size and stores it.
	PutObject(ctx context.Context, oid string, r io.Reader, size int64) error
}

// Upstream locates a file at the mirror's source.
type Upstream interface {
	Request(ctx context.Context, repo, commit, path string) (*http.Request, error)
}

// Engine reports the mirror's own on-demand downloads in flight, bytes by OID.
type Engine interface {
	Spooled() map[string]int64
}

type Config struct {
	Dir         string // queue file and partial downloads
	Concurrency int
	Client      *http.Client
	Tick        time.Duration // scheduler and waiting-job check interval; 0 means 1s
	OnStored    func()        // called after a download is stored
}

// MaxConcurrency bounds the number of simultaneous downloads.
const MaxConcurrency = 16

const keepFinished = 200

type Manager struct {
	cfg    Config
	store  Store
	up     Upstream
	engine Engine

	mu          sync.Mutex
	saveMu      sync.Mutex // serializes queue file writes
	jobs        []*Job
	concurrency int
	wake        chan struct{}
	ctx         context.Context
	stop        context.CancelFunc
	wg          sync.WaitGroup
}

var oidPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// New loads the queue saved in cfg.Dir; downloads that were running resume from their partial files.
func New(cfg Config, store Store, up Upstream, engine Engine) (*Manager, error) {
	if cfg.Client == nil {
		cfg.Client = http.DefaultClient
	}
	if cfg.Tick == 0 {
		cfg.Tick = time.Second
	}
	if err := os.MkdirAll(cfg.Dir, 0o755); err != nil {
		return nil, fmt.Errorf("downloads: %w", err)
	}
	m := &Manager{cfg: cfg, store: store, up: up, engine: engine, concurrency: clamp(cfg.Concurrency), wake: make(chan struct{}, 1)}
	data, err := os.ReadFile(m.queueFile())
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("downloads: %w", err)
	default:
		var saved struct {
			Concurrency int    `json:"concurrency"`
			Jobs        []*Job `json:"jobs"`
		}
		if err := json.Unmarshal(data, &saved); err != nil {
			return nil, fmt.Errorf("downloads: %s: %w", m.queueFile(), err)
		}
		if saved.Concurrency > 0 {
			m.concurrency = clamp(saved.Concurrency)
		}
		for _, j := range saved.Jobs {
			if j.active() {
				j.State = Queued
			}
			m.jobs = append(m.jobs, j)
		}
	}
	return m, nil
}

func clamp(n int) int { return min(max(n, 1), MaxConcurrency) }

func (m *Manager) queueFile() string { return filepath.Join(m.cfg.Dir, "queue.json") }

func (m *Manager) partFile(oid string) string { return filepath.Join(m.cfg.Dir, oid+".part") }

// Start runs the scheduler until Close.
func (m *Manager) Start(ctx context.Context) {
	m.ctx, m.stop = context.WithCancel(ctx)
	m.wg.Add(1)
	go m.schedule()
}

// Close stops every download, keeping partial files, and waits for them.
func (m *Manager) Close() {
	if m.stop != nil {
		m.stop()
	}
	m.wg.Wait()
}

func (m *Manager) poke() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) schedule() {
	defer m.wg.Done()
	t := time.NewTicker(m.cfg.Tick)
	defer t.Stop()
	for {
		m.checkWaiting()
		m.startNext()
		select {
		case <-m.ctx.Done():
			return
		case <-m.wake:
		case <-t.C:
		}
	}
}

// startNext starts the first queued jobs in order while slots are free.
func (m *Manager) startNext() {
	m.mu.Lock()
	defer m.mu.Unlock()
	running := 0
	for _, j := range m.jobs {
		if j.State == Running {
			running++
		}
	}
	for _, j := range m.jobs {
		if running >= m.concurrency {
			return
		}
		if j.State != Queued {
			continue
		}
		ctx, cancel := context.WithCancel(m.ctx)
		j.State, j.Error, j.cancel = Running, "", cancel
		running++
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.run(ctx, j)
		}()
	}
}

// checkWaiting finishes jobs whose content the mirror stored meanwhile, and requeues those it gave up on.
func (m *Manager) checkWaiting() {
	m.mu.Lock()
	var waiting []*Job
	for _, j := range m.jobs {
		if j.State == Waiting {
			waiting = append(waiting, j)
		}
	}
	m.mu.Unlock()
	if len(waiting) == 0 {
		return
	}
	spooled := m.spooled()
	changed := false
	for _, j := range waiting {
		stored := m.store.FileHash(m.ctx, j.OID) != ""
		n, inFlight := spooled[j.OID]
		m.mu.Lock()
		if j.State == Waiting {
			switch {
			case stored:
				m.finish(j)
				changed = true
			case inFlight:
				j.Downloaded = min(n, j.Size)
			default:
				j.State = Queued
				changed = true
			}
		}
		m.mu.Unlock()
	}
	if changed {
		m.save()
		m.poke()
	}
}

func (m *Manager) spooled() map[string]int64 {
	if m.engine == nil {
		return nil
	}
	return m.engine.Spooled()
}

func (m *Manager) finish(j *Job) {
	now := time.Now().UTC()
	j.State, j.Error, j.Downloaded, j.FinishedAt, j.cancel = Done, "", j.Size, &now, nil
}

// run downloads one job; a pause or removal cancels ctx and has already set the job's state.
func (m *Manager) run(ctx context.Context, j *Job) {
	err := m.download(ctx, j)
	m.mu.Lock()
	switch {
	case ctx.Err() != nil && m.ctx.Err() == nil:
		// paused or removed: the caller set the state
	case ctx.Err() != nil:
		j.State = Queued // shutting down: resume next start
	case errors.Is(err, errWaiting):
		j.State = Waiting
	case err != nil:
		j.State, j.Error = Failed, err.Error()
		slog.Warn("Download failed", "repo", j.Repo, "path", j.Path, "error", err)
	default:
		m.finish(j)
		slog.Info("Download stored", "repo", j.Repo, "path", j.Path, "size", j.Size)
		if m.cfg.OnStored != nil {
			defer m.cfg.OnStored()
		}
	}
	if j.State != Running {
		j.cancel = nil
	}
	m.mu.Unlock()
	m.save()
	m.poke()
}

var errWaiting = errors.New("the mirror is downloading this content")

func (m *Manager) progress(j *Job, n int64) {
	m.mu.Lock()
	j.Downloaded = n
	m.mu.Unlock()
}

func (m *Manager) download(ctx context.Context, j *Job) error {
	if m.store.FileHash(ctx, j.OID) != "" {
		return nil
	}
	if _, ok := m.spooled()[j.OID]; ok {
		return errWaiting
	}
	part := m.partFile(j.OID)
	f, err := os.OpenFile(part, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	offset, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if offset > j.Size {
		if err := f.Truncate(0); err != nil {
			return err
		}
		offset, _ = f.Seek(0, io.SeekStart)
	}
	m.progress(j, offset)
	if offset < j.Size {
		if offset, err = m.fetch(ctx, j, f, offset); err != nil {
			return err
		}
	}
	if offset != j.Size {
		return fmt.Errorf("downloaded %d of %d bytes", offset, j.Size)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := m.store.PutObject(ctx, j.OID, f, j.Size); err != nil {
		if ctx.Err() == nil {
			_ = os.Remove(part) // corrupt or mismatching bytes are not resumed
		}
		return fmt.Errorf("store: %w", err)
	}
	_ = f.Close()
	_ = os.Remove(part)
	return nil
}

// fetch appends the rest of the file from offset, restarting from zero when the source ignores the range.
func (m *Manager) fetch(ctx context.Context, j *Job, f *os.File, offset int64) (int64, error) {
	req, err := m.up.Request(ctx, j.Repo, j.Commit, j.Path)
	if err != nil {
		return offset, err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	res, err := m.cfg.Client.Do(req)
	if err != nil {
		return offset, err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusPartialContent && offset > 0:
	case res.StatusCode == http.StatusOK:
		if err := f.Truncate(0); err != nil {
			return offset, err
		}
		if offset, err = f.Seek(0, io.SeekStart); err != nil {
			return offset, err
		}
		m.progress(j, 0)
	default:
		body, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return offset, fmt.Errorf("source answered %s: %s", res.Status, body)
	}
	buf := make([]byte, 256<<10)
	for {
		n, rerr := res.Body.Read(buf)
		if n > 0 {
			if offset+int64(n) > j.Size {
				return offset, fmt.Errorf("source sent more than %d bytes", j.Size)
			}
			if _, err := f.Write(buf[:n]); err != nil {
				return offset, err
			}
			offset += int64(n)
			m.progress(j, offset)
		}
		if rerr == io.EOF {
			return offset, nil
		}
		if rerr != nil {
			return offset, rerr
		}
	}
}

func newID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Add queues items at the end, skipping objects already stored or queued; it returns the jobs added.
func (m *Manager) Add(ctx context.Context, items []Item) ([]Job, error) {
	for _, it := range items {
		if !oidPattern.MatchString(it.OID) || it.Size < 0 || it.Repo == "" || it.Path == "" || it.Commit == "" {
			return nil, fmt.Errorf("invalid download %+v", it)
		}
	}
	var added []Job
	for _, it := range items {
		if m.store.FileHash(ctx, it.OID) != "" {
			continue
		}
		m.mu.Lock()
		dup := slices.ContainsFunc(m.jobs, func(j *Job) bool { return j.OID == it.OID && j.State != Done })
		if !dup {
			j := &Job{ID: newID(), Repo: it.Repo, Commit: it.Commit, Path: it.Path, OID: it.OID, Size: it.Size, State: Queued, AddedAt: time.Now().UTC()}
			m.jobs = append(m.jobs, j)
			added = append(added, *j)
		}
		m.mu.Unlock()
	}
	if len(added) > 0 {
		m.save()
		m.poke()
	}
	return added, nil
}

// View is a snapshot of the queue.
type View struct {
	Concurrency int        `json:"concurrency"`
	Jobs        []Job      `json:"jobs"`
	Engine      []Inflight `json:"engine"`
}

// Inflight is one of the mirror's own on-demand downloads; Repo, Path and Size are filled when known.
type Inflight struct {
	OID        string `json:"oid"`
	Downloaded int64  `json:"downloaded"`
	Repo       string `json:"repo,omitempty"`
	Path       string `json:"path,omitempty"`
	Size       int64  `json:"size,omitempty"`
}

// Snapshot returns the queue in order and the mirror's downloads not driven by the queue.
func (m *Manager) Snapshot() View {
	spooled := m.spooled()
	m.mu.Lock()
	v := View{Concurrency: m.concurrency, Jobs: make([]Job, 0, len(m.jobs)), Engine: []Inflight{}}
	own := map[string]bool{}
	for _, j := range m.jobs {
		c := *j
		c.cancel = nil
		v.Jobs = append(v.Jobs, c)
		if j.State == Waiting {
			own[j.OID] = true
		}
	}
	m.mu.Unlock()
	for oid, n := range spooled {
		if !own[oid] {
			v.Engine = append(v.Engine, Inflight{OID: oid, Downloaded: n})
		}
	}
	slices.SortFunc(v.Engine, func(a, b Inflight) int { return int(b.Downloaded - a.Downloaded) })
	return v
}

// Downloaded returns the bytes the queue holds of an object it has not stored yet.
func (m *Manager) Downloaded(oid string) (int64, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range m.jobs {
		if j.OID == oid && j.State != Done && j.Downloaded > 0 {
			return j.Downloaded, true
		}
	}
	return 0, false
}

var ErrNotFound = errors.New("no such download")

func (m *Manager) find(id string) (int, *Job) {
	i := slices.IndexFunc(m.jobs, func(j *Job) bool { return j.ID == id })
	if i < 0 {
		return -1, nil
	}
	return i, m.jobs[i]
}

// update applies f to the job under the lock, then saves and wakes the scheduler.
func (m *Manager) update(id string, f func(i int, j *Job) error) error {
	m.mu.Lock()
	i, j := m.find(id)
	if j == nil {
		m.mu.Unlock()
		return ErrNotFound
	}
	err := f(i, j)
	m.mu.Unlock()
	if err == nil {
		m.save()
		m.poke()
	}
	return err
}

func (m *Manager) pauseLocked(j *Job) {
	if j.State == Queued || j.active() {
		if j.cancel != nil {
			j.cancel()
			j.cancel = nil
		}
		j.State = Paused
	}
}

func (m *Manager) Pause(id string) error {
	return m.update(id, func(_ int, j *Job) error {
		if j.State == Done || j.State == Failed {
			return fmt.Errorf("download is %s", j.State)
		}
		m.pauseLocked(j)
		return nil
	})
}

// Resume requeues a paused or failed download; it continues from its partial file.
func (m *Manager) Resume(id string) error {
	return m.update(id, func(_ int, j *Job) error {
		if j.State != Paused && j.State != Failed {
			return fmt.Errorf("download is %s", j.State)
		}
		j.State, j.Error = Queued, ""
		return nil
	})
}

// Remove cancels a download and deletes its partial file.
func (m *Manager) Remove(id string) error {
	var part string
	err := m.update(id, func(i int, j *Job) error {
		if j.cancel != nil {
			j.cancel()
		}
		if j.State != Done {
			part = m.partFile(j.OID)
		}
		m.jobs = slices.Delete(m.jobs, i, i+1)
		return nil
	})
	if part != "" {
		m.removePart(part)
	}
	return err
}

// removePart deletes a partial file unless another job of the same object still uses it.
func (m *Manager) removePart(part string) {
	m.mu.Lock()
	used := slices.ContainsFunc(m.jobs, func(j *Job) bool { return m.partFile(j.OID) == part && j.State != Done })
	m.mu.Unlock()
	if !used {
		_ = os.Remove(part)
	}
}

// Move reorders a download: top, up, down or bottom.
func (m *Manager) Move(id, where string) error {
	return m.update(id, func(i int, j *Job) error {
		to := i
		switch where {
		case "top":
			to = 0
		case "up":
			to = max(i-1, 0)
		case "down":
			to = min(i+1, len(m.jobs)-1)
		case "bottom":
			to = len(m.jobs) - 1
		default:
			return fmt.Errorf("invalid move %q", where)
		}
		m.jobs = slices.Insert(slices.Delete(m.jobs, i, i+1), to, j)
		return nil
	})
}

// PauseAll pauses every download not finished; ResumeAll requeues every paused one.
func (m *Manager) PauseAll() {
	m.mu.Lock()
	for _, j := range m.jobs {
		m.pauseLocked(j)
	}
	m.mu.Unlock()
	m.save()
}

func (m *Manager) ResumeAll() {
	m.mu.Lock()
	for _, j := range m.jobs {
		if j.State == Paused {
			j.State = Queued
		}
	}
	m.mu.Unlock()
	m.save()
	m.poke()
}

// ClearFinished drops done downloads from the list.
func (m *Manager) ClearFinished() {
	m.mu.Lock()
	m.jobs = slices.DeleteFunc(m.jobs, func(j *Job) bool { return j.State == Done })
	m.mu.Unlock()
	m.save()
}

// SetConcurrency changes how many downloads run at once; running ones beyond it finish undisturbed.
func (m *Manager) SetConcurrency(n int) int {
	m.mu.Lock()
	m.concurrency = clamp(n)
	n = m.concurrency
	m.mu.Unlock()
	m.save()
	m.poke()
	return n
}

// save writes the queue atomically, trimming the oldest finished downloads.
func (m *Manager) save() {
	m.saveMu.Lock()
	defer m.saveMu.Unlock()
	m.mu.Lock()
	done := 0
	for i := len(m.jobs) - 1; i >= 0; i-- {
		if m.jobs[i].State == Done {
			if done++; done > keepFinished {
				m.jobs = slices.Delete(m.jobs, i, i+1)
			}
		}
	}
	data, err := json.Marshal(struct {
		Concurrency int    `json:"concurrency"`
		Jobs        []*Job `json:"jobs"`
	}{m.concurrency, m.jobs})
	m.mu.Unlock()
	if err != nil {
		slog.Error("Save download queue", "error", err)
		return
	}
	tmp := m.queueFile() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err == nil {
		err = os.Rename(tmp, m.queueFile())
		if err != nil {
			slog.Error("Save download queue", "error", err)
		}
	} else {
		slog.Error("Save download queue", "error", err)
	}
}
