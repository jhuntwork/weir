package main

import (
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// LogStore keeps the full output of commands on disk so a bounded response can
// always be followed up without rerunning the command. Logs are gzip
// compressed as they are written, grouped by project, and garbage collected
// against a budget derived from free disk space.
//
// Layout: <root>/<project>/<id>.log.gz and <root>/<project>/<id>.json (metadata).
// Several weir processes may share one root, so every sweep rescans the disk
// instead of trusting an in-memory index.

// LogStoreConfig holds the tunables. Zero values select the defaults.
type LogStoreConfig struct {
	Root string

	// BudgetBytes fixes the budget and disables the adaptive calculation.
	BudgetBytes int64
	// FreeFraction is the share of (free + used) space on the volume the store
	// may use. Default 0.02, clamped to [BudgetFloor, BudgetMax].
	FreeFraction float64
	BudgetFloor  int64 // default 64 MiB
	BudgetMax    int64 // default 4 GiB

	HighMark float64 // start evicting above this share of the budget. Default 1.0
	LowMark  float64 // evict down to this share of the budget. Default 0.8

	MinAge     time.Duration // nothing younger than this is evicted. Default 10m
	KeepRecent int           // newest logs per project that are always kept. Default 20

	// A single log may use at most FairShare of the budget (default 0.25). Past
	// that, only the first HeadBytes and last TailBytes are kept (both default
	// to 8 MiB and shrink with the budget).
	FairShare float64
	HeadBytes int64
	TailBytes int64

	PinTTL      time.Duration // default pin lifetime. Default 7d
	PinMaxBytes int64         // cap on total pinned bytes. Default half the budget
	StaleTmp    time.Duration // age at which abandoned temp files are removed. Default 1h
}

func (c *LogStoreConfig) applyDefaults() {
	if c.FreeFraction <= 0 {
		c.FreeFraction = 0.02
	}
	if c.BudgetFloor <= 0 {
		c.BudgetFloor = 64 << 20
	}
	if c.BudgetMax <= 0 {
		c.BudgetMax = 4 << 30
	}
	if c.HighMark <= 0 {
		c.HighMark = 1.0
	}
	if c.LowMark <= 0 || c.LowMark > c.HighMark {
		c.LowMark = 0.8 * c.HighMark
	}
	if c.MinAge <= 0 {
		c.MinAge = 10 * time.Minute
	}
	if c.KeepRecent <= 0 {
		c.KeepRecent = 20
	}
	if c.FairShare <= 0 {
		c.FairShare = 0.25
	}
	if c.HeadBytes <= 0 {
		c.HeadBytes = 8 << 20
	}
	if c.TailBytes <= 0 {
		c.TailBytes = 8 << 20
	}
	if c.PinTTL <= 0 {
		c.PinTTL = 7 * 24 * time.Hour
	}
	if c.StaleTmp <= 0 {
		c.StaleTmp = time.Hour
	}
}

// logEnv holds the process-level dependencies that tests replace.
type logEnv struct {
	Now       func() time.Time
	FreeBytes func(dir string) (uint64, error)
}

func defaultLogEnv() logEnv {
	return logEnv{Now: time.Now, FreeBytes: freeDiskBytes}
}

// LogMeta describes one stored log.
type LogMeta struct {
	ID           string     `json:"id"`
	Project      string     `json:"project"`
	Command      string     `json:"command"`
	CreatedAt    time.Time  `json:"created_at"`
	LastAccess   time.Time  `json:"last_access"`
	ExitCode     int        `json:"exit_code"`
	Failed       bool       `json:"failed"`        // non-zero exit, timeout or cancelled
	FitResponse  bool       `json:"fit_response"`  // the caller already saw the whole output
	RawBytes     int64      `json:"raw_bytes"`     // bytes produced by the command
	Lines        int64      `json:"lines"`         // lines in the stored log, as read back
	StoredBytes  int64      `json:"stored_bytes"`  // compressed bytes on disk
	OmittedBytes int64      `json:"omitted_bytes"` // bytes dropped from the middle of an oversized log
	PinnedUntil  *time.Time `json:"pinned_until,omitempty"`
}

func (m *LogMeta) pinned(now time.Time) bool {
	return m.PinnedUntil != nil && now.Before(*m.PinnedUntil)
}

// LogStats are cumulative counters for metrics.
type LogStats struct {
	BytesWritten int64 // compressed bytes committed
	BytesEvicted int64
	LogsEvicted  int64
}

// SweepResult reports what one garbage collection pass did.
type SweepResult struct {
	Budget      int64
	Usage       int64 // stored bytes after the sweep
	Evicted     int
	Freed       int64
	OverBudget  bool // protected logs keep usage above the budget
	TmpRemoved  int
	Reason      map[string]string
	ProjectUsed map[string]int64
}

type LogStore struct {
	cfg   LogStoreConfig
	env   logEnv
	mu    sync.Mutex
	refs  map[string]int
	stats LogStats
}

var (
	logIDPattern      = regexp.MustCompile(`^[0-9a-f]{8}$`)
	logProjectPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
)

func NewLogStore(cfg LogStoreConfig, env logEnv) (*LogStore, error) {
	cfg.applyDefaults()
	if cfg.Root == "" {
		return nil, errors.New("log store root is required")
	}
	if env.Now == nil {
		env.Now = time.Now
	}
	if env.FreeBytes == nil {
		env.FreeBytes = freeDiskBytes
	}
	if err := os.MkdirAll(cfg.Root, 0o700); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	return &LogStore{cfg: cfg, env: env, refs: make(map[string]int)}, nil
}

// ProjectKey returns a stable directory name for the project that contains
// cwd: the git root if there is one, otherwise cwd itself.
func ProjectKey(cwd string) string {
	abs, err := filepath.Abs(cwd)
	if err != nil {
		abs = cwd
	}
	root := abs
	for dir := abs; ; dir = filepath.Dir(dir) {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			root = dir
			break
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}
	name := regexp.MustCompile(`[^A-Za-z0-9._-]`).ReplaceAllString(filepath.Base(root), "_")
	if name == "" || name == "." || name == "_" {
		name = "root"
	}
	if len(name) > 48 {
		name = name[:48]
	}
	sum := sha256.Sum256([]byte(root))
	return name + "-" + hex.EncodeToString(sum[:2])
}

// Budget returns the current storage budget in bytes.
func (s *LogStore) Budget() int64 {
	return s.budget(s.usedBytesLocked(s.scan()))
}

func (s *LogStore) budget(used int64) int64 {
	if s.cfg.BudgetBytes > 0 {
		return s.cfg.BudgetBytes
	}
	free, err := s.env.FreeBytes(s.cfg.Root)
	if err != nil {
		return s.cfg.BudgetFloor
	}
	total := float64(free) + float64(used)
	b := int64(total * s.cfg.FreeFraction)
	if b < s.cfg.BudgetFloor {
		b = s.cfg.BudgetFloor
	}
	if b > s.cfg.BudgetMax {
		b = s.cfg.BudgetMax
	}
	return b
}

func (s *LogStore) usedBytesLocked(metas []*LogMeta) int64 {
	var n int64
	for _, m := range metas {
		n += m.StoredBytes
	}
	return n
}

// MaxReadBytes bounds how much decompressed data one stored log can hold: a
// head, a tail and a gap marker. Readers use it as their memory cap, which is
// independent of the stream budget that protects filters.
func (s *LogStore) MaxReadBytes() int {
	return int(s.cfg.HeadBytes+s.cfg.TailBytes) + 4096
}

// Stats returns cumulative counters.
func (s *LogStore) Stats() LogStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// Ref and Unref protect a log from eviction while a job is writing or reading it.
func (s *LogStore) Ref(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refs[id]++
}

func (s *LogStore) Unref(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refs[id] > 1 {
		s.refs[id]--
	} else {
		delete(s.refs, id)
	}
}

// tailRing keeps the last len(buf) bytes written to it.
type tailRing struct {
	buf     []byte // grows with the data, up to max
	max     int
	start   int
	n       int
	dropped int64
}

// newTailRing makes a ring that keeps the last max bytes. It allocates nothing
// until data arrives, and only as much as arrives, so a log of five bytes costs
// five bytes and not the limit.
func newTailRing(max int) *tailRing {
	if max < 0 {
		max = 0
	}
	return &tailRing{max: max}
}

func (r *tailRing) write(p []byte) {
	if r.max == 0 {
		r.dropped += int64(len(p))
		return
	}
	if len(r.buf) < r.max {
		// Still filling: the data is contiguous from the start of buf.
		if r.n+len(p) <= r.max {
			r.buf = append(r.buf, p...)
			r.n += len(p)
			return
		}
		// This write wraps the ring, so allocate the rest now.
		full := make([]byte, r.max)
		copy(full, r.buf[:r.n])
		r.buf = full
	}
	size := len(r.buf)
	if len(p) >= size {
		r.dropped += int64(r.n + len(p) - size)
		copy(r.buf, p[len(p)-size:])
		r.start, r.n = 0, size
		return
	}
	if over := r.n + len(p) - size; over > 0 {
		r.start = (r.start + over) % size
		r.n -= over
		r.dropped += int64(over)
	}
	end := (r.start + r.n) % size
	first := copy(r.buf[end:], p)
	copy(r.buf, p[first:])
	r.n += len(p)
}

func (r *tailRing) bytes() []byte {
	out := make([]byte, r.n)
	size := len(r.buf)
	seg := r.start + r.n
	if seg > size {
		seg = size
	}
	first := copy(out, r.buf[r.start:seg])
	copy(out[first:], r.buf[:r.n-first])
	return out
}

// LogWriter streams one command's output into the store.
type LogWriter struct {
	store    *LogStore
	meta     LogMeta
	dir      string
	tmpPath  string
	file     *os.File
	gz       *gzip.Writer
	headLeft int64
	tail     *tailRing
	raw      int64
	done     bool
}

// Create starts a new log for a command in a project.
func (s *LogStore) Create(project, command string) (*LogWriter, error) {
	if !logProjectPattern.MatchString(project) || project == "." || project == ".." {
		return nil, fmt.Errorf("invalid project key %q", project)
	}
	dir := filepath.Join(s.cfg.Root, project)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s.mu.Lock()
	budget := s.budget(s.usedBytesLocked(s.scan()))
	s.mu.Unlock()

	limit := int64(float64(budget) * s.cfg.FairShare)
	head, tail := s.cfg.HeadBytes, s.cfg.TailBytes
	if head > limit/2 {
		head = limit / 2
	}
	if tail > limit/2 {
		tail = limit / 2
	}

	id, err := newLogID(s.cfg.Root)
	if err != nil {
		return nil, err
	}
	tmp := filepath.Join(dir, id+".log.gz.tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	// Hold a lock for as long as the writer lives. The sweep skips locked temp
	// files, so a command that runs for hours, in this weir or another, keeps its
	// log however old the file looks. The kernel drops the lock if we die.
	_, _ = tryLockExclusive(f)
	now := s.env.Now().UTC()
	return &LogWriter{
		store:    s,
		meta:     LogMeta{ID: id, Project: project, Command: command, CreatedAt: now, LastAccess: now},
		dir:      dir,
		tmpPath:  tmp,
		file:     f,
		gz:       gzip.NewWriter(f),
		headLeft: head,
		tail:     newTailRing(int(tail)),
	}, nil
}

// randomLogID makes a candidate id. Tests replace it to force a collision.
var randomLogID = func() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// newLogID returns an id that no project in the store uses. Lookup is by id
// alone, so an id reused in another project would return the wrong output.
func newLogID(root string) (string, error) {
	projects, err := os.ReadDir(root)
	if err != nil {
		return "", err
	}
	taken := func(id string) bool {
		for _, p := range projects {
			if !p.IsDir() {
				continue
			}
			for _, name := range []string{id + ".json", id + ".log.gz.tmp", id + ".log.gz"} {
				if _, err := os.Stat(filepath.Join(root, p.Name(), name)); err == nil {
					return true
				}
			}
		}
		return false
	}
	for i := 0; i < 16; i++ {
		id, err := randomLogID()
		if err != nil {
			return "", err
		}
		if !taken(id) {
			return id, nil
		}
	}
	return "", errors.New("could not allocate a unique log id")
}

// ID returns the log's identifier.
func (w *LogWriter) ID() string { return w.meta.ID }

// SetLines records how many lines the stored log holds. The caller counts them
// because only it knows how the stream was interleaved.
func (w *LogWriter) SetLines(n int64) { w.meta.Lines = n }

// Path returns the final path of the log once committed.
func (w *LogWriter) Path() string { return filepath.Join(w.dir, w.meta.ID+".log.gz") }

func (w *LogWriter) Write(p []byte) (int, error) {
	n := len(p)
	w.raw += int64(n)
	if w.headLeft > 0 {
		k := int64(len(p))
		if k > w.headLeft {
			k = w.headLeft
		}
		if _, err := w.gz.Write(p[:k]); err != nil {
			return 0, err
		}
		w.headLeft -= k
		p = p[k:]
	}
	if len(p) > 0 {
		w.tail.write(p)
	}
	return n, nil
}

// Abort discards the log.
func (w *LogWriter) Abort() {
	if w.done {
		return
	}
	w.done = true
	_ = w.gz.Close()
	_ = w.file.Close()
	_ = os.Remove(w.tmpPath)
}

// Commit finishes the log. It returns nil metadata when the command produced
// no output, in which case nothing is stored.
func (w *LogWriter) Commit(exitCode int, failed, fitResponse bool) (*LogMeta, error) {
	if w.done {
		return nil, errors.New("log already finished")
	}
	if w.raw == 0 {
		w.Abort()
		return nil, nil
	}
	w.done = true
	if err := w.writeTail(); err != nil {
		_ = w.file.Close()
		_ = os.Remove(w.tmpPath)
		return nil, err
	}
	if err := w.gz.Close(); err != nil {
		_ = w.file.Close()
		_ = os.Remove(w.tmpPath)
		return nil, err
	}
	if err := w.file.Close(); err != nil {
		_ = os.Remove(w.tmpPath)
		return nil, err
	}
	info, err := os.Stat(w.tmpPath)
	if err != nil {
		return nil, err
	}
	m := w.meta
	// Retention counts from now, not from when the command started. A job that
	// ran for hours is as new as any other log the moment it is committed.
	committed := w.store.env.Now().UTC()
	m.CreatedAt, m.LastAccess = committed, committed
	m.ExitCode, m.Failed, m.FitResponse = exitCode, failed, fitResponse
	m.RawBytes, m.StoredBytes, m.OmittedBytes = w.raw, info.Size(), w.tail.dropped

	s := w.store
	s.mu.Lock()
	defer s.mu.Unlock()
	final := w.Path()
	if err := os.Rename(w.tmpPath, final); err != nil {
		_ = os.Remove(w.tmpPath)
		return nil, err
	}
	if err := writeMeta(w.dir, &m); err != nil {
		_ = os.Remove(final)
		return nil, err
	}
	s.stats.BytesWritten += m.StoredBytes
	_, _ = s.sweepLocked()
	return &m, nil
}

func (w *LogWriter) writeTail() error {
	if w.tail.dropped > 0 {
		if _, err := fmt.Fprintf(w.gz, "\n[weir: %d bytes omitted from this log]\n", w.tail.dropped); err != nil {
			return err
		}
	}
	_, err := w.gz.Write(w.tail.bytes())
	return err
}

func writeMeta(dir string, m *LogMeta) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, m.ID+".json.tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, m.ID+".json"))
}

// find locates a log's metadata by id across projects.
func (s *LogStore) findLocked(id string) (*LogMeta, error) {
	if !logIDPattern.MatchString(id) {
		return nil, os.ErrNotExist
	}
	entries, err := os.ReadDir(s.cfg.Root)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.cfg.Root, e.Name(), id+".json"))
		if err != nil {
			continue
		}
		var m LogMeta
		if json.Unmarshal(data, &m) == nil && m.ID == id {
			return &m, nil
		}
	}
	return nil, os.ErrNotExist
}

// Get returns a log's metadata.
func (s *LogStore) Get(id string) (*LogMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.findLocked(id)
}

type gzipReadCloser struct {
	*gzip.Reader
	f *os.File
}

func (g *gzipReadCloser) Close() error {
	_ = g.Reader.Close()
	return g.f.Close()
}

// Open returns the decompressed log and marks it as recently used.
func (s *LogStore) Open(id string) (io.ReadCloser, *LogMeta, error) {
	return s.open(id, true)
}

// OpenQuiet returns the decompressed log without counting as a read. Weir uses
// it to build a response from a log the caller has not asked to read, so the
// log is not kept longer for being shown once.
func (s *LogStore) OpenQuiet(id string) (io.ReadCloser, *LogMeta, error) {
	return s.open(id, false)
}

func (s *LogStore) open(id string, touch bool) (io.ReadCloser, *LogMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.findLocked(id)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Open(filepath.Join(s.cfg.Root, m.Project, id+".log.gz"))
	if err != nil {
		return nil, nil, err
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if touch {
		m.LastAccess = s.env.Now().UTC()
		_ = writeMeta(filepath.Join(s.cfg.Root, m.Project), m)
	}
	return &gzipReadCloser{Reader: zr, f: f}, m, nil
}

// Pin keeps a log until the pin expires. A zero ttl uses the configured default.
func (s *LogStore) Pin(id string, ttl time.Duration) (*LogMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.findLocked(id)
	if err != nil {
		return nil, err
	}
	if ttl <= 0 {
		ttl = s.cfg.PinTTL
	}
	now := s.env.Now()
	metas := s.scan()
	var pinned int64
	for _, o := range metas {
		if o.ID != id && o.pinned(now) {
			pinned += o.StoredBytes
		}
	}
	limit := s.cfg.PinMaxBytes
	if limit <= 0 {
		limit = s.budget(s.usedBytesLocked(metas)) / 2
	}
	if pinned+m.StoredBytes > limit {
		return nil, fmt.Errorf("pinning %s would exceed the pinned-bytes cap of %d", id, limit)
	}
	until := now.Add(ttl).UTC()
	m.PinnedUntil = &until
	return m, writeMeta(filepath.Join(s.cfg.Root, m.Project), m)
}

func (s *LogStore) Unpin(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.findLocked(id)
	if err != nil {
		return err
	}
	m.PinnedUntil = nil
	return writeMeta(filepath.Join(s.cfg.Root, m.Project), m)
}

// scan reads every log's metadata from disk. Logs whose data file is missing
// are dropped.
func (s *LogStore) scan() []*LogMeta {
	var out []*LogMeta
	projects, err := os.ReadDir(s.cfg.Root)
	if err != nil {
		return nil
	}
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		dir := filepath.Join(s.cfg.Root, p.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				continue
			}
			var m LogMeta
			if json.Unmarshal(data, &m) != nil || !logIDPattern.MatchString(m.ID) {
				continue
			}
			info, err := os.Stat(filepath.Join(dir, m.ID+".log.gz"))
			if err != nil {
				_ = os.Remove(filepath.Join(dir, e.Name()))
				continue
			}
			m.Project = p.Name()
			m.StoredBytes = info.Size()
			out = append(out, &m)
		}
	}
	return out
}

// keepScore ranks how much a log is worth keeping. Higher scores are evicted
// last. The inputs are signals weir observes itself.
func keepScore(m *LogMeta, now time.Time) float64 {
	score := 0.0
	if m.Failed {
		score += 50
	}
	if m.FitResponse {
		score -= 20 // the caller already saw all of it
	}
	if m.LastAccess.After(m.CreatedAt) { // it was read after being written
		if h := now.Sub(m.LastAccess).Hours(); h < 24 {
			score += 30 * (1 - h/24)
		}
	}
	const mib = 1 << 20
	if m.StoredBytes < mib {
		score += 10 * (1 - float64(m.StoredBytes)/mib)
	}
	age := now.Sub(m.CreatedAt).Hours()
	if age > 168 {
		age = 168
	}
	return score - age
}

// Sweep runs garbage collection once.
func (s *LogStore) Sweep() (SweepResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sweepLocked()
}

func (s *LogStore) sweepLocked() (SweepResult, error) {
	now := s.env.Now()
	res := SweepResult{Reason: map[string]string{}, ProjectUsed: map[string]int64{}}
	res.TmpRemoved = s.removeStaleTmp(now)

	metas := s.scan()
	used := s.usedBytesLocked(metas)
	res.Budget = s.budget(used)
	res.Usage = used
	for _, m := range metas {
		res.ProjectUsed[m.Project] += m.StoredBytes
	}
	high := int64(float64(res.Budget) * s.cfg.HighMark)
	low := int64(float64(res.Budget) * s.cfg.LowMark)
	if used <= high {
		return res, nil
	}

	// Protected logs are never candidates.
	newest := map[string]map[string]bool{}
	byProject := map[string][]*LogMeta{}
	for _, m := range metas {
		byProject[m.Project] = append(byProject[m.Project], m)
	}
	for p, list := range byProject {
		sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
		newest[p] = map[string]bool{}
		for i := 0; i < len(list) && i < s.cfg.KeepRecent; i++ {
			newest[p][list[i].ID] = true
		}
	}
	var candidates []*LogMeta
	for _, m := range metas {
		switch {
		case m.pinned(now):
			res.Reason[m.ID] = "pinned"
		case s.refs[m.ID] > 0:
			res.Reason[m.ID] = "in use by a job"
		case now.Sub(m.CreatedAt) < s.cfg.MinAge:
			res.Reason[m.ID] = "too new"
		case newest[m.Project][m.ID]:
			res.Reason[m.ID] = "among the newest logs in its project"
		default:
			candidates = append(candidates, m)
		}
	}

	for used > low && len(candidates) > 0 {
		fair := res.Budget / int64(len(res.ProjectUsed))
		best := -1
		for i, m := range candidates {
			if best < 0 || evictBefore(m, candidates[best], res.ProjectUsed, fair, now) {
				best = i
			}
		}
		victim := candidates[best]
		candidates = append(candidates[:best], candidates[best+1:]...)
		dir := filepath.Join(s.cfg.Root, victim.Project)
		_ = os.Remove(filepath.Join(dir, victim.ID+".json"))
		if err := os.Remove(filepath.Join(dir, victim.ID+".log.gz")); err != nil && !errors.Is(err, os.ErrNotExist) {
			continue
		}
		used -= victim.StoredBytes
		res.ProjectUsed[victim.Project] -= victim.StoredBytes
		res.Freed += victim.StoredBytes
		res.Evicted++
		s.stats.BytesEvicted += victim.StoredBytes
		s.stats.LogsEvicted++
	}
	res.Usage = used
	res.OverBudget = used > high
	return res, nil
}

// evictBefore reports whether a should be evicted before b. Logs from projects
// over their fair share go first, then lower keep-scores, then older logs.
func evictBefore(a, b *LogMeta, projectUsed map[string]int64, fair int64, now time.Time) bool {
	aOver := projectUsed[a.Project] > fair
	bOver := projectUsed[b.Project] > fair
	if aOver != bOver {
		return aOver
	}
	as, bs := keepScore(a, now), keepScore(b, now)
	if as != bs {
		return as < bs
	}
	return a.CreatedAt.Before(b.CreatedAt)
}

// removeStaleTmp deletes temp files left by a crashed writer, and data files
// that lost their metadata. Files newer than StaleTmp may belong to a live
// writer in another weir process.
func (s *LogStore) removeStaleTmp(now time.Time) int {
	removed := 0
	projects, err := os.ReadDir(s.cfg.Root)
	if err != nil {
		return 0
	}
	for _, p := range projects {
		if !p.IsDir() {
			continue
		}
		dir := filepath.Join(s.cfg.Root, p.Name())
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := e.Name()
			orphan := false
			switch {
			case strings.HasSuffix(name, ".tmp"):
				orphan = true
			case strings.HasSuffix(name, ".log.gz"):
				id := strings.TrimSuffix(name, ".log.gz")
				if _, err := os.Stat(filepath.Join(dir, id+".json")); errors.Is(err, os.ErrNotExist) {
					orphan = true
				}
			}
			if !orphan {
				continue
			}
			info, err := e.Info()
			if err != nil || now.Sub(info.ModTime()) < s.cfg.StaleTmp {
				continue
			}
			// An old modification time proves nothing: a command can run for hours
			// without writing. Only a file nobody holds locked is abandoned.
			if strings.HasSuffix(name, ".tmp") && writerIsLive(filepath.Join(dir, name)) {
				continue
			}
			if os.Remove(filepath.Join(dir, name)) == nil {
				removed++
			}
		}
	}
	return removed
}

// LogListEntry is one row of the log listing.
type LogListEntry struct {
	LogMeta
	Score float64 `json:"score"`
	Kept  string  `json:"kept"` // why the log is currently being kept
}

// List returns every log, newest first, with the reason it is being kept.
func (s *LogStore) List(project string) []LogListEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.env.Now()
	var out []LogListEntry
	for _, m := range s.scan() {
		if project != "" && m.Project != project {
			continue
		}
		out = append(out, LogListEntry{LogMeta: *m, Score: keepScore(m, now), Kept: s.keptReason(m, now)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

func (s *LogStore) keptReason(m *LogMeta, now time.Time) string {
	switch {
	case m.pinned(now):
		return "pinned"
	case s.refs[m.ID] > 0:
		return "in use by a job"
	case now.Sub(m.CreatedAt) < s.cfg.MinAge:
		return "recent"
	case m.Failed:
		return "failed"
	case m.LastAccess.After(m.CreatedAt) && now.Sub(m.LastAccess) < 24*time.Hour:
		return "read " + now.Sub(m.LastAccess).Round(time.Minute).String() + " ago"
	case m.FitResponse:
		return "output fit the response"
	default:
		return "within budget"
	}
}

// writerIsLive reports whether a process still holds a temp log open. The
// writer locks the file for its whole life, and the kernel drops the lock if it
// dies, so an unlocked file is abandoned. If the file cannot be opened to check,
// it is left alone.
func writerIsLive(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return true
	}
	defer f.Close()
	free, err := tryLockExclusive(f)
	return err != nil || !free
}
