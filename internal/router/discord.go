package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// DiscordSender posts messages to a Discord channel via webhook.
// Outbound only — no listening for incoming messages in v1.
type DiscordSender struct {
	webhookURL string
	client     http.Client
}

// Send posts a message to the configured Discord webhook. Messages longer
// than Discord's 2000 character limit are truncated.
func (d *DiscordSender) Send(message string) error {
	if d.webhookURL == "" {
		return fmt.Errorf("discord: webhook URL not set")
	}

	// Discord message limit.
	if len(message) > 2000 {
		message = message[:1997] + "..."
	}

	payload, err := json.Marshal(map[string]string{
		"content": message,
	})
	if err != nil {
		return fmt.Errorf("discord: marshal payload: %w", err)
	}

	if d.client.Timeout == 0 {
		d.client.Timeout = 10 * time.Second
	}

	resp, err := d.client.Post(d.webhookURL, "application/json", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("discord: post webhook: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("discord: webhook returned %d: %s", resp.StatusCode, string(body))
	}

	return nil
}
