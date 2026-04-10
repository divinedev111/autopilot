package research

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/divinedev111/autopilot/internal/agent"
	"github.com/divinedev111/autopilot/internal/config"
	"github.com/divinedev111/autopilot/internal/memory"
)

var (
	stripTagsRe   = regexp.MustCompile(`<[^>]*>`)
	collapseWsRe  = regexp.MustCompile(`\s{2,}`)
	resultBlockRe = regexp.MustCompile(`(?s)<a[^>]+class="result__a"[^>]*href="([^"]*)"[^>]*>(.*?)</a>`)
	snippetRe     = regexp.MustCompile(`(?s)<a[^>]+class="result__snippet"[^>]*>(.*?)</a>`)
)

const (
	userAgent     = "Mozilla/5.0 (compatible; AutopilotBot/1.0)"
	maxBodyLen    = 50_000
	ddgURL        = "https://html.duckduckgo.com/html/"
)

// New creates and initialises a research module, registering its tools with the agent.
func New(cfg *config.Config, mem *memory.Store, ag *agent.Agent) *Module {
	m := &Module{
		mem:    mem,
		client: &http.Client{Timeout: 30 * time.Second},
	}
	ag.RegisterTools(m.Tools())
	return m
}

// Module implements the research module for web search and page fetching.
type Module struct {
	mem    *memory.Store
	client *http.Client
}

func (m *Module) Name() string        { return "research" }
func (m *Module) Description() string { return "Web research: search, fetch pages, and synthesise findings" }

func (m *Module) Init(cfg map[string]any, mem *memory.Store) error {
	m.mem = mem
	m.client = &http.Client{Timeout: 30 * time.Second}
	return nil
}

// ScheduledTasks returns nothing — research is on-demand.
func (m *Module) ScheduledTasks() []ScheduledTask { return nil }

func (m *Module) Tools() []agent.Tool {
	return []agent.Tool{
		{
			Name:        "web_search",
			Description: "Search the web via DuckDuckGo. Returns up to 10 results with title, URL, and snippet.",
			Parameters: map[string]agent.ParameterDef{
				"query": {Type: "string", Description: "Search query", Required: true},
			},
			Fn: m.webSearch,
		},
		{
			Name:        "fetch_page",
			Description: "Fetch a URL and return the text content with HTML tags stripped. Truncated to 50K chars.",
			Parameters: map[string]agent.ParameterDef{
				"url": {Type: "string", Description: "URL to fetch", Required: true},
			},
			Fn: m.fetchPage,
		},
		{
			Name:        "summarize_findings",
			Description: "Format accumulated research notes into a structured synthesis for the agent to work with.",
			Parameters: map[string]agent.ParameterDef{
				"topic": {Type: "string", Description: "Research topic", Required: true},
				"notes": {Type: "string", Description: "Accumulated research notes and raw data", Required: true},
			},
			Fn: m.summarizeFindings,
		},
	}
}

func (m *Module) webSearch(ctx context.Context, args map[string]any) (string, error) {
	query, _ := args["query"].(string)
	if query == "" {
		return "", fmt.Errorf("query is required")
	}

	form := url.Values{"q": {query}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ddgURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := m.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("search request failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("reading response: %w", err)
	}
	html := string(body)

	return parseSearchResults(html), nil
}

// parseSearchResults extracts titles, URLs, and snippets from DuckDuckGo HTML.
func parseSearchResults(html string) string {
	links := resultBlockRe.FindAllStringSubmatch(html, 10)
	snippets := snippetRe.FindAllStringSubmatch(html, 10)

	if len(links) == 0 {
		// Fallback: try a broader pattern for result links.
		altLinkRe := regexp.MustCompile(`(?s)<a[^>]+class="[^"]*result[^"]*"[^>]*href="([^"]*)"[^>]*>(.*?)</a>`)
		links = altLinkRe.FindAllStringSubmatch(html, 10)
	}

	if len(links) == 0 {
		return "No results found."
	}

	var sb strings.Builder
	for i, link := range links {
		rawURL := link[1]
		title := stripTags(link[2])

		// DuckDuckGo wraps URLs in a redirect; try to extract the actual URL.
		parsedURL := extractDDGRedirect(rawURL)

		snippet := ""
		if i < len(snippets) {
			snippet = stripTags(snippets[i][1])
		}

		fmt.Fprintf(&sb, "%d. %s\n   %s\n", i+1, title, parsedURL)
		if snippet != "" {
			fmt.Fprintf(&sb, "   %s\n", snippet)
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// extractDDGRedirect pulls the real URL out of DuckDuckGo's redirect wrapper.
func extractDDGRedirect(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	if uddg := parsed.Query().Get("uddg"); uddg != "" {
		return uddg
	}
	return raw
}

func (m *Module) fetchPage(ctx context.Context, args map[string]any) (string, error) {
	rawURL, _ := args["url"].(string)
	if rawURL == "" {
		return "", fmt.Errorf("url is required")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := m.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch failed: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024)) // 2MB cap on raw download
	if err != nil {
		return "", fmt.Errorf("reading body: %w", err)
	}

	text := stripTags(string(body))
	text = collapseWsRe.ReplaceAllString(text, " ")
	text = strings.TrimSpace(text)

	if len(text) > maxBodyLen {
		text = text[:maxBodyLen] + "\n\n[truncated at 50,000 characters]"
	}

	return text, nil
}

func (m *Module) summarizeFindings(_ context.Context, args map[string]any) (string, error) {
	topic, _ := args["topic"].(string)
	notes, _ := args["notes"].(string)
	if topic == "" || notes == "" {
		return "", fmt.Errorf("both topic and notes are required")
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "=== Research Synthesis: %s ===\n\n", topic)
	fmt.Fprintf(&sb, "Raw notes and findings:\n%s\n\n", notes)
	sb.WriteString("Please synthesize the above into a coherent summary covering:\n")
	sb.WriteString("- Key findings and facts\n")
	sb.WriteString("- Areas of agreement/disagreement across sources\n")
	sb.WriteString("- Gaps or questions that remain\n")
	sb.WriteString("- Recommended next steps\n")
	return sb.String(), nil
}

func stripTags(s string) string {
	s = strings.ReplaceAll(s, "<br>", "\n")
	s = strings.ReplaceAll(s, "<br/>", "\n")
	s = strings.ReplaceAll(s, "<br />", "\n")
	s = stripTagsRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "&quot;", `"`)
	s = strings.ReplaceAll(s, "&#39;", "'")
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	return s
}

// ScheduledTask matches the interface expected by the module system.
type ScheduledTask struct {
	Name string
	Cron string
	Task func(ctx context.Context, a *agent.Agent) error
}
