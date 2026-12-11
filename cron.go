package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Local scheduler. Jobs run shell commands and log results.
// They cannot wake Gemini (no such official entry point); results wait
// in workspace/cron/ logs and todo for the next connection.

type cronJob struct {
	Name         string `json:"name"`
	Command      string `json:"command"`
	Schedule     string `json:"schedule,omitempty"` // 5-field cron
	EveryMinutes int    `json:"every_minutes,omitempty"`
	LastRun      string `json:"last_run,omitempty"`
	LastResult   string `json:"last_result,omitempty"`
}

type Cron struct {
	s       *Server
	mu      sync.Mutex
	jobs    []cronJob
	running map[string]bool
}

func NewCron(s *Server) *Cron {
	c := &Cron{s: s, running: map[string]bool{}}
	c.load()
	return c
}

func (c *Cron) path() string { return filepath.Join(c.s.wsDir, "cron", "jobs.json") }

func (c *Cron) load() {
	if b, err := os.ReadFile(c.path()); err == nil {
		_ = json.Unmarshal(b, &c.jobs)
	}
}

func (c *Cron) save() {
	b, _ := json.MarshalIndent(c.jobs, "", "  ")
	_ = os.WriteFile(c.path(), b, 0o644)
}

func (c *Cron) List() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.jobs) == 0 {
		return "no scheduled jobs", nil
	}
	var lines []string
	for _, j := range c.jobs {
		when := j.Schedule
		if j.EveryMinutes > 0 {
			when = fmt.Sprintf("every %d min", j.EveryMinutes)
		}
		lines = append(lines, fmt.Sprintf("- %s [%s] %s | last: %s %s", j.Name, when, j.Command, j.LastRun, j.LastResult))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n"), nil
}

var cronNameOK = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (c *Cron) Add(name, command, schedule string, everyMinutes int) (string, error) {
	if !cronNameOK.MatchString(name) {
		return "", fmt.Errorf("job name must be [A-Za-z0-9_-]{1,64}")
	}
	if strings.TrimSpace(command) == "" {
		return "", fmt.Errorf("command required")
	}
	if schedule == "" && everyMinutes <= 0 {
		return "", fmt.Errorf("schedule (cron expr) or every_minutes required")
	}
	if schedule != "" {
		if _, err := parseCron(schedule); err != nil {
			return "", err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, j := range c.jobs {
		if j.Name == name {
			c.jobs[i] = cronJob{Name: name, Command: command, Schedule: schedule, EveryMinutes: everyMinutes}
			c.save()
			return "updated job " + name, nil
		}
	}
	c.jobs = append(c.jobs, cronJob{Name: name, Command: command, Schedule: schedule, EveryMinutes: everyMinutes})
	c.save()
	return "added job " + name + " (runs locally, logs to workspace/cron/, cannot wake you)", nil
}

func (c *Cron) Remove(name string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.jobs[:0]
	for _, j := range c.jobs {
		if j.Name != name {
			out = append(out, j)
		}
	}
	c.jobs = out
	c.save()
	return "removed " + name, nil
}

func (c *Cron) RunNow(name string) (string, error) {
	c.mu.Lock()
	var job *cronJob
	for i := range c.jobs {
		if c.jobs[i].Name == name {
			job = &c.jobs[i]
		}
	}
	c.mu.Unlock()
	if job == nil {
		return "", fmt.Errorf("job not found: %s", name)
	}
	return c.execute(*job), nil
}

func (c *Cron) execute(job cronJob) string {
	c.mu.Lock()
	if c.running[job.Name] {
		c.mu.Unlock()
		return "[already running]"
	}
	c.running[job.Name] = true
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.running, job.Name)
		c.mu.Unlock()
	}()
	out, _ := c.s.shell(job.Command, 0, c.s.wsDir)
	stamp := time.Now().Format(time.RFC3339)
	logPath := filepath.Join(c.s.wsDir, "cron", job.Name+".log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		fmt.Fprintf(f, "\n=== %s %s ===\n%s\n", stamp, job.Command, out)
		f.Close()
	}
	c.mu.Lock()
	for i := range c.jobs {
		if c.jobs[i].Name == job.Name {
			c.jobs[i].LastRun = stamp
			res := strings.TrimSpace(out)
			if len(res) > 200 {
				res = res[:200]
			}
			c.jobs[i].LastResult = res
		}
	}
	c.save()
	c.mu.Unlock()
	c.s.audit("cron run %s", job.Name)
	return out
}

func (c *Cron) Run() {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	lastMinute := -1
	for now := range ticker.C {
		c.mu.Lock()
		jobs := make([]cronJob, len(c.jobs))
		copy(jobs, c.jobs)
		c.mu.Unlock()
		for _, job := range jobs {
			due := false
			if job.EveryMinutes > 0 {
				if job.LastRun == "" {
					due = true
				} else if t, err := time.Parse(time.RFC3339, job.LastRun); err == nil {
					due = now.Sub(t) >= time.Duration(job.EveryMinutes)*time.Minute
				}
			} else if job.Schedule != "" && now.Minute() != lastMinute {
				if expr, err := parseCron(job.Schedule); err == nil && expr.matches(now) {
					due = true
				}
			}
			if due {
				go c.execute(job)
			}
		}
		lastMinute = now.Minute()
	}
}

// --- tiny 5-field cron matcher: min hour dom mon dow; supports *, */n, a, a-b, a,b ---

type cronExpr struct{ fields [5]string }

func parseCron(s string) (cronExpr, error) {
	parts := strings.Fields(s)
	if len(parts) != 5 {
		return cronExpr{}, fmt.Errorf("cron schedule must have 5 fields: min hour dom mon dow")
	}
	var e cronExpr
	copy(e.fields[:], parts)
	ranges := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, f := range e.fields {
		for _, part := range strings.Split(f, ",") {
			base := part
			if j := strings.Index(part, "/"); j >= 0 {
				base = part[:j]
				if n, err := strconv.Atoi(part[j+1:]); err != nil || n <= 0 {
					return e, fmt.Errorf("bad cron step in %q", f)
				}
			}
			if base == "*" {
				continue
			}
			lo, hi := base, base
			if strings.Contains(base, "-") {
				lo, hi, _ = strings.Cut(base, "-")
			}
			for _, v := range []string{lo, hi} {
				n, err := strconv.Atoi(v)
				if err != nil || n < ranges[i][0] || n > ranges[i][1] {
					return e, fmt.Errorf("cron field %q out of range %d-%d", f, ranges[i][0], ranges[i][1])
				}
			}
		}
	}
	return e, nil
}

func (e cronExpr) matches(t time.Time) bool {
	dow := int(t.Weekday())
	vals := [5]int{t.Minute(), t.Hour(), t.Day(), int(t.Month()), dow}
	if e.fields[4] != "*" && !fieldMatches(e.fields[4], dow) && dow == 0 && fieldMatches(e.fields[4], 7) {
		vals[4] = 7
	}
	for i, f := range e.fields {
		if !fieldMatches(f, vals[i]) {
			return false
		}
	}
	return true
}

func fieldMatches(field string, val int) bool {
	for _, part := range strings.Split(field, ",") {
		step := 1
		if i := strings.Index(part, "/"); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n <= 0 {
				continue
			}
			step = n
			part = part[:i]
		}
		lo, hi := val, val
		if part == "*" {
			lo, hi = 0, 59
		} else if strings.Contains(part, "-") {
			a, b, _ := strings.Cut(part, "-")
			lo, _ = strconv.Atoi(a)
			hi, _ = strconv.Atoi(b)
		} else {
			n, err := strconv.Atoi(part)
			if err != nil {
				continue
			}
			lo, hi = n, n
		}
		if val >= lo && val <= hi && (val-lo)%step == 0 {
			return true
		}
	}
	return false
}
