package dashboard

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDashboardMetrics(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 30, 0, 30, 0, 0, time.UTC)
	for day, records := range map[string]string{
		"2026-12-29": `{"ts":"2026-12-29T23:29:59Z","tool":"run","allowed":true}
{"ts":"2026-12-29T23:30:00Z","tool":"run","allowed":true,"executable":"rg","command":"rg secret","session":"a","exit_code":1,"ok_exit":[1],"duration_ms":10,"output_bytes_pre":100,"output_bytes_post":20}`,
		"2026-12-30": `{"ts":"2026-12-30T00:00:00Z","tool":"run","event":"call","client":"codex","session":"a"}
{"ts":"2026-12-30T00:00:01Z","tool":"run","allowed":false}
{"ts":"2026-12-30T00:00:02Z","tool":"find","allowed":true}
{"ts":"2026-12-30T00:30:00Z","tool":"run","allowed":true,"duration_ms":50,"exit_code":2,"output_bytes_post":200}
{"partial":`,
	} {
		if err := os.WriteFile(filepath.Join(dir, day+".jsonl"), []byte(records), 0600); err != nil {
			t.Fatal(err)
		}
	}
	d := readDashboard(dir, now, 1)
	if d.Calls != 1 || d.Clients["codex"] != 1 || d.Sessions != 1 || d.Runs != 2 || d.Success != 1 || d.Refused != 1 || d.Raw != 100 || d.Shown != 20 || d.Skipped != 1 || d.P95 != 50 || d.Bars[0].Saved != 80 || d.Slow[0].MS != 50 {
		t.Fatalf("%+v", d)
	}
}

func TestDashboardHTTP(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Add(-time.Minute)
	record := fmt.Sprintf(`{"ts":%q,"tool":"run","allowed":true,"command":"rg secret","executable":"/secret/rg","cwd":"secret","arguments":["secret"],"env":{"secret":"secret"}}
{"ts":%q,"event":"call","tool":"run","client":"<script>"}`, now.Format(time.RFC3339), now.Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, now.Format(time.DateOnly)+".jsonl"), []byte(record), 0600); err != nil {
		t.Fatal(err)
	}
	h := dashboardHandler(dir, "127.0.0.1:8787")
	for _, window := range []string{"1h", "24h", "7d", "30d", "invalid"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:8787/?range="+window, nil))
		if window == "invalid" {
			if w.Code != 400 {
				t.Fatal(w.Code)
			}
			continue
		}
		body := w.Body.String()
		if w.Code != 200 || strings.Contains(body, "secret") || !strings.Contains(body, "&lt;script&gt;") || !strings.Contains(body, "<td>rg</td>") || !strings.Contains(body, "</html>") {
			t.Fatalf("bad render for %s", window)
		}
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "http://example.org/", nil))
	if w.Code != 403 {
		t.Fatal(w.Code)
	}
}

func TestBehaviorByVersion(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	events := []string{
		`"server_version":"0.8.0","tool":"job_wait","event":"call","session":"s","job_id":"j","requested_timeout":60,"duration_ms":60000,"response_bytes":200`,
		`"server_version":"0.8.0","tool":"job_wait","event":"call","session":"s","job_id":"j","requested_timeout":60,"duration_ms":60000,"response_bytes":200,"include_output":true`,
		`"server_version":"0.9.0","tool":"job_wait","event":"call","session":"s","job_id":"j","requested_timeout":60,"duration_ms":60000`,
		`"server_version":"0.9.0","tool":"run","allowed":true,"requested_max_bytes":0,"ok_exit":[1,2,3],"exit_code":2`,
		`"server_version":"0.9.0","tool":"run","allowed":true,"requested_max_bytes":100,"exit_code":0`,
		`"server_version":"0.9.0","tool":"log_query","event":"call"`,
		`"tool":"run","event":"call"`,
	}
	var data strings.Builder
	for _, e := range events {
		fmt.Fprintf(&data, "{\"ts\":%q,%s}\n", now.Format(time.RFC3339), e)
	}
	if err := os.WriteFile(filepath.Join(dir, "2026-12-30.jsonl"), []byte(data.String()), 0600); err != nil {
		t.Fatal(err)
	}
	d := readDashboard(dir, now, 24)
	old, newer := d.Versions["0.8.0"], d.Versions["0.9.0"]
	if old.Waits.Measured != 1 || old.Waits.Overlap != 1 || old.ResponseBytes != 400 || old.Calls != 2 || newer.Waits.Measured != 0 || newer.Runs != 2 || newer.Raised != 1 || newer.BroadAccepted != 1 || newer.Reads != 1 || d.Versions["Unknown"].Calls != 1 {
		t.Fatalf("old=%+v newer=%+v", old, newer)
	}
}

func TestDashboardFavicon(t *testing.T) {
	h := dashboardHandler(t.TempDir(), "127.0.0.1:8787")
	get := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "http://127.0.0.1:8787"+path, nil))
		return w
	}
	page := get("/")
	if !strings.Contains(page.Body.String(), `href="/favicon.ico"`) || !strings.Contains(page.Header().Get("Content-Security-Policy"), "img-src 'self'") {
		t.Fatal("dashboard must link and permit the local icon")
	}
	icon := get("/favicon.ico")
	if icon.Code != 200 || icon.Header().Get("Content-Type") != "image/x-icon" || !strings.HasPrefix(icon.Body.String(), "\x00\x00\x01\x00") {
		t.Fatal("expected an ICO response")
	}
}
