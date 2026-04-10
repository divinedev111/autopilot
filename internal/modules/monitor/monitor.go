// Package monitor watches URLs for meaningful content changes and alerts
// the user when something important changes. Supports configurable check
// intervals and noise filtering to reduce false positives.
package monitor

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/divinedev111/autopilot/internal/agent"
	"github.com/divinedev111/autopilot/internal/config"
	"github.com/divinedev111/autopilot/internal/memory"
)

const (
	userAgent   = "Mozilla/5.0 (compatible; AutopilotBot/1.0)"
	moduleName  = "monitor"
	watchesKey  = "watches"
	snapshotPfx = "snapshot:"
)

// Watcher describes a single URL to monitor for changes.
type Watcher struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Selector  string `json:"selector,omitempty"`
	Interval  string `json:"interval"`
	LastCheck string `json:"last_check,omitempty"`
	Status    string `json:"status,omitempty"`
}

// Snapshot stores the content hash and raw text of the last fetch.
type Snapshot struct {
	Hash    string `json:"hash"`
	Content string `json:"content"`
	FetchAt string `json:"fetch_at"`
}

// New creates and initialises a monitor module, registering its tools with the agent.
func New(cfg *config.Config, mem *memory.Store, ag *agent.Agent) *Module {
	m := &Module{
		mem:    mem,
		client: &http.Client{Timeout: 30 * time.Second},
	}
	ag.RegisterTools(m.Tools())
	return m
}

// Module implements the monitoring module.
type Module struct {
	mem    *memory.Store
	client *http.Client
}

func (m *Module) Name() string        { return "monitor" }
func (m *Module) Description() string { return "Watch URLs for meaningful changes and alert on diffs" }

func (m *Module) Init(cfg map[string]any, mem *memory.Store) error {
	m.mem = mem
	m.client = &http.Client{Timeout: 30 * time.Second}

	// Ensure watchers list exists.
	raw, _ := m.mem.GetModuleState(moduleName, watchesKey)
	if raw == "" {
		data, _ := json.Marshal([]Watcher{})
		_ = m.mem.SetModuleState(moduleName, watchesKey, string(data))
	}
	return nil
}

func (m *Module) Tools() []agent.Tool {
	return []agent.Tool{
		{
			Name:        "add_watch",
			Description: "Add a new URL watcher.",
			Parameters: map[string]agent.ParameterDef{
				"name":     {Type: "string", Description: "Unique name for this watcher", Required: true},
				"url":      {Type: "string", Description: "URL to monitor", Required: true},
				"selector": {Type: "string", Description: "CSS-like description of what part of the page to watch (optional)", Required: false},
				"interval": {Type: "string", Description: "Check interval, e.g. 5m, 1h", Required: true},
			},
			Fn: m.addWatch,
		},
		{
			Name:        "list_watches",
			Description: "List all active watchers with last check time and status.",
			Parameters:  map[string]agent.ParameterDef{},
			Fn:          m.listWatches,
		},
		{
			Name:        "remove_watch",
			Description: "Remove a watcher by name.",
			Parameters: map[string]agent.ParameterDef{
				"name": {Type: "string", Description: "Name of the watcher to remove", Required: true},
			},
			Fn: m.removeWatch,
		},
		{
			Name:        "check_watch",
			Description: "Manually trigger a check on a specific watcher and report changes.",
			Parameters: map[string]agent.ParameterDef{
				"name": {Type: "string", Description: "Name of the watcher to check", Required: true},
			},
			Fn: m.checkWatch,
		},
	}
}

func (m *Module) ScheduledTasks() []ScheduledTask {
	return []ScheduledTask{
		{
			Name: "check_all_watches",
			Cron: "*/5 * * * *",
			Task: m.checkAllWatches,
		},
	}
}

// --- Tool implementations ---

func (m *Module) addWatch(_ context.Context, args map[string]any) (string, error) {
	name, _ := args["name"].(string)
	rawURL, _ := args["url"].(string)
	selector, _ := args["selector"].(string)
	interval, _ := args["interval"].(string)

	if name == "" || rawURL == "" || interval == "" {
		return "", fmt.Errorf("name, url, and interval are required")
	}

	watches := m.loadWatches()

	for _, w := range watches {
		if w.Name == name {
			return "", fmt.Errorf("watcher %q already exists", name)
		}
	}

	watches = append(watches, Watcher{
		Name:     name,
		URL:      rawURL,
		Selector: selector,
		Interval: interval,
		Status:   "new",
	})

	m.saveWatches(watches)
	return fmt.Sprintf("Watcher %q added for %s (interval: %s)", name, rawURL, interval), nil
}

func (m *Module) listWatches(_ context.Context, _ map[string]any) (string, error) {
	watches := m.loadWatches()
	if len(watches) == 0 {
		return "No active watchers.", nil
	}

	var sb strings.Builder
	for i, w := range watches {
		fmt.Fprintf(&sb, "%d. %s\n   URL: %s\n   Interval: %s | Status: %s",
			i+1, w.Name, w.URL, w.Interval, w.Status)
		if w.Selector != "" {
			fmt.Fprintf(&sb, " | Selector: %s", w.Selector)
		}
		if w.LastCheck != "" {
			fmt.Fprintf(&sb, " | Last check: %s", w.LastCheck)
		}
		sb.WriteString("\n\n")
	}
	return sb.String(), nil
}

func (m *Module) removeWatch(_ context.Context, args map[string]any) (string, error) {
	name, _ := args["name"].(string)
	if name == "" {
		return "", fmt.Errorf("name is required")
	}

	watches := m.loadWatches()
	found := false
	filtered := watches[:0]
	for _, w := range watches {
		if w.Name == name {
			found = true
			continue
		}
		filtered = append(filtered, w)
	}
	if !found {
		return "", fmt.Errorf("watcher %q not found", name)
	}

	m.saveWatches(filtered)
	return fmt.Sprintf("Watcher %q removed.", name), nil
}

func (m *Module) checkWatch(ctx context.Context, args map[string]any) (string, error) {
	name, _ := args["name"].(string)
	if name == "" {
		return "", fmt.Errorf("name is required")
	}

	watches := m.loadWatches()
	for i, w := range watches {
		if w.Name == name {
			result, err := m.doCheck(ctx, &watches[i])
			if err != nil {
				return "", err
			}
			m.saveWatches(watches)
			return result, nil
		}
	}
	return "", fmt.Errorf("watcher %q not found", name)
}

// --- Scheduled task ---

func (m *Module) checkAllWatches(ctx context.Context, a *agent.Agent) error {
	watches := m.loadWatches()
	var alerts []string

	for i := range watches {
		result, err := m.doCheck(ctx, &watches[i])
		if err != nil {
			watches[i].Status = "error: " + err.Error()
			continue
		}
		if strings.Contains(result, "CHANGED") {
			alerts = append(alerts, result)
		}
	}

	m.saveWatches(watches)

	if len(alerts) > 0 {
		a.Notify(fmt.Sprintf("[monitor] %d watcher(s) detected changes:\n%s",
			len(alerts), strings.Join(alerts, "\n---\n")))
	}
	return nil
}

// --- Helpers ---

func (m *Module) doCheck(ctx context.Context, w *Watcher) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, w.URL, nil)
	if err != nil {
		return "", fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := m.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetching %s: %w", w.URL, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return "", fmt.Errorf("reading body: %w", err)
	}

	content := string(body)
	hash := fmt.Sprintf("%x", sha256.Sum256(body))
	now := time.Now().UTC().Format(time.RFC3339)

	w.LastCheck = now

	// Load previous snapshot.
	snapKey := snapshotPfx + w.Name
	prevRaw, _ := m.mem.GetModuleState(moduleName, snapKey)

	// Save current snapshot.
	snap := Snapshot{
		Hash:    hash,
		Content: truncate(content, 100_000),
		FetchAt: now,
	}
	snapData, _ := json.Marshal(snap)
	_ = m.mem.SetModuleState(moduleName, snapKey, string(snapData))

	if prevRaw == "" {
		w.Status = "ok (first check)"
		return fmt.Sprintf("[%s] First snapshot captured (%d bytes).", w.Name, len(content)), nil
	}

	var prev Snapshot
	if err := json.Unmarshal([]byte(prevRaw), &prev); err != nil {
		w.Status = "ok (first check)"
		return fmt.Sprintf("[%s] First snapshot captured (%d bytes).", w.Name, len(content)), nil
	}

	if prev.Hash == hash {
		w.Status = "ok (no change)"
		return fmt.Sprintf("[%s] No change detected.", w.Name), nil
	}

	// Meaningful change detection: compare line-by-line to produce a summary.
	diff := diffSummary(prev.Content, content)
	if diff == "" {
		w.Status = "ok (insignificant change)"
		return fmt.Sprintf("[%s] Minor/insignificant change (timestamps, etc.).", w.Name), nil
	}

	w.Status = "CHANGED"
	return fmt.Sprintf("[%s] CHANGED — diff summary:\n%s", w.Name, diff), nil
}

// diffSummary produces a human-readable summary of what changed between two
// text snapshots.
func diffSummary(old, new string) string {
	oldLines := strings.Split(old, "\n")
	newLines := strings.Split(new, "\n")

	oldSet := make(map[string]struct{}, len(oldLines))
	for _, l := range oldLines {
		oldSet[strings.TrimSpace(l)] = struct{}{}
	}

	var added []string
	for _, l := range newLines {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		if _, exists := oldSet[trimmed]; !exists {
			if !looksLikeNoise(trimmed) {
				added = append(added, "+ "+trimmed)
			}
		}
	}

	newSet := make(map[string]struct{}, len(newLines))
	for _, l := range newLines {
		newSet[strings.TrimSpace(l)] = struct{}{}
	}
	var removed []string
	for _, l := range oldLines {
		trimmed := strings.TrimSpace(l)
		if trimmed == "" {
			continue
		}
		if _, exists := newSet[trimmed]; !exists {
			if !looksLikeNoise(trimmed) {
				removed = append(removed, "- "+trimmed)
			}
		}
	}

	const maxDiffLines = 40
	var sb strings.Builder
	if len(added) > 0 {
		sb.WriteString("Added:\n")
		for i, l := range added {
			if i >= maxDiffLines {
				fmt.Fprintf(&sb, "  ... and %d more lines\n", len(added)-maxDiffLines)
				break
			}
			sb.WriteString("  " + l + "\n")
		}
	}
	if len(removed) > 0 {
		sb.WriteString("Removed:\n")
		for i, l := range removed {
			if i >= maxDiffLines {
				fmt.Fprintf(&sb, "  ... and %d more lines\n", len(removed)-maxDiffLines)
				break
			}
			sb.WriteString("  " + l + "\n")
		}
	}
	return sb.String()
}

// looksLikeNoise returns true for lines that are probably timestamps,
// nonces, or other dynamic content that doesn't represent a real change.
func looksLikeNoise(line string) bool {
	lower := strings.ToLower(line)
	noiseIndicators := []string{
		"timestamp", "nonce", "csrf", "cache-bust", "generated at",
		"request-id", "x-request", "__cf_bm",
	}
	for _, n := range noiseIndicators {
		if strings.Contains(lower, n) {
			return true
		}
	}
	allDigits := true
	for _, r := range strings.ReplaceAll(line, " ", "") {
		if r < '0' || r > '9' {
			allDigits = false
			break
		}
	}
	return allDigits && len(line) > 5
}

func (m *Module) loadWatches() []Watcher {
	raw, err := m.mem.GetModuleState(moduleName, watchesKey)
	if err != nil || raw == "" {
		return nil
	}
	var watches []Watcher
	if err := json.Unmarshal([]byte(raw), &watches); err != nil {
		return nil
	}
	return watches
}

func (m *Module) saveWatches(watches []Watcher) {
	data, err := json.Marshal(watches)
	if err != nil {
		return
	}
	_ = m.mem.SetModuleState(moduleName, watchesKey, string(data))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// ScheduledTask matches the interface expected by the module system.
type ScheduledTask struct {
	Name string
	Cron string
	Task func(ctx context.Context, a *agent.Agent) error
}
