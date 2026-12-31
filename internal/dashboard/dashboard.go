package dashboard

import (
	"bufio"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"html/template"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/jhuntwork/weir/internal/weir"
)

//go:embed dashboard.html
var dashboardHTML string

//go:embed favicon.ico
var favicon []byte

// Run serves the local dashboard until the process stops.
func Run(args []string) error {
	flags := flag.NewFlagSet("weir dashboard", flag.ContinueOnError)
	dir := flags.String("metrics-dir", weir.DefaultMetricsDir(), "daily metrics directory")
	port := flags.Int("port", 8787, "localhost port")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 || *dir == "" {
		return fmt.Errorf("usage: weir dashboard [--port N] [--metrics-dir path]")
	}
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		return err
	}
	addr := ln.Addr().String()
	fmt.Fprintf(os.Stderr, "[weir] http://%s/ • reading %s\n", addr, *dir)
	server := http.Server{Handler: dashboardHandler(*dir, addr), ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second}
	return server.Serve(ln)
}

type dashboardBar struct {
	Label        string
	Calls, Saved int
}
type dashboardRun struct {
	Time, Name, Status string
	MS                 int64
	Saved              int
}
type versionStats struct {
	Runs, Raised, BroadAccepted, Reads, Calls, ResponseBytes int
	Waits                                                    weir.WaitStats
}

func (v *versionStats) record(t time.Time, e *weir.MetricsEvent) {
	if e.Event == "call" {
		v.Calls++
		v.ResponseBytes += e.ResponseBytes
		switch e.Tool {
		case "job_wait":
			if e.Cancelled {
				return
			}
			var timeout int64
			if e.RequestedTimeout != nil {
				timeout = int64(*e.RequestedTimeout)
			}
			v.Waits.Observe(t, e.Session, e.JobID, timeout, e.IncludeOutput == nil || *e.IncludeOutput, e.DurationMs, e.Outcome == "running", int64(e.ResponseBytes))
		case "log_query":
			v.Reads++
		}
	} else if e.Event == "" && e.Tool == "run" && e.Allowed && e.RejectionReason == "" {
		v.Runs++
		if e.RequestedMaxBytes != nil && weir.RaisedByteLimit(int64(*e.RequestedMaxBytes)) {
			v.Raised++
		}
		if e.ExitCode != nil && *e.ExitCode != 0 && len(e.OkExit) >= 3 && slices.Contains(e.OkExit, *e.ExitCode) {
			v.BroadAccepted++
		}
	}
}

type dashboardData struct {
	usage

	Versions map[string]*versionStats

	Window, Updated                                                                                         string
	Calls, Runs, Completed, Success, Sessions, Refused, Filtered, Translated, Repeated, Raw, Shown, Skipped int
	Median, P95                                                                                             int64
	Clients                                                                                                 map[string]int
	Bars                                                                                                    []dashboardBar
	MaxSaved, MaxCalls                                                                                      int
	Recent, Slow                                                                                            []dashboardRun
}

func dashboardBytes(n int) string {
	for i, u := range []string{"GiB", "MiB", "KiB"} {
		scale := 1 << (30 - 10*i)
		if n >= scale || n <= -scale {
			return fmt.Sprintf("%.1f %s", float64(n)/float64(scale), u)
		}
	}
	return fmt.Sprintf("%d B", n)
}

func dashboardHandler(dir, addr string) http.Handler {
	page := template.Must(template.New("dashboard").Funcs(template.FuncMap{
		"meanSize": func(n, c int) string { return dashboardBytes(n / c) },
		"windows":  func() []string { return []string{"1h", "24h", "7d", "30d"} },
		"size":     dashboardBytes, "sub": func(a, b int) int { return a - b },
		"elapsed": func(ms int64) string { return (time.Duration(ms) * time.Millisecond).String() },
		"pct": func(a, b int) string {
			if b == 0 {
				return "—"
			}
			return fmt.Sprintf("%.1f%%", 100*float64(a)/float64(b))
		},
	}).Parse(dashboardHTML))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
		w.Header().Set("Cache-Control", "no-store")
		if r.Host != addr || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "Local access only", 403)
			return
		}
		if r.URL.Path != "/" && r.URL.Path != "/favicon.ico" {
			http.NotFound(w, r)
			return
		}
		if r.Method != "GET" {
			http.Error(w, "GET only", 405)
			return
		}
		if r.URL.Path == "/favicon.ico" {
			w.Header().Set("Content-Type", "image/x-icon")
			w.Write(favicon)
			return
		}
		window := r.URL.Query().Get("range")
		if window == "" {
			window = "24h"
		}
		hours := map[string]int{"1h": 1, "24h": 24, "7d": 168, "30d": 720}[window]
		if hours == 0 {
			http.Error(w, "Unknown range", 400)
			return
		}
		data := readDashboard(dir, time.Now().UTC(), hours)
		data.Window = window
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := page.Execute(w, data); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	})
}

func readDashboard(dir string, now time.Time, hours int) dashboardData {
	span := time.Duration(hours) * time.Hour
	start := now.Add(-span)
	count := map[int]int{1: 30, 24: 24, 168: 28, 720: 30}[hours]
	width := span / time.Duration(count)
	d := dashboardData{Versions: map[string]*versionStats{}, Updated: now.Format("15:04:05 UTC"), Clients: map[string]int{}, Bars: make([]dashboardBar, count), MaxCalls: 1, MaxSaved: 1}
	for i := range d.Bars {
		d.Bars[i].Label = start.Add(time.Duration(i) * width).Format("Jan 02 15:04")
	}
	sessions := map[string]bool{}
	last := map[[4]string]time.Time{}
	var durations []int64
	logs := make(map[string]*logUsage)
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		d.Skipped++
	}
	first, lastDay := start.Format(time.DateOnly), now.Format(time.DateOnly)
	for _, entry := range entries {
		name := entry.Name()
		if !entry.Type().IsRegular() || !weir.IsMetricsFile(name) || name[:10] < first || name[:10] > lastDay {
			continue
		}
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			d.Skipped++
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 65536), 16<<20)
		for sc.Scan() {
			var e weir.MetricsEvent
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				d.Skipped++
				continue
			}
			t, err := time.Parse(time.RFC3339Nano, e.Timestamp)
			if err != nil || e.Tool == "" {
				d.Skipped++
				continue
			}
			if t.Before(start) || t.After(now) {
				continue
			}
			version := e.ServerVersion
			if version == "" {
				version = "Unknown"
			}
			if d.Versions[version] == nil {
				d.Versions[version] = new(versionStats)
			}
			d.Versions[version].record(t, &e)
			d.usage.record(logs, t, &e)
			bar := &d.Bars[min(count-1, int(t.Sub(start)/width))]
			if e.Session != "" {
				sessions[e.Session] = true
			}
			if e.Event == "call" {
				d.Calls++
				bar.Calls++
				if e.Client == "" {
					e.Client = "Unknown"
				}
				d.Clients[e.Client]++
				continue
			}
			if e.Event != "" {
				continue
			}
			if !e.Allowed || e.RejectionReason != "" {
				d.Refused++
				continue
			}
			if e.Tool == "find" {
				continue
			}
			d.Runs++
			if len(e.Filters) > 0 {
				d.Filtered++
			}
			if len(e.Translated) > 0 {
				d.Translated++
			}
			exe := filepath.Base(e.Executable)
			if e.Executable == "" {
				exe = e.Tool
			}
			run := dashboardRun{t.UTC().Format("Jan 02 15:04:05"), exe, "—", e.DurationMs, e.OutputBytesPre - e.OutputBytesPost}
			if e.ExitCode != nil {
				d.Completed++
				run.Status = fmt.Sprint(*e.ExitCode)
				if *e.ExitCode == 0 || slices.Contains(e.OkExit, *e.ExitCode) {
					d.Success++
					if e.Command != "" && !weir.MissingStdinDigest(exe, e.StdinSHA256) {
						key := [4]string{e.Session, e.Command, e.Cwd, e.StdinSHA256}
						if prev, ok := last[key]; ok && !t.Before(prev) && t.Sub(prev) < weir.RepeatWindow {
							d.Repeated++
						}
						last[key] = t
					}
				}
			}
			if e.OutputBytesPre > 0 || e.EmptyOutput {
				d.Raw += e.OutputBytesPre
				d.Shown += e.OutputBytesPost
				bar.Saved += run.Saved
			} else {
				run.Saved = 0
			}
			durations = append(durations, e.DurationMs)
			d.Recent = append(d.Recent, run)
		}
		if sc.Err() != nil {
			d.Skipped++
		}
		f.Close()
	}
	d.usage.summarize(logs)
	for _, b := range d.Bars {
		d.MaxSaved = max(d.MaxSaved, b.Saved)
		d.MaxCalls = max(d.MaxCalls, b.Calls)
	}
	d.Sessions = len(sessions)
	if n := len(durations); n > 0 {
		slices.Sort(durations)
		d.Median = durations[(n-1)/2]
		d.P95 = durations[(95*n-1)/100]
		d.Slow = slices.Clone(d.Recent)
		slices.SortStableFunc(d.Slow, func(a, b dashboardRun) int { return int(b.MS - a.MS) })
		d.Slow = d.Slow[:min(n, 3)]
		slices.Reverse(d.Recent)
		d.Recent = d.Recent[:min(n, 12)]
	}
	return d
}
