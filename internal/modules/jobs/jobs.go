package jobs

import (
	"context"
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
	userAgent  = "Mozilla/5.0 (compatible; AutopilotBot/1.0)"
	moduleName = "jobs"
	appsKey    = "applications"
	hnAPIBase  = "https://hacker-news.firebaseio.com/v0"
	hnUser     = "whoishiring"
)

// Application tracks a single job the user has applied to or is interested in.
type Application struct {
	Company   string `json:"company"`
	Title     string `json:"title"`
	URL       string `json:"url,omitempty"`
	Status    string `json:"status"`
	AddedAt   string `json:"added_at"`
	UpdatedAt string `json:"updated_at"`
}

// Module implements the job search and tracking module.
type Module struct {
	mem        *memory.Store
	client     *http.Client
	keywords   []string
	location   string
	experience string
}

// New creates and initialises a jobs module, registering its tools with the agent.
func New(cfg *config.Config, mem *memory.Store, ag *agent.Agent) *Module {
	m := &Module{
		mem:    mem,
		client: &http.Client{Timeout: 30 * time.Second},
	}

	if modCfg := cfg.ModuleConfig("jobs"); modCfg != nil {
		if kw, ok := modCfg["keywords"].([]any); ok {
			for _, k := range kw {
				if s, ok := k.(string); ok {
					m.keywords = append(m.keywords, s)
				}
			}
		}
		if loc, ok := modCfg["location"].(string); ok {
			m.location = loc
		}
		if exp, ok := modCfg["experience"].(string); ok {
			m.experience = exp
		}
	}

	ag.RegisterTools(m.Tools())
	return m
}

func (m *Module) Name() string        { return "jobs" }
func (m *Module) Description() string { return "Job search, application tracking, and cover letter generation" }

func (m *Module) Init(cfg map[string]any, mem *memory.Store) error {
	m.mem = mem
	m.client = &http.Client{Timeout: 30 * time.Second}

	if kw, ok := cfg["keywords"]; ok {
		if arr, ok := kw.([]any); ok {
			for _, v := range arr {
				if s, ok := v.(string); ok {
					m.keywords = append(m.keywords, s)
				}
			}
		}
	}
	if loc, ok := cfg["location"].(string); ok {
		m.location = loc
	}
	if exp, ok := cfg["experience"].(string); ok {
		m.experience = exp
	}

	return nil
}

func (m *Module) Tools() []agent.Tool {
	return []agent.Tool{
		{
			Name:        "search_jobs",
			Description: "Search for jobs from HN Who's Hiring threads. Returns matching listings.",
			Parameters: map[string]agent.ParameterDef{
				"keywords": {Type: "string", Description: "Comma-separated keywords to search for", Required: true},
				"location": {Type: "string", Description: "Location filter (optional)", Required: false},
			},
			Fn: m.searchJobs,
		},
		{
			Name:        "add_job",
			Description: "Track a job application.",
			Parameters: map[string]agent.ParameterDef{
				"company": {Type: "string", Description: "Company name", Required: true},
				"title":   {Type: "string", Description: "Job title", Required: true},
				"url":     {Type: "string", Description: "Job listing URL", Required: true},
				"status":  {Type: "string", Description: "Application status", Required: true, Enum: []string{"applied", "interview", "offer", "rejected"}},
			},
			Fn: m.addJob,
		},
		{
			Name:        "list_jobs",
			Description: "List all tracked job applications with their status.",
			Parameters:  map[string]agent.ParameterDef{},
			Fn:          m.listJobs,
		},
		{
			Name:        "update_job",
			Description: "Update the status of a tracked job application.",
			Parameters: map[string]agent.ParameterDef{
				"company": {Type: "string", Description: "Company name to identify the application", Required: true},
				"status":  {Type: "string", Description: "New status", Required: true, Enum: []string{"applied", "interview", "offer", "rejected"}},
			},
			Fn: m.updateJob,
		},
		{
			Name:        "generate_cover_letter",
			Description: "Generate a tailored cover letter prompt for the agent. Returns formatted info for Claude to generate the letter.",
			Parameters: map[string]agent.ParameterDef{
				"company":         {Type: "string", Description: "Company name", Required: true},
				"title":           {Type: "string", Description: "Job title", Required: true},
				"job_description": {Type: "string", Description: "Full job description text", Required: true},
			},
			Fn: m.generateCoverLetter,
		},
	}
}

func (m *Module) ScheduledTasks() []ScheduledTask {
	return []ScheduledTask{
		{
			Name: "job_search_daily",
			Cron: "0 9 * * *",
			Task: m.dailyJobSearch,
		},
	}
}

// --- Tool implementations ---

func (m *Module) searchJobs(ctx context.Context, args map[string]any) (string, error) {
	keywordsStr, _ := args["keywords"].(string)
	location, _ := args["location"].(string)

	if keywordsStr == "" {
		return "", fmt.Errorf("keywords is required")
	}

	keywords := parseKeywords(keywordsStr)
	if location != "" {
		keywords = append(keywords, location)
	}

	posts, err := m.fetchHNWhoIsHiring(ctx, keywords)
	if err != nil {
		return "", err
	}

	if len(posts) == 0 {
		return fmt.Sprintf("No job postings found matching: %s", strings.Join(keywords, ", ")), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "Found %d matching job postings:\n\n", len(posts))
	for i, p := range posts {
		if i >= 20 {
			fmt.Fprintf(&sb, "\n... and %d more results\n", len(posts)-20)
			break
		}
		fmt.Fprintf(&sb, "%d. %s\n\n", i+1, p)
	}
	return sb.String(), nil
}

func (m *Module) addJob(_ context.Context, args map[string]any) (string, error) {
	company, _ := args["company"].(string)
	title, _ := args["title"].(string)
	rawURL, _ := args["url"].(string)
	status, _ := args["status"].(string)

	if company == "" || title == "" || rawURL == "" || status == "" {
		return "", fmt.Errorf("company, title, url, and status are all required")
	}

	now := time.Now().UTC().Format(time.RFC3339)
	app := Application{
		Company:   company,
		Title:     title,
		URL:       rawURL,
		Status:    status,
		AddedAt:   now,
		UpdatedAt: now,
	}

	apps := m.loadApplications()

	// Check for duplicate.
	for _, existing := range apps {
		if strings.EqualFold(existing.Company, company) && strings.EqualFold(existing.Title, title) {
			return "", fmt.Errorf("application for %s at %s already exists — use update_job to change status", title, company)
		}
	}

	apps = append(apps, app)
	m.saveApplications(apps)

	return fmt.Sprintf("Tracked: %s at %s [%s]", title, company, status), nil
}

func (m *Module) listJobs(_ context.Context, _ map[string]any) (string, error) {
	apps := m.loadApplications()
	if len(apps) == 0 {
		return "No tracked job applications.", nil
	}

	var sb strings.Builder
	sb.WriteString("Tracked Applications:\n\n")

	groups := map[string][]Application{}
	order := []string{"interview", "applied", "offer", "rejected"}
	for _, a := range apps {
		groups[a.Status] = append(groups[a.Status], a)
	}

	for _, status := range order {
		g := groups[status]
		if len(g) == 0 {
			continue
		}
		fmt.Fprintf(&sb, "[%s]\n", strings.ToUpper(status))
		for _, a := range g {
			fmt.Fprintf(&sb, "  - %s at %s\n", a.Title, a.Company)
			if a.URL != "" {
				fmt.Fprintf(&sb, "    %s\n", a.URL)
			}
			fmt.Fprintf(&sb, "    Added: %s | Updated: %s\n", a.AddedAt, a.UpdatedAt)
		}
		sb.WriteString("\n")
	}
	return sb.String(), nil
}

func (m *Module) updateJob(_ context.Context, args map[string]any) (string, error) {
	company, _ := args["company"].(string)
	status, _ := args["status"].(string)

	if company == "" || status == "" {
		return "", fmt.Errorf("company and status are required")
	}

	apps := m.loadApplications()
	found := false
	for i := range apps {
		if strings.EqualFold(apps[i].Company, company) {
			apps[i].Status = status
			apps[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			found = true
			break
		}
	}

	if !found {
		return "", fmt.Errorf("no application found for company %q", company)
	}

	m.saveApplications(apps)
	return fmt.Sprintf("Updated %s to status: %s", company, status), nil
}

func (m *Module) generateCoverLetter(_ context.Context, args map[string]any) (string, error) {
	company, _ := args["company"].(string)
	title, _ := args["title"].(string)
	jd, _ := args["job_description"].(string)

	if company == "" || title == "" || jd == "" {
		return "", fmt.Errorf("company, title, and job_description are required")
	}

	var sb strings.Builder
	sb.WriteString("=== Cover Letter Generation Request ===\n\n")
	fmt.Fprintf(&sb, "Company: %s\n", company)
	fmt.Fprintf(&sb, "Position: %s\n\n", title)
	sb.WriteString("Job Description:\n")
	sb.WriteString(jd)
	sb.WriteString("\n\n")
	sb.WriteString("Instructions for the agent:\n")
	sb.WriteString("Write a concise, tailored cover letter for this position. The letter should:\n")
	sb.WriteString("- Be professional but genuine (not generic/templated)\n")
	sb.WriteString("- Highlight relevant skills that match the job description\n")
	sb.WriteString("- Be no more than 3 short paragraphs\n")
	sb.WriteString("- Avoid cliches and buzzwords\n")
	return sb.String(), nil
}

// --- Scheduled task ---

func (m *Module) dailyJobSearch(ctx context.Context, a *agent.Agent) error {
	if len(m.keywords) == 0 {
		return nil
	}

	allKeywords := make([]string, len(m.keywords))
	copy(allKeywords, m.keywords)
	if m.location != "" {
		allKeywords = append(allKeywords, m.location)
	}

	posts, err := m.fetchHNWhoIsHiring(ctx, allKeywords)
	if err != nil {
		a.Notify(fmt.Sprintf("[jobs] Daily search failed: %s", err))
		return err
	}

	if len(posts) == 0 {
		return nil
	}

	cap := 10
	if len(posts) < cap {
		cap = len(posts)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "[jobs] Daily search found %d matching postings (showing top %d):\n\n", len(posts), cap)
	for i := 0; i < cap; i++ {
		fmt.Fprintf(&sb, "%d. %s\n\n", i+1, posts[i])
	}

	a.Notify(sb.String())
	return nil
}

// --- HN Who's Hiring scraper ---

type hnItem struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	Text  string `json:"text"`
	Kids  []int  `json:"kids"`
	Type  string `json:"type"`
}

func (m *Module) fetchHNWhoIsHiring(ctx context.Context, keywords []string) ([]string, error) {
	// Fetch the whoishiring user's submitted stories.
	userURL := fmt.Sprintf("%s/user/%s.json", hnAPIBase, hnUser)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, userURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching HN user: %w", err)
	}
	defer resp.Body.Close()

	var user struct {
		Submitted []int `json:"submitted"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&user); err != nil {
		return nil, fmt.Errorf("parsing HN user: %w", err)
	}

	// Find the most recent "Who is hiring?" story.
	var hiringStory *hnItem
	limit := 10
	if len(user.Submitted) < limit {
		limit = len(user.Submitted)
	}

	for _, id := range user.Submitted[:limit] {
		item, err := m.fetchHNItem(ctx, id)
		if err != nil {
			continue
		}
		if item.Type == "story" && strings.Contains(strings.ToLower(item.Title), "who is hiring") {
			hiringStory = item
			break
		}
	}

	if hiringStory == nil {
		return nil, fmt.Errorf("could not find a recent 'Who is hiring?' thread")
	}

	// Fetch top-level comments and filter by keywords.
	commentLimit := 100
	if len(hiringStory.Kids) < commentLimit {
		commentLimit = len(hiringStory.Kids)
	}

	lowerKeywords := make([]string, len(keywords))
	for i, kw := range keywords {
		lowerKeywords[i] = strings.ToLower(kw)
	}

	var matches []string
	for _, kidID := range hiringStory.Kids[:commentLimit] {
		item, err := m.fetchHNItem(ctx, kidID)
		if err != nil || item.Text == "" {
			continue
		}

		text := stripHTMLTags(item.Text)
		lower := strings.ToLower(text)

		for _, kw := range lowerKeywords {
			if strings.Contains(lower, kw) {
				display := text
				if len(display) > 500 {
					display = display[:500] + "..."
				}
				matches = append(matches, display)
				break
			}
		}
	}

	return matches, nil
}

func (m *Module) fetchHNItem(ctx context.Context, id int) (*hnItem, error) {
	itemURL := fmt.Sprintf("%s/item/%d.json", hnAPIBase, id)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, itemURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if err != nil {
		return nil, err
	}

	var item hnItem
	if err := json.Unmarshal(body, &item); err != nil {
		return nil, err
	}
	return &item, nil
}

// --- Persistence helpers ---

func (m *Module) loadApplications() []Application {
	raw, err := m.mem.GetModuleState(moduleName, appsKey)
	if err != nil || raw == "" {
		return nil
	}
	var apps []Application
	if err := json.Unmarshal([]byte(raw), &apps); err != nil {
		return nil
	}
	return apps
}

func (m *Module) saveApplications(apps []Application) {
	data, err := json.Marshal(apps)
	if err != nil {
		return
	}
	_ = m.mem.SetModuleState(moduleName, appsKey, string(data))
}

// --- Helpers ---

func parseKeywords(s string) []string {
	parts := strings.Split(s, ",")
	var result []string
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}

func stripHTMLTags(s string) string {
	s = strings.ReplaceAll(s, "<p>", "\n")
	s = strings.ReplaceAll(s, "<br>", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "<br />", "\n")
	s = strings.ReplaceAll(s, "&#x27;", "'")
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "&quot;", `"`)
	s = strings.ReplaceAll(s, "&#x2F;", "/")

	var out strings.Builder
	inTag := false
	for _, r := range s {
		if r == '<' {
			inTag = true
			continue
		}
		if r == '>' {
			inTag = false
			continue
		}
		if !inTag {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// ScheduledTask matches the interface expected by the module system.
type ScheduledTask struct {
	Name string
	Cron string
	Task func(ctx context.Context, a *agent.Agent) error
}
