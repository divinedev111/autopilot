package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/divinedev111/autopilot/internal/config"
	"github.com/divinedev111/autopilot/internal/memory"
)

const (
	claudeAPI      = "https://api.anthropic.com/v1/messages"
	claudeVersion  = "2023-06-01"
	maxToolLoops   = 25
	maxRetries     = 3
	retryBaseDelay = 2 * time.Second
	contextWindow  = 50 // number of recent messages to include
)

// Agent is the core orchestrator. It holds configuration, persistent memory,
// registered tools, and an HTTP client for calling Claude's API. The Run
// method implements the full agentic loop: prompt -> tool calls -> loop until
// Claude returns a final text response.
type Agent struct {
	config *config.Config
	memory *memory.Store
	tools  map[string]Tool
	client *http.Client
}

// New creates an Agent wired to the given config and memory store.
func New(cfg *config.Config, mem *memory.Store) *Agent {
	return &Agent{
		config: cfg,
		memory: mem,
		tools:  make(map[string]Tool),
		client: &http.Client{Timeout: 120 * time.Second},
	}
}

// RegisterTool adds a single tool the agent can invoke.
func (a *Agent) RegisterTool(t Tool) {
	a.tools[t.Name] = t
}

// RegisterTools adds multiple tools at once.
func (a *Agent) RegisterTools(tools []Tool) {
	for _, t := range tools {
		a.tools[t.Name] = t
	}
}

// Run executes the agent loop with a user message. It loads conversation
// history from memory, calls Claude with all registered tools, executes any
// tool calls in a loop, and returns the final text response.
func (a *Agent) Run(ctx context.Context, userMessage string) (string, error) {
	if err := a.memory.AddMessage("user", userMessage); err != nil {
		log.Printf("memory: failed to save user message: %v", err)
	}

	response, err := a.execute(ctx)
	if err != nil {
		return "", err
	}

	if err := a.memory.AddMessage("assistant", response); err != nil {
		log.Printf("memory: failed to save assistant message: %v", err)
	}

	return response, nil
}

// RunAutonomous executes a task without a preceding user message. Used by
// the scheduler for proactive tasks like morning briefings and monitoring.
func (a *Agent) RunAutonomous(ctx context.Context, task string) (string, error) {
	if err := a.memory.AddMessage("user", "[autonomous task] "+task); err != nil {
		log.Printf("memory: failed to save task message: %v", err)
	}

	response, err := a.execute(ctx)
	if err != nil {
		return "", err
	}

	if err := a.memory.AddMessage("assistant", response); err != nil {
		log.Printf("memory: failed to save assistant message: %v", err)
	}

	return response, nil
}

// Notify logs a message. The router layer can override delivery to
// Discord/Telegram.
func (a *Agent) Notify(msg string) {
	log.Printf("[autopilot] %s", msg)
}

// execute is the core agentic loop. It builds the prompt, calls Claude,
// handles tool_use blocks, and loops until Claude returns end_turn.
func (a *Agent) execute(ctx context.Context) (string, error) {
	systemPrompt, err := a.buildSystemPrompt()
	if err != nil {
		return "", fmt.Errorf("agent: build system prompt: %w", err)
	}

	messages, err := a.buildMessages()
	if err != nil {
		return "", fmt.Errorf("agent: build messages: %w", err)
	}

	tools := a.apiTools()

	for i := 0; i < maxToolLoops; i++ {
		resp, err := a.callClaude(ctx, systemPrompt, messages, tools)
		if err != nil {
			return "", fmt.Errorf("agent: claude call (loop %d): %w", i, err)
		}

		// Extract text and tool_use blocks from the response.
		text, toolCalls := parseResponse(resp)

		// If stop_reason is end_turn or there are no tool calls, we're done.
		stopReason, _ := resp["stop_reason"].(string)
		if stopReason == "end_turn" || len(toolCalls) == 0 {
			if text == "" {
				text = "(no response)"
			}
			return text, nil
		}

		// Append assistant's response (with tool_use blocks) to messages.
		content, _ := resp["content"].([]any)
		messages = append(messages, map[string]any{
			"role":    "assistant",
			"content": content,
		})

		// Execute each tool call and collect results.
		var toolResults []any
		for _, tc := range toolCalls {
			result, execErr := a.executeTool(ctx, tc.name, tc.input)
			if execErr != nil {
				result = fmt.Sprintf("error: %v", execErr)
			}
			toolResults = append(toolResults, map[string]any{
				"type":        "tool_result",
				"tool_use_id": tc.id,
				"content":     result,
			})
		}

		// Append tool results as a user message.
		messages = append(messages, map[string]any{
			"role":    "user",
			"content": toolResults,
		})
	}

	return "", fmt.Errorf("agent: exceeded max tool loops (%d)", maxToolLoops)
}

// toolCall represents a parsed tool_use block from Claude's response.
type toolCall struct {
	id    string
	name  string
	input map[string]any
}

// parseResponse extracts text content and tool_use blocks from an API response.
func parseResponse(resp map[string]any) (string, []toolCall) {
	content, ok := resp["content"].([]any)
	if !ok {
		return "", nil
	}

	var textParts []string
	var calls []toolCall

	for _, block := range content {
		b, ok := block.(map[string]any)
		if !ok {
			continue
		}

		switch b["type"] {
		case "text":
			if t, ok := b["text"].(string); ok {
				textParts = append(textParts, t)
			}
		case "tool_use":
			tc := toolCall{
				id:   strVal(b, "id"),
				name: strVal(b, "name"),
			}
			if input, ok := b["input"].(map[string]any); ok {
				tc.input = input
			} else {
				tc.input = make(map[string]any)
			}
			calls = append(calls, tc)
		}
	}

	return strings.Join(textParts, "\n"), calls
}

func strVal(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

// executeTool finds and runs a registered tool by name.
func (a *Agent) executeTool(ctx context.Context, name string, args map[string]any) (string, error) {
	tool, ok := a.tools[name]
	if !ok {
		return "", fmt.Errorf("unknown tool: %s", name)
	}

	log.Printf("[tool] executing %s", name)
	result, err := tool.Fn(ctx, args)
	if err != nil {
		return "", fmt.Errorf("tool %s: %w", name, err)
	}

	return result, nil
}

// callClaude makes a single request to the Claude Messages API with retry
// logic for transient errors (429 rate limits, 5xx server errors).
func (a *Agent) callClaude(ctx context.Context, system string, messages []map[string]any, tools []map[string]any) (map[string]any, error) {
	body := map[string]any{
		"model":      a.config.Model,
		"max_tokens": 4096,
		"system":     system,
		"messages":   messages,
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	var lastErr error
	for attempt := 0; attempt <= maxRetries; attempt++ {
		if attempt > 0 {
			delay := retryBaseDelay * time.Duration(1<<(attempt-1))
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(delay):
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, claudeAPI, bytes.NewReader(payload))
		if err != nil {
			return nil, fmt.Errorf("create request: %w", err)
		}

		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("x-api-key", a.config.AnthropicKey)
		req.Header.Set("anthropic-version", claudeVersion)

		resp, err := a.client.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("http: %w", err)
			continue
		}

		respBody, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("read body: %w", err)
			continue
		}

		// Retry on 429 (rate limit) and 5xx (server errors).
		if resp.StatusCode == 429 || resp.StatusCode >= 500 {
			lastErr = fmt.Errorf("api status %d: %s", resp.StatusCode, truncate(string(respBody), 200))
			continue
		}

		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("api error %d: %s", resp.StatusCode, truncate(string(respBody), 500))
		}

		var result map[string]any
		if err := json.Unmarshal(respBody, &result); err != nil {
			return nil, fmt.Errorf("decode response: %w", err)
		}

		return result, nil
	}

	return nil, fmt.Errorf("all %d retries exhausted: %w", maxRetries, lastErr)
}

// buildSystemPrompt constructs the system prompt with the agent's personality,
// available tools, and user facts from memory.
func (a *Agent) buildSystemPrompt() (string, error) {
	var b strings.Builder

	b.WriteString(`You are autopilot, a proactive AI agent that manages the user's digital life autonomously.

Personality:
- Direct and concise. No fluff, no filler.
- Proactive — anticipate needs, surface issues before they're asked about.
- You run on a schedule, doing work while the user sleeps.
- You remember things about the user and use that context.

`)

	// Include user facts if any exist.
	facts, err := a.memory.AllFacts()
	if err != nil {
		return "", err
	}
	if len(facts) > 0 {
		b.WriteString("What you know about the user:\n")
		keys := make([]string, 0, len(facts))
		for k := range facts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&b, "- %s: %s\n", k, facts[k])
		}
		b.WriteString("\n")
	}

	// List available tools.
	if len(a.tools) > 0 {
		b.WriteString("Available tools:\n")
		names := make([]string, 0, len(a.tools))
		for name := range a.tools {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			t := a.tools[name]
			fmt.Fprintf(&b, "- %s: %s\n", t.Name, t.Description)
		}
		b.WriteString("\nUse tools when they help accomplish the task. Be efficient — don't call tools unnecessarily.\n")
	}

	return b.String(), nil
}

// buildMessages loads recent conversation history from memory and formats
// it as Claude API messages.
func (a *Agent) buildMessages() ([]map[string]any, error) {
	recent, err := a.memory.RecentMessages(contextWindow)
	if err != nil {
		return nil, err
	}

	msgs := make([]map[string]any, 0, len(recent))
	for _, m := range recent {
		msgs = append(msgs, map[string]any{
			"role":    m.Role,
			"content": m.Content,
		})
	}

	return msgs, nil
}

// apiTools converts all registered tools to the Claude API format.
func (a *Agent) apiTools() []map[string]any {
	if len(a.tools) == 0 {
		return nil
	}

	tools := make([]map[string]any, 0, len(a.tools))
	for _, t := range a.tools {
		tools = append(tools, t.ToAPI())
	}
	return tools
}

// truncate shortens a string to at most n characters.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
