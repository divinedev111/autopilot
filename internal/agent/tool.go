// Package agent implements the core AI agent loop that powers autopilot.
// This file defines the Tool type and conversion to the Claude API format.
package agent

import "context"

// Tool is a callable function the agent can invoke during a conversation.
// Modules register tools to give the agent capabilities like sending email,
// checking calendars, or searching the web.
type Tool struct {
	Name        string
	Description string
	Parameters  map[string]ParameterDef
	Fn          func(ctx context.Context, args map[string]any) (string, error)
}

// ParameterDef describes a single parameter for a tool.
type ParameterDef struct {
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Required    bool     `json:"-"`
	Enum        []string `json:"enum,omitempty"`
}

// ToAPI converts the tool to the JSON structure Claude's API expects.
// Returns a map suitable for marshaling into the "tools" array of an
// API request.
func (t Tool) ToAPI() map[string]any {
	properties := make(map[string]any, len(t.Parameters))
	var required []string

	for name, p := range t.Parameters {
		prop := map[string]any{
			"type":        p.Type,
			"description": p.Description,
		}
		if len(p.Enum) > 0 {
			prop["enum"] = p.Enum
		}
		properties[name] = prop

		if p.Required {
			required = append(required, name)
		}
	}

	schema := map[string]any{
		"type":       "object",
		"properties": properties,
	}
	if len(required) > 0 {
		schema["required"] = required
	}

	return map[string]any{
		"name":         t.Name,
		"description":  t.Description,
		"input_schema": schema,
	}
}
