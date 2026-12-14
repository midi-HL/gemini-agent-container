package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	Name            string `json:"name"`
	Command         string `json:"command"`
	Schedule        string `json:"schedule,omitempty"` // 5-field cron
	EveryMinutes    int    `json:"every_minutes,omitempty"`
	LastFiredMinute *int64 `json:"last_fired_minute,omitempty"` // scheduled Unix minute, independent of completion
	LastRun         string `json:"last_run,omitempty"`
	LastResult      string `json:"last_result,omitempty"`
	LastStatus      string `json:"last_status,omitempty"`
	LastError       string `json:"last_error,omitempty"`
	generation      uint64 // process-local identity; never reused after update/remove
}

type Cron struct {
	s          *Server
	mu         sync.Mutex
	jobs       []cronJob
	running    map[string]bool
	stopping   bool
	active     sync.WaitGroup
	generation uint64
}

func NewCron(s *Server) (*Cron, error) {
	c := &Cron{s: s, running: map[string]bool{}}
	if err := c.load(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Cron) path() string { return filepath.Join(c.s.wsDir, "cron", "jobs.json") }

func (c *Cron) load() error {
	b, err := os.ReadFile(c.path())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read cron jobs %s: %w", c.path(), err)
	}
	var jobs []cronJob
	if err := json.Unmarshal(b, &jobs); err != nil {
		return fmt.Errorf("decode cron jobs %s: %w", c.path(), err)
	}
	seen := make(map[string]bool, len(jobs))
	for i, job := range jobs {
		if err := validateCronJob(job); err != nil {
			return fmt.Errorf("cron jobs %s: job %d: %w", c.path(), i+1, err)
		}
		if seen[job.Name] {
			return fmt.Errorf("cron jobs %s: duplicate name %q", c.path(), job.Name)
		}
		seen[job.Name] = true
		// Older files only recorded completion. Use it once as a conservative
		// estimate, never in place of a known dispatch minute.
		if job.EveryMinutes == 0 && job.LastFiredMinute == nil && job.LastRun != "" {
			last, _ := time.Parse(time.RFC3339, job.LastRun) // validated above
			minute := last.Unix() / 60
			jobs[i].LastFiredMinute = &minute
		}
		jobs[i].generation = uint64(i) + 1
	}
	c.jobs = jobs
	c.generation = uint64(len(jobs))
	return nil
}

// The caller holds mu. Edits and dispatch reservations require a successful
// save before publication. A completed attempt already happened either way.
func (c *Cron) saveLocked(jobs []cronJob) error {
	b, err := json.MarshalIndent(jobs, "", "  ")
	if err == nil {
		err = atomicWriteFile(c.path(), b, 0o600, nil)
	}
	if err != nil {
		return fmt.Errorf("save cron jobs %s: %w", c.path(), err)
	}
	return nil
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

const maxEveryMinutes = int64(1<<63-1) / int64(time.Minute)

func validateCronJob(job cronJob) error {
	if !cronNameOK.MatchString(job.Name) {
		return fmt.Errorf("job name must be [A-Za-z0-9_-]{1,64}")
	}
	if strings.TrimSpace(job.Command) == "" {
		return fmt.Errorf("command required")
	}
	if job.EveryMinutes < 0 || int64(job.EveryMinutes) > maxEveryMinutes {
		return fmt.Errorf("every_minutes must be between 1 and %d (or 0 with a cron schedule)", maxEveryMinutes)
	}
	if job.Schedule == "" && job.EveryMinutes == 0 {
		return fmt.Errorf("schedule (cron expr) or every_minutes required")
	}
	if job.Schedule != "" {
		if _, err := parseCron(job.Schedule); err != nil {
			return err
		}
	}
	if job.LastRun != "" {
		if _, err := time.Parse(time.RFC3339, job.LastRun); err != nil {
			return fmt.Errorf("invalid last_run: %w", err)
		}
	}
	return nil
}

func (c *Cron) Add(name, command, schedule string, everyMinutes int) (string, error) {
	job := cronJob{Name: name, Command: command, Schedule: schedule, EveryMinutes: everyMinutes}
	if err := validateCronJob(job); err != nil {
		return "", err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopping {
		return "", fmt.Errorf("scheduler stopped")
	}
	if c.generation == ^uint64(0) {
		return "", fmt.Errorf("job generation exhausted")
	}
	job.generation = c.generation + 1
	jobs := append([]cronJob(nil), c.jobs...)
	updated := false
	for i, j := range jobs {
		if j.Name == name {
			jobs[i] = job
			updated = true
			break
		}
	}
	if !updated {
		jobs = append(jobs, job)
	}
	if err := c.saveLocked(jobs); err != nil {
		return "", err
	}
	c.jobs = jobs
	c.generation = job.generation
	if updated {
		return "updated job " + name, nil
	}
	return "added job " + name + " (runs locally, logs to workspace/cron/, cannot wake you)", nil
}

func (c *Cron) Remove(name string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]cronJob, 0, len(c.jobs))
	for _, j := range c.jobs {
		if j.Name != name {
			out = append(out, j)
		}
	}
	if err := c.saveLocked(out); err != nil {
		return "", err
	}
	c.jobs = out
	return "removed " + name, nil
}

func (c *Cron) RunNow(ctx context.Context, name string) (string, error) {
	c.mu.Lock()
	var job cronJob
	found := false
	for i := range c.jobs {
		if c.jobs[i].Name == name {
			job, found = c.jobs[i], true
			break
		}
	}
	c.mu.Unlock()
	if !found {
		return "", fmt.Errorf("job not found: %s", name)
	}
	return c.execute(ctx, job)
}

func (c *Cron) claim(ctx context.Context, job cronJob) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopping {
		return fmt.Errorf("scheduler stopped")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	current := false
	for _, j := range c.jobs {
		if j.Name == job.Name && j.generation == job.generation {
			current = true
			break
		}
	}
	if !current {
		return fmt.Errorf("job deleted or updated: %s", job.Name)
	}
	if c.running[job.Name] {
		return fmt.Errorf("job already running: %s", job.Name)
	}
	// Generation validation, reservation and WaitGroup.Add are one critical section.
	c.running[job.Name] = true
	c.active.Add(1)
	return nil
}

func (c *Cron) execute(ctx context.Context, job cronJob) (string, error) {
	if err := c.claim(ctx, job); err != nil {
		return "", err
	}
	defer func() {
		c.mu.Lock()
		delete(c.running, job.Name)
		c.mu.Unlock()
		c.active.Done()
	}()
	out, shellErr := c.s.shell(ctx, job.Command, 0, c.s.wsDir)
	status, lastError := "success", ""
	if shellErr != nil {
		status, lastError = "failed", shellErr.Error()
		out += "\nerror: " + lastError
	}
	stamp := time.Now().Format(time.RFC3339)
	logPath := filepath.Join(c.s.wsDir, "cron", job.Name+".log")
	f, logErr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if logErr == nil {
		_, logErr = fmt.Fprintf(f, "\n=== %s %s %s ===\n%s\n", stamp, status, job.Command, out)
		logErr = errors.Join(logErr, f.Close())
	}
	if logErr != nil {
		logErr = fmt.Errorf("write cron log %s: %w", logPath, logErr)
	}
	c.mu.Lock()
	var saveErr error
	for i := range c.jobs {
		if c.jobs[i].Name == job.Name && c.jobs[i].generation == job.generation {
			current := &c.jobs[i]
			current.LastRun = stamp
			current.LastStatus = status
			current.LastError = lastError
			res := strings.TrimSpace(out)
			if shellErr != nil {
				res = "error: " + lastError + " | " + res
			}
			if len(res) > 200 {
				res = res[:200]
			}
			current.LastResult = res
			saveErr = c.saveLocked(c.jobs)
			break
		}
	}
	c.mu.Unlock()
	err := errors.Join(shellErr, logErr, saveErr)
	c.s.audit("cron run %s status=%s error=%v", job.Name, status, err)
	return out, err
}

func (c *Cron) Stop() {
	c.mu.Lock()
	c.stopping = true
	c.mu.Unlock()
	c.active.Wait()
}

func (c *Cron) Run(ctx context.Context) {
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		var now time.Time
		select {
		case <-ctx.Done():
			return
		case now = <-ticker.C:
		}
		for _, job := range c.dueJobs(now) {
			go func() {
				if _, err := c.execute(ctx, job); err != nil {
					c.s.audit("cron dispatch %s error=%v", job.Name, err)
				}
			}()
		}
	}
}

// Reserve matching five-field jobs in one atomic write before dispatch.
// execute still checks each snapshot's generation and rejects overlapping runs.
func (c *Cron) dueJobs(now time.Time) []cronJob {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopping {
		return nil
	}
	minute := now.Unix() / 60
	var jobs, reserved []cronJob
	for i, job := range c.jobs {
		if c.running[job.Name] {
			continue
		}
		if job.EveryMinutes > 0 {
			if job.LastRun != "" {
				last, err := time.Parse(time.RFC3339, job.LastRun)
				if err != nil || now.Sub(last) < time.Duration(job.EveryMinutes)*time.Minute {
					continue
				}
			}
		} else {
			if job.LastFiredMinute != nil && *job.LastFiredMinute == minute {
				continue
			}
			expr, err := parseCron(job.Schedule)
			if err != nil || !expr.matches(now) {
				continue
			}
			if reserved == nil {
				reserved = slices.Clone(c.jobs)
			}
			job.LastFiredMinute = &minute
			reserved[i] = job
		}
		jobs = append(jobs, job)
	}
	if reserved != nil {
		if err := c.saveLocked(reserved); err != nil {
			c.s.audit("cron skip scheduled minute %d error=%v", minute, err)
			return slices.DeleteFunc(jobs, func(job cronJob) bool { return job.EveryMinutes == 0 })
		}
		c.jobs = reserved
	}
	return jobs
}

// Five fields: min hour dom mon dow. Lists accept *, a, a-b and their /n
// steps; a/n means a through the field maximum. Sunday is either 0 or 7.
type cronExpr struct {
	fields [5]uint64
	domAny bool
	dowAny bool
}

func parseCron(s string) (cronExpr, error) {
	parts := strings.Fields(s)
	if len(parts) != 5 {
		return cronExpr{}, fmt.Errorf("cron schedule must have 5 fields: min hour dom mon dow")
	}
	e := cronExpr{domAny: parts[2] == "*", dowAny: parts[4] == "*"}
	ranges := [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	for i, f := range parts {
		values, err := parseCronField(f, ranges[i][0], ranges[i][1])
		if err != nil {
			return cronExpr{}, fmt.Errorf("cron field %d (%q): %w", i+1, f, err)
		}
		e.fields[i] = values
	}
	if e.fields[4]&(1<<7) != 0 {
		e.fields[4] |= 1 // normalize Sunday's alias
	}
	return e, nil
}

func (e cronExpr) matches(t time.Time) bool {
	if e.fields[0]&(1<<t.Minute()) == 0 || e.fields[1]&(1<<t.Hour()) == 0 || e.fields[3]&(1<<int(t.Month())) == 0 {
		return false
	}
	dom := e.fields[2]&(1<<t.Day()) != 0
	dow := e.fields[4]&(1<<int(t.Weekday())) != 0
	if e.domAny {
		return dow
	}
	if e.dowAny {
		return dom
	}
	return dom || dow
}

func cronNumber(s string) (int, error) {
	if s == "" || strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return 0, fmt.Errorf("invalid number %q", s)
	}
	return strconv.Atoi(s)
}

func parseCronField(field string, min, max int) (uint64, error) {
	var values uint64
	for _, part := range strings.Split(field, ",") {
		step := 1
		base, stepText, hasStep := strings.Cut(part, "/")
		if hasStep {
			n, err := cronNumber(stepText)
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("invalid step in %q", part)
			}
			step = n
		}
		lo, hi := min, max
		if base != "*" {
			a, b, isRange := strings.Cut(base, "-")
			n, err := cronNumber(a)
			if err != nil {
				return 0, err
			}
			lo = n
			if isRange {
				hi, err = cronNumber(b)
				if err != nil {
					return 0, err
				}
			} else if !hasStep {
				hi = lo
			}
		}
		if lo < min || hi > max || lo > hi {
			return 0, fmt.Errorf("range %d-%d must be ascending and within %d-%d", lo, hi, min, max)
		}
		for n := lo; n <= hi; n++ {
			if (n-lo)%step == 0 {
				values |= uint64(1) << n
			}
		}
	}
	return values, nil
}
