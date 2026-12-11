package main

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu      sync.Mutex
	t       time.Time
	free    uint64
	freeErr error
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func (c *fakeClock) freeBytes(string) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.free, c.freeErr
}

type logHarness struct {
	t     *testing.T
	store *LogStore
	clock *fakeClock
	rng   *rand.Rand
	root  string
}

func newLogHarness(t *testing.T, cfg LogStoreConfig) *logHarness {
	t.Helper()
	clock := &fakeClock{t: time.Now(), free: 1 << 40}
	cfg.Root = t.TempDir()
	if cfg.FairShare == 0 {
		// The per-log cap scales with the budget. Tests with tiny budgets would
		// otherwise degrade every log, so only tests that ask for it get it.
		cfg.FairShare = 1
	}
	s, err := NewLogStore(cfg, logEnv{Now: clock.now, FreeBytes: clock.freeBytes})
	if err != nil {
		t.Fatal(err)
	}
	return &logHarness{t: t, store: s, clock: clock, rng: rand.New(rand.NewSource(1)), root: cfg.Root}
}

// put stores a log of incompressible bytes, so stored size is close to size.
func (h *logHarness) put(project string, size int, failed, fit bool) *LogMeta {
	h.t.Helper()
	w, err := h.store.Create(project, "cmd")
	if err != nil {
		h.t.Fatal(err)
	}
	buf := make([]byte, size)
	h.rng.Read(buf)
	if _, err := w.Write(buf); err != nil {
		h.t.Fatal(err)
	}
	exit := 0
	if failed {
		exit = 1
	}
	m, err := w.Commit(exit, failed, fit)
	if err != nil {
		h.t.Fatal(err)
	}
	h.clock.advance(time.Second)
	return m
}

func (h *logHarness) exists(m *LogMeta) bool {
	_, err := os.Stat(filepath.Join(h.root, m.Project, m.ID+".log.gz"))
	return err == nil
}

func readLog(t *testing.T, s *LogStore, id string) string {
	t.Helper()
	r, _, err := s.Open(id)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestLogStoreRoundTripCompresses(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 30})
	w, err := h.store.Create("proj", "terraform plan")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Repeat("progress: still waiting for the thing to finish\n", 20000)
	if _, err := io.WriteString(w, text); err != nil {
		t.Fatal(err)
	}
	m, err := w.Commit(0, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := readLog(t, h.store, m.ID); got != text {
		t.Fatalf("round trip differs: got %d bytes, want %d", len(got), len(text))
	}
	if m.StoredBytes*10 > m.RawBytes {
		t.Fatalf("repetitive output barely compressed: stored %d of %d", m.StoredBytes, m.RawBytes)
	}
	if m.RawBytes != int64(len(text)) {
		t.Fatalf("RawBytes = %d, want %d", m.RawBytes, len(text))
	}
}

func TestLogStoreEmptyOutputStoresNothing(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 30})
	w, err := h.store.Create("proj", "true")
	if err != nil {
		t.Fatal(err)
	}
	m, err := w.Commit(0, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if m != nil {
		t.Fatalf("expected no metadata for empty output, got %+v", m)
	}
	entries, _ := os.ReadDir(filepath.Join(h.root, "proj"))
	if len(entries) != 0 {
		t.Fatalf("empty output left files behind: %v", entries)
	}
}

func TestLogStoreOversizedLogKeepsHeadAndTail(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 20, FairShare: 1, HeadBytes: 1000, TailBytes: 1000})
	w, err := h.store.Create("proj", "noisy")
	if err != nil {
		t.Fatal(err)
	}
	// Write in odd-sized chunks so the ring buffer wraps across boundaries.
	data := strings.Repeat("H", 1000) + strings.Repeat("M", 8000) + strings.Repeat("T", 1000)
	for len(data) > 0 {
		n := 333
		if n > len(data) {
			n = len(data)
		}
		if _, err := io.WriteString(w, data[:n]); err != nil {
			t.Fatal(err)
		}
		data = data[n:]
	}
	m, err := w.Commit(0, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if m.OmittedBytes != 8000 {
		t.Fatalf("OmittedBytes = %d, want 8000", m.OmittedBytes)
	}
	got := readLog(t, h.store, m.ID)
	if !strings.HasPrefix(got, strings.Repeat("H", 1000)) {
		t.Fatal("head was not kept")
	}
	if !strings.HasSuffix(got, strings.Repeat("T", 1000)) {
		t.Fatal("tail was not kept")
	}
	if strings.Contains(got, "M") {
		t.Fatal("middle of an oversized log should be dropped")
	}
	if !strings.Contains(got, "[weir: 8000 bytes omitted from this log]") {
		t.Fatalf("gap marker missing: %q", got[1000:1100])
	}
}

func TestLogStoreSmallLogIsNotDegraded(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 20, FairShare: 1, HeadBytes: 1000, TailBytes: 1000})
	w, _ := h.store.Create("proj", "small")
	text := strings.Repeat("x", 1500) // more than the head, less than head+tail
	_, _ = io.WriteString(w, text)
	m, err := w.Commit(0, false, false)
	if err != nil {
		t.Fatal(err)
	}
	if m.OmittedBytes != 0 || readLog(t, h.store, m.ID) != text {
		t.Fatal("log that fits head+tail must be stored whole")
	}
}

func TestLogStoreEvictsLowestScoreFirst(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 3000, KeepRecent: 1})
	a := h.put("p", 1000, false, true)  // fit the response: cheapest to lose
	b := h.put("p", 1000, true, false)  // failed: most valuable
	c := h.put("p", 1000, false, false) // cut from the response
	d := h.put("p", 1000, false, true)  // fit the response
	newest := h.put("p", 10, false, true)

	// Nothing is old enough to evict yet, even though usage is over budget.
	for _, m := range []*LogMeta{a, b, c, d, newest} {
		if !h.exists(m) {
			t.Fatalf("log %s was evicted inside the minimum age", m.ID)
		}
	}
	h.clock.advance(11 * time.Minute)
	res, err := h.store.Sweep()
	if err != nil {
		t.Fatal(err)
	}
	if res.Evicted != 2 {
		t.Fatalf("evicted %d logs, want 2", res.Evicted)
	}
	if h.exists(a) || h.exists(d) {
		t.Fatal("logs whose output fit the response should be evicted first")
	}
	for name, m := range map[string]*LogMeta{"failed": b, "cut": c, "newest": newest} {
		if !h.exists(m) {
			t.Fatalf("%s log was evicted", name)
		}
	}
	if res.Usage > 3000 {
		t.Fatalf("usage %d is still over the budget", res.Usage)
	}
}

func TestLogStoreNoEvictionUnderHighWatermark(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 5000, KeepRecent: 1})
	var logs []*LogMeta
	for i := 0; i < 4; i++ {
		logs = append(logs, h.put("p", 1000, false, true))
	}
	h.clock.advance(time.Hour)
	res, _ := h.store.Sweep()
	if res.Evicted != 0 {
		t.Fatalf("evicted %d logs while under budget", res.Evicted)
	}
	for _, m := range logs {
		if !h.exists(m) {
			t.Fatal("log removed while under budget")
		}
	}
}

func TestLogStoreEvictsDownToLowWatermark(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 5000, KeepRecent: 1})
	for i := 0; i < 7; i++ {
		h.put("p", 1000, false, true)
	}
	h.clock.advance(time.Hour)
	res, _ := h.store.Sweep()
	if res.Usage > 4000 { // low mark is 80% of the budget
		t.Fatalf("usage %d is above the low watermark of 4000", res.Usage)
	}
	if res.Usage < 3000 {
		t.Fatalf("usage %d: evicted far more than needed", res.Usage)
	}
}

func TestLogStoreKeepsNewestLogsPerProject(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 100, KeepRecent: 3})
	var logs []*LogMeta
	for i := 0; i < 6; i++ {
		logs = append(logs, h.put("p", 1000, false, true))
	}
	h.clock.advance(time.Hour)
	res, _ := h.store.Sweep()
	for i, m := range logs {
		want := i >= 3
		if h.exists(m) != want {
			t.Fatalf("log %d exists = %v, want %v", i, h.exists(m), want)
		}
	}
	if !res.OverBudget {
		t.Fatal("protected logs keep usage over budget; the sweep should report it")
	}
}

func TestLogStorePinProtectsUntilExpiry(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1500, KeepRecent: 1, PinMaxBytes: 1 << 20})
	pinned := h.put("p", 1000, false, true)
	other := h.put("p", 1000, false, true)
	newest := h.put("p", 10, false, true)
	if _, err := h.store.Pin(pinned.ID, time.Hour); err != nil {
		t.Fatal(err)
	}
	h.clock.advance(11 * time.Minute)
	_, _ = h.store.Sweep()
	if !h.exists(pinned) {
		t.Fatal("pinned log was evicted")
	}
	if h.exists(other) {
		t.Fatal("unpinned log should have been evicted")
	}
	h.clock.advance(2 * time.Hour)         // pin expires
	extra := h.put("p", 1000, false, true) // renewed pressure over the budget
	h.clock.advance(11 * time.Minute)
	_, _ = h.store.Sweep()
	if h.exists(pinned) {
		t.Fatal("expired pin should no longer protect the log")
	}
	if !h.exists(extra) {
		t.Fatal("newest log should still be kept")
	}
	_ = newest
}

func TestLogStorePinCapAndUnpin(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 20, PinMaxBytes: 1500})
	a := h.put("p", 1000, false, false)
	b := h.put("p", 1000, false, false)
	if _, err := h.store.Pin(a.ID, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Pin(b.ID, 0); err == nil {
		t.Fatal("second pin should exceed the pinned-bytes cap")
	}
	if err := h.store.Unpin(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Pin(b.ID, 0); err != nil {
		t.Fatalf("pin after unpin: %v", err)
	}
}

func TestLogStoreRefProtectsFromEviction(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1000, KeepRecent: 1})
	held := h.put("p", 1000, false, true)
	_ = h.put("p", 1000, false, true)
	_ = h.put("p", 10, false, true)
	h.store.Ref(held.ID)
	h.clock.advance(time.Hour)
	_, _ = h.store.Sweep()
	if !h.exists(held) {
		t.Fatal("a log referenced by a job was evicted")
	}
	h.store.Unref(held.ID)
	_, _ = h.store.Sweep()
	if h.exists(held) {
		t.Fatal("log should be evictable after the job releases it")
	}
}

func TestLogStoreNoisyProjectCannotEvictQuietOne(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 3000, KeepRecent: 1})
	quiet1 := h.put("quiet", 500, false, true) // lowest score of everything
	quiet2 := h.put("quiet", 500, false, true) // protected as its project's newest
	var noisy []*LogMeta
	for i := 0; i < 4; i++ {
		noisy = append(noisy, h.put("noisy", 1000, true, false)) // high score
	}
	h.clock.advance(time.Hour)
	_, _ = h.store.Sweep()
	if !h.exists(quiet1) || !h.exists(quiet2) {
		t.Fatal("the noisy project evicted a quiet project's logs")
	}
	evicted := 0
	for _, m := range noisy {
		if !h.exists(m) {
			evicted++
		}
	}
	if evicted == 0 {
		t.Fatal("the project over its fair share should have been trimmed")
	}
}

func TestLogStoreBudgetAdaptsToFreeSpace(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{FreeFraction: 0.1, BudgetFloor: 1000, BudgetMax: 1_000_000})
	cases := []struct {
		name string
		free uint64
		err  error
		want int64
	}{
		{"share of free space", 500_000, nil, 50_000},
		{"floor on a nearly full disk", 100, nil, 1000},
		{"max on a huge disk", 1 << 40, nil, 1_000_000},
		{"floor when the volume cannot be read", 500_000, errors.New("statfs failed"), 1000},
	}
	for _, c := range cases {
		h.clock.mu.Lock()
		h.clock.free, h.clock.freeErr = c.free, c.err
		h.clock.mu.Unlock()
		if got := h.store.Budget(); got != c.want {
			t.Errorf("%s: budget = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestLogStoreRemovesStaleTempFilesOnly(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 20})
	dir := filepath.Join(h.root, "p")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "deadbeef.log.gz.tmp")
	fresh := filepath.Join(dir, "cafebabe.log.gz.tmp")
	for _, p := range []string{stale, fresh} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := h.clock.now().Add(-2 * time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}
	res, _ := h.store.Sweep()
	if res.TmpRemoved != 1 {
		t.Fatalf("TmpRemoved = %d, want 1", res.TmpRemoved)
	}
	if _, err := os.Stat(stale); err == nil {
		t.Fatal("stale temp file was kept")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("a fresh temp file may belong to a live writer and must be kept")
	}
}

func TestLogStoreReadingRefreshesKeepScore(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 20})
	m := h.put("p", 1000, false, false)
	h.clock.advance(time.Hour)
	before := keepScore(m, h.clock.now())
	_ = readLog(t, h.store, m.ID)
	got, err := h.store.Get(m.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after := keepScore(got, h.clock.now()); after <= before {
		t.Fatalf("score after a read (%.1f) should exceed score before (%.1f)", after, before)
	}
	entries := h.store.List("p")
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Kept, "read ") {
		t.Fatalf("List should explain why the log is kept, got %+v", entries)
	}
}

func TestLogStoreRejectsPathTraversal(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 1 << 20})
	for _, project := range []string{"../escape", "a/b", "", ".", ".."} {
		if _, err := h.store.Create(project, "x"); err == nil {
			t.Errorf("Create accepted project %q", project)
		}
	}
	for _, id := range []string{"../../etc/passwd", "zzzzzzzz", "", "abc"} {
		if _, _, err := h.store.Open(id); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Open(%q) error = %v, want not exist", id, err)
		}
	}
}

func TestProjectKeyUsesGitRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if ProjectKey(sub) != ProjectKey(root) {
		t.Fatal("a subdirectory of a repository should share its project key")
	}
	if ProjectKey(root) == ProjectKey(other) {
		t.Fatal("different projects must have different keys")
	}
	if !logProjectPattern.MatchString(ProjectKey(root)) {
		t.Fatalf("key %q is not a safe directory name", ProjectKey(root))
	}
}

func TestLogStoreConcurrentWritersAndSweeps(t *testing.T) {
	h := newLogHarness(t, LogStoreConfig{BudgetBytes: 20000, KeepRecent: 2, MinAge: time.Millisecond})
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			project := "p" + string(rune('a'+g%3))
			for i := 0; i < 10; i++ {
				w, err := h.store.Create(project, "cmd")
				if err != nil {
					t.Error(err)
					return
				}
				_, _ = w.Write(bytes.Repeat([]byte{byte(g), byte(i)}, 500))
				if _, err := w.Commit(0, false, i%2 == 0); err != nil {
					t.Error(err)
					return
				}
				h.clock.advance(time.Second)
				if i%3 == 0 {
					_, _ = h.store.Sweep()
				}
			}
		}(g)
	}
	wg.Wait()
	res, err := h.store.Sweep()
	if err != nil {
		t.Fatal(err)
	}
	if res.Usage > 20000 && !res.OverBudget {
		t.Fatalf("usage %d is over budget without being flagged", res.Usage)
	}
	if st := h.store.Stats(); st.BytesWritten == 0 {
		t.Fatal("stats should count bytes written")
	}
}
