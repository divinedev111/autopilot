// Package scheduler provides a simple cron-based task runner. It parses
// standard 5-field cron expressions and runs tasks in goroutines at their
// scheduled times.
package scheduler

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Scheduler manages recurring tasks. Call Add to register tasks, Start to
// begin the run loop, and Stop to shut it down gracefully.
type Scheduler struct {
	mu    sync.Mutex
	tasks []scheduledJob
	stop  chan struct{}
	done  chan struct{}
}

type scheduledJob struct {
	name string
	cron cronExpr
	task func(ctx context.Context) error
	next time.Time
}

// New creates a Scheduler ready to accept tasks.
func New() *Scheduler {
	return &Scheduler{
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
}

// Add registers a named task with a cron expression. The cron format is the
// standard 5-field layout: minute hour day-of-month month day-of-week.
// Supports integers, '*', comma-separated lists, and step syntax (*/n).
func (s *Scheduler) Add(name, cron string, task func(ctx context.Context) error) error {
	expr, err := parseCron(cron)
	if err != nil {
		return fmt.Errorf("scheduler: parse cron for %s: %w", name, err)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.tasks = append(s.tasks, scheduledJob{
		name: name,
		cron: expr,
		task: task,
		next: expr.nextAfter(time.Now()),
	})

	log.Printf("[scheduler] added task %q with cron %q", name, cron)
	return nil
}

// Start begins the scheduler loop. It checks every 30 seconds for tasks
// whose next run time has passed, executes them, and computes the next run.
// Blocks until Stop is called.
func (s *Scheduler) Start() {
	defer close(s.done)

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	log.Printf("[scheduler] started with %d tasks", len(s.tasks))

	for {
		select {
		case <-s.stop:
			log.Printf("[scheduler] stopped")
			return
		case now := <-ticker.C:
			s.mu.Lock()
			for i := range s.tasks {
				job := &s.tasks[i]
				if now.After(job.next) || now.Equal(job.next) {
					go s.runTask(job)
					job.next = job.cron.nextAfter(now)
				}
			}
			s.mu.Unlock()
		}
	}
}

// Stop signals the scheduler to shut down and waits for it to finish.
func (s *Scheduler) Stop() {
	close(s.stop)
	<-s.done
}

func (s *Scheduler) runTask(job *scheduledJob) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	log.Printf("[scheduler] running task %q", job.name)
	if err := job.task(ctx); err != nil {
		log.Printf("[scheduler] task %q failed: %v", job.name, err)
	} else {
		log.Printf("[scheduler] task %q completed", job.name)
	}
}

// --- cron expression parser ---

// cronExpr holds parsed sets of valid values for each cron field.
type cronExpr struct {
	minutes  []int // 0-59
	hours    []int // 0-23
	days     []int // 1-31
	months   []int // 1-12
	weekdays []int // 0-6 (0 = Sunday)
}

// parseCron parses a 5-field cron expression.
func parseCron(s string) (cronExpr, error) {
	fields := strings.Fields(s)
	if len(fields) != 5 {
		return cronExpr{}, fmt.Errorf("expected 5 fields, got %d", len(fields))
	}

	minutes, err := parseField(fields[0], 0, 59)
	if err != nil {
		return cronExpr{}, fmt.Errorf("minute: %w", err)
	}

	hours, err := parseField(fields[1], 0, 23)
	if err != nil {
		return cronExpr{}, fmt.Errorf("hour: %w", err)
	}

	days, err := parseField(fields[2], 1, 31)
	if err != nil {
		return cronExpr{}, fmt.Errorf("day: %w", err)
	}

	months, err := parseField(fields[3], 1, 12)
	if err != nil {
		return cronExpr{}, fmt.Errorf("month: %w", err)
	}

	weekdays, err := parseField(fields[4], 0, 6)
	if err != nil {
		return cronExpr{}, fmt.Errorf("weekday: %w", err)
	}

	return cronExpr{
		minutes:  minutes,
		hours:    hours,
		days:     days,
		months:   months,
		weekdays: weekdays,
	}, nil
}

// parseField parses a single cron field. Supports:
//   - "*"          all values in [min, max]
//   - "5"          single value
//   - "1,15,30"    comma-separated list
//   - "*/5"        step over full range
func parseField(field string, min, max int) ([]int, error) {
	if field == "*" {
		return rangeSlice(min, max, 1), nil
	}

	// Step syntax: */n
	if strings.HasPrefix(field, "*/") {
		step, err := strconv.Atoi(field[2:])
		if err != nil || step <= 0 {
			return nil, fmt.Errorf("invalid step %q", field)
		}
		return rangeSlice(min, max, step), nil
	}

	// Comma-separated list or single value.
	parts := strings.Split(field, ",")
	var vals []int
	for _, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return nil, fmt.Errorf("invalid value %q", p)
		}
		if v < min || v > max {
			return nil, fmt.Errorf("value %d out of range [%d, %d]", v, min, max)
		}
		vals = append(vals, v)
	}
	return vals, nil
}

func rangeSlice(min, max, step int) []int {
	var out []int
	for i := min; i <= max; i += step {
		out = append(out, i)
	}
	return out
}

// nextAfter computes the next time after t that matches the cron expression.
func (c cronExpr) nextAfter(t time.Time) time.Time {
	// Start from the next full minute.
	t = t.Truncate(time.Minute).Add(time.Minute)

	// Search bounded to ~2 years to prevent infinite loops on bad expressions.
	limit := t.Add(2 * 365 * 24 * time.Hour)
	for t.Before(limit) {
		if c.matches(t) {
			return t
		}
		t = t.Add(time.Minute)
	}

	// Fallback: shouldn't happen with valid cron expressions.
	return t
}

func (c cronExpr) matches(t time.Time) bool {
	return contains(c.minutes, t.Minute()) &&
		contains(c.hours, t.Hour()) &&
		contains(c.days, t.Day()) &&
		contains(c.months, int(t.Month())) &&
		contains(c.weekdays, int(t.Weekday()))
}

func contains(slice []int, val int) bool {
	for _, v := range slice {
		if v == val {
			return true
		}
	}
	return false
}
