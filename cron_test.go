package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func cronSnapshot(t *testing.T, c *Cron, name string) cronJob {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, job := range c.jobs {
		if job.Name == name {
			return job
		}
	}
	t.Fatalf("job %q not found", name)
	return cronJob{}
}

func TestCronRejectsStaleSnapshots(t *testing.T) {
	for _, change := range []string{"remove", "update", "recreate"} {
		t.Run(change, func(t *testing.T) {
			s := testServer(t)
			c := s.cron
			if _, err := c.Add("job", "echo stale", "* * * * *", 0); err != nil {
				t.Fatal(err)
			}
			old := cronSnapshot(t, c, "job")
			if change != "update" {
				if _, err := c.Remove("job"); err != nil {
					t.Fatal(err)
				}
			}
			if change != "remove" {
				if _, err := c.Add("job", "echo current", "* * * * *", 0); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.execute(context.Background(), old); err == nil {
				t.Error("stale snapshot was accepted")
			}
			if _, err := os.Stat(filepath.Join(s.wsDir, "cron", "job.log")); !os.IsNotExist(err) {
				t.Fatalf("stale snapshot executed: log stat = %v", err)
			}
			if change != "remove" && cronSnapshot(t, c, "job").LastRun != "" {
				t.Fatal("old result changed the new job")
			}
		})
	}
}

func TestCronDamagedJobsCannotBeOverwritten(t *testing.T) {
	for _, content := range []string{
		`[{"name":"valid","command":"echo ok","schedule":"* * * * *"},`,
		`[{"name":"../escape","command":"echo bad","every_minutes":1}]`,
		`[{"name":"job","command":"echo bad","every_minutes":200000000}]`,
		`[{"name":"job","command":"echo bad","schedule":"* * * * *","every_minutes":-1}]`,
		`[{"name":"job","command":"echo bad","schedule":"10-5 * * * *"}]`,
		`[{"name":"job","command":"echo one","every_minutes":1},{"name":"job","command":"echo two","every_minutes":1}]`,
	} {
		t.Run(content, func(t *testing.T) {
			s := testServer(t)
			path := s.cron.path()
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if c, err := NewCron(s); err == nil || c != nil {
				t.Errorf("damaged jobs must not yield a writable scheduler: cron=%v error=%v", c, err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != content {
				t.Fatalf("damaged original overwritten: %q, %v", got, err)
			}
		})
	}
}

func TestCronPersistenceFailureKeepsMemory(t *testing.T) {
	for _, operation := range []string{"add", "update", "remove"} {
		t.Run(operation, func(t *testing.T) {
			s := testServer(t)
			c := s.cron
			if _, err := c.Add("original", "echo original", "", 1); err != nil {
				t.Fatal(err)
			}
			before, _ := c.List()
			path := c.path()
			persisted, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path, path+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			switch operation {
			case "add":
				_, err = c.Add("new", "echo new", "", 1)
			case "update":
				_, err = c.Add("original", "echo changed", "", 2)
			case "remove":
				_, err = c.Remove("original")
			}
			if err == nil {
				t.Error("persistence failure was reported as success")
			}
			after, _ := c.List()
			if after != before {
				t.Errorf("memory changed on failed save: before=%q after=%q", before, after)
			}
			got, err := os.ReadFile(path + ".saved")
			if err != nil || string(got) != string(persisted) {
				t.Fatalf("original file changed: %q, %v", got, err)
			}
		})
	}
}

func TestCronRunNowPropagatesShellFailure(t *testing.T) {
	s := testServer(t)
	if _, err := s.cron.Add("failure", "exit 7", "", 1); err != nil {
		t.Fatal(err)
	}
	out, err := s.cron.RunNow(context.Background(), "failure")
	if err == nil {
		t.Fatalf("RunNow swallowed shell failure: %q", out)
	}
	job := cronSnapshot(t, s.cron, "failure")
	if job.LastRun == "" || !strings.Contains(job.LastResult, "error:") || job.LastStatus != "failed" || job.LastError == "" {
		t.Fatalf("failure not recorded: %+v", job)
	}
	var jobs []cronJob
	b, err := os.ReadFile(s.cron.path())
	if err != nil || json.Unmarshal(b, &jobs) != nil || len(jobs) != 1 || jobs[0].LastResult != job.LastResult {
		t.Fatalf("failure not persisted: %s, %v", b, err)
	}
}

func TestCronLoadMissingVersusUnreadable(t *testing.T) {
	s := testServer(t)
	if c, err := NewCron(s); err != nil || c == nil {
		t.Fatalf("missing jobs should yield an empty scheduler: %v", err)
	}
	if err := os.Mkdir(s.cron.path(), 0o700); err != nil {
		t.Fatal(err)
	}
	if c, err := NewCron(s); err == nil || c != nil {
		t.Fatalf("unreadable jobs should fail closed: cron=%v error=%v", c, err)
	}
}

func TestCronMinuteDeduplicationUsesWholeMinute(t *testing.T) {
	s := testServer(t)
	if _, err := s.cron.Add("hourly", "echo hourly", "5 * * * *", 0); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 12, 10, 5, 0, 0, time.UTC)
	for _, tt := range []struct {
		at   time.Time
		want int
	}{
		{start, 1},
		{start.Add(20 * time.Second), 0},
		{start.Add(time.Hour), 1},
		{start.Add(24 * time.Hour), 1},
	} {
		if got := s.cron.dueJobs(tt.at); len(got) != tt.want {
			t.Errorf("tick %v selected %d jobs, want %d", tt.at, len(got), tt.want)
		}
	}
}

func TestCronOldRunCannotOverwriteReplacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell barrier")
	}
	for _, change := range []string{"update", "recreate"} {
		t.Run(change, func(t *testing.T) {
			s := testServer(t)
			started := filepath.Join(s.wsDir, "started")
			release := filepath.Join(s.wsDir, "release")
			command := fmt.Sprintf("echo ready > %s; while [ ! -e %s ]; do sleep 0.01; done; echo old-result", strconv.Quote(started), strconv.Quote(release))
			if _, err := s.cron.Add("job", command, "", 1); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := s.cron.RunNow(ctx, "job")
				done <- err
			}()
			defer func() {
				cancel()
				s.cron.Stop()
			}()
			waitForFile(t, started)
			if _, err := s.cron.RunNow(ctx, "job"); err == nil || !strings.Contains(err.Error(), "already running") {
				t.Fatalf("non-reentrancy lost: %v", err)
			}
			if change == "recreate" {
				if _, err := s.cron.Remove("job"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := s.cron.Add("job", "echo new-result", "", 1); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			job := cronSnapshot(t, s.cron, "job")
			if job.LastRun != "" || job.LastResult != "" || job.LastStatus != "" || job.LastError != "" {
				t.Fatalf("old result contaminated replacement: %+v", job)
			}
			loaded, err := NewCron(s)
			if err != nil {
				t.Fatal(err)
			}
			if cronSnapshot(t, loaded, "job").LastRun != "" {
				t.Fatal("old result contaminated persisted replacement")
			}
			out, err := s.cron.RunNow(ctx, "job")
			if err != nil || !strings.Contains(out, "new-result") {
				t.Fatalf("replacement did not run: %q, %v", out, err)
			}
		})
	}
}

func TestCronResultSaveFailureCountsForInterval(t *testing.T) {
	s := testServer(t)
	if _, err := s.cron.Add("job", "echo completed", "", 1); err != nil {
		t.Fatal(err)
	}
	path := s.cron.path()
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := s.cron.RunNow(context.Background(), "job")
	if err == nil || !strings.Contains(err.Error(), "save cron jobs") || !strings.Contains(out, "completed") {
		t.Fatalf("execution result save failure not propagated: %q, %v", out, err)
	}
	job := cronSnapshot(t, s.cron, "job")
	last, err := time.Parse(time.RFC3339, job.LastRun)
	if err != nil || job.LastStatus != "success" {
		t.Fatalf("lost the completed attempt: %+v", job)
	}
	for _, elapsed := range []time.Duration{20 * time.Second, 40 * time.Second, time.Minute - time.Nanosecond} {
		if len(s.cron.dueJobs(last.Add(elapsed))) != 0 {
			t.Errorf("attempt repeated after %v", elapsed)
		}
	}
	if len(s.cron.dueJobs(last.Add(time.Minute))) != 1 {
		t.Fatal("next interval was skipped")
	}
	audit, err := os.ReadFile(filepath.Join(s.wsDir, "logs", "audit.log"))
	if err != nil || !strings.Contains(string(audit), "save cron jobs") {
		t.Fatalf("missing result save error in audit: %s, %v", audit, err)
	}
}

func TestCronMinuteReservedBeforeExecution(t *testing.T) {
	s := testServer(t)
	for _, name := range []string{"one", "two"} {
		if _, err := s.cron.Add(name, "echo ran", "* * * * *", 0); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Date(2026, 12, 12, 10, 5, 10, 0, time.UTC)
	if got := s.cron.dueJobs(now); len(got) != 2 {
		t.Fatalf("selected %d jobs", len(got))
	}
	// Simulate a crash after dispatch but before either result is saved.
	restarted, err := NewCron(s)
	if err != nil {
		t.Fatal(err)
	}
	if got := restarted.dueJobs(now.Add(20 * time.Second)); len(got) != 0 {
		t.Fatalf("duplicate dispatch after restart: %+v", got)
	}
	if out, err := restarted.RunNow(context.Background(), "one"); err != nil || !strings.Contains(out, "ran") {
		t.Fatalf("manual execution blocked: %q, %v", out, err)
	}
	restarted, err = NewCron(s)
	if err != nil {
		t.Fatal(err)
	}
	if got := restarted.dueJobs(now.Add(40 * time.Second)); len(got) != 0 {
		t.Fatal("manual result erased the scheduled minute")
	}
	if got := restarted.dueJobs(now.Add(time.Minute)); len(got) != 2 {
		t.Fatalf("next minute selected %d jobs", len(got))
	}
}

func TestCronLegacyLastRunMinute(t *testing.T) {
	s := testServer(t)
	const legacy = `[{"name":"old","command":"echo old","schedule":"* * * * *","last_run":"2026-12-12T18:05:15+08:00"}]`
	if err := os.WriteFile(s.cron.path(), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := NewCron(s)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 12, 10, 5, 58, 0, time.UTC)
	if len(c.dueJobs(now)) != 0 || len(c.dueJobs(now.Add(2*time.Second))) != 1 {
		t.Fatal("legacy last_run must cover just its own minute")
	}
}

func TestCronReservationSurvivesFailedResultSave(t *testing.T) {
	s := testServer(t)
	c := s.cron
	if _, err := c.Add("job", "echo done", "* * * * *", 0); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Minute)
	due := c.dueJobs(now)
	if len(due) != 1 {
		t.Fatalf("selected %d jobs", len(due))
	}
	path := c.path()
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	out, err := c.execute(context.Background(), due[0])
	if !strings.Contains(out, "done") || err == nil || !strings.Contains(err.Error(), "save cron jobs") {
		t.Fatalf("expected a completed run and a save failure: %q, %v", out, err)
	}
	if cronSnapshot(t, c, "job").LastRun == "" {
		t.Fatal("lost the attempt in memory")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".saved", path); err != nil {
		t.Fatal(err)
	}
	restarted, err := NewCron(s)
	if err != nil {
		t.Fatal(err)
	}
	if len(restarted.dueJobs(now.Add(20*time.Second))) != 0 || len(restarted.dueJobs(now.Add(time.Minute))) != 1 {
		t.Fatal("failed result save changed the reserved minute")
	}
}

func TestCronReservationFailureSkipsOnlyFiveFieldJobs(t *testing.T) {
	s := testServer(t)
	c := s.cron
	if _, err := c.Add("scheduled", "echo scheduled", "* * * * *", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Add("interval", "echo interval", "", 1); err != nil {
		t.Fatal(err)
	}
	path := c.path()
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if got := c.dueJobs(now); len(got) != 1 || got[0].Name != "interval" {
		t.Fatalf("wrong jobs on reservation failure: %+v", got)
	}
	audit, err := os.ReadFile(filepath.Join(s.wsDir, "logs", "audit.log"))
	if err != nil || !strings.Contains(string(audit), "save cron jobs") {
		t.Fatalf("missing reservation error in audit: %s, %v", audit, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := c.dueJobs(now.Add(time.Minute)); len(got) != 2 {
		t.Fatalf("missing jobs after recovery: %+v", got)
	}
}

func TestCronSaveAtomicallyReplacesFile(t *testing.T) {
	s := testServer(t)
	if _, err := s.cron.Add("one", "echo one", "", 1); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(s.cron.path())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(s.cron.path(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(s.cron.path())
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := s.cron.Add("two", "echo two", "", 1); err != nil {
		t.Fatal(err)
	}
	old, err := io.ReadAll(f)
	if err != nil || string(old) != string(before) {
		t.Fatalf("open original was modified instead of atomically replaced: %q, %v", old, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(s.cron.path())
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("replacement not 0600: %v, %v", fi, err)
		}
	}
	loaded, err := NewCron(s)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := loaded.List(); err != nil || !strings.Contains(got, "two") {
		t.Fatalf("replacement not persisted: %q, %v", got, err)
	}
}

func TestCronRunNowConcurrentMutation(t *testing.T) {
	s := testServer(t)
	if _, err := s.cron.Add("target", "echo target", "", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cron.Add("other", "echo WRONG-JOB", "", 1); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for worker := 0; worker < 3; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				if worker == 0 {
					out, _ := s.cron.RunNow(context.Background(), "target")
					if strings.Contains(out, "WRONG-JOB") {
						t.Errorf("RunNow executed another job: %q", out)
					}
				} else {
					if _, err := s.cron.Remove("target"); err != nil {
						t.Error(err)
					}
					if _, err := s.cron.Add("target", "echo target", "", 1); err != nil {
						t.Error(err)
					}
				}
			}
		}(worker)
	}
	wg.Wait()
}

func TestCronDateAndStepSemantics(t *testing.T) {
	tests := []struct {
		expr string
		at   string
		want bool
	}{
		{"0 9 1 * 1", "2026-12-01T09:00:00Z", true},
		{"0 9 1 * 1", "2026-12-07T09:00:00Z", true},
		{"0 9 1 * 1", "2026-12-08T09:00:00Z", false},
		{"0 9 1 2 1", "2026-12-07T09:00:00Z", false},
		{"0 9 * * 1", "2026-12-08T09:00:00Z", false},
		{"0 9 1 * *", "2026-12-07T09:00:00Z", false},
		{"0 9 * * *", "2026-12-08T09:00:00Z", true},
		{"0 0 */2 * *", "2026-12-01T00:00:00Z", true},
		{"0 0 */2 * *", "2026-12-02T00:00:00Z", false},
		{"0 0 */2 * *", "2026-12-31T00:00:00Z", true},
		{"0 0 1 */2 *", "2026-01-01T00:00:00Z", true},
		{"0 0 1 */2 *", "2026-02-01T00:00:00Z", false},
		{"5/15 * * * *", "2026-12-01T00:20:00Z", true},
		{"5/15 * * * *", "2026-12-01T00:50:00Z", true},
		{"5/15 * * * *", "2026-12-01T00:15:00Z", false},
		{"5-35/15 * * * *", "2026-12-01T00:35:00Z", true},
		{"5-35/15 * * * *", "2026-12-01T00:50:00Z", false},
		{"0 9 * * 7", "2026-12-06T09:00:00Z", true},
		{"0 9 * * 0", "2026-12-06T09:00:00Z", true},
		{"0 9 * * 1-7", "2026-12-06T09:00:00Z", true},
	}
	for _, tt := range tests {
		t.Run(tt.expr+"/"+tt.at, func(t *testing.T) {
			e, err := parseCron(tt.expr)
			if err != nil {
				t.Fatal(err)
			}
			at, err := time.Parse(time.RFC3339, tt.at)
			if err != nil {
				t.Fatal(err)
			}
			if got := e.matches(at); got != tt.want {
				t.Fatalf("matches = %t, want %t", got, tt.want)
			}
		})
	}
	for _, expr := range []string{"10-5 * * * *", "* 20-2 * * *", "* * 20-2 * *", "* * * 12-1 *", "* * * * 7-1", "5/0 * * * *", "*/2/3 * * * *", "1,,2 * * * *", "1-2-3 * * * *"} {
		if _, err := parseCron(expr); err == nil {
			t.Errorf("invalid expression accepted: %q", expr)
		}
	}
}

func TestCronEveryMinutesBounds(t *testing.T) {
	s := testServer(t)
	limit := int(int64(1<<63-1) / int64(time.Minute))
	for _, n := range []int{-1, limit + 1, 200000000} {
		if _, err := s.cron.Add("bad", "echo bad", "* * * * *", n); err == nil {
			t.Errorf("accepted every_minutes=%d", n)
		}
	}
	if _, err := s.cron.Add("max", "echo max", "", limit); err != nil {
		t.Fatalf("maximum safe interval rejected: %v", err)
	}
	loaded, err := NewCron(s)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := loaded.List(); err != nil || !strings.Contains(got, fmt.Sprintf("every %d min", limit)) {
		t.Fatalf("maximum safe interval did not reload: %q, %v", got, err)
	}
}
