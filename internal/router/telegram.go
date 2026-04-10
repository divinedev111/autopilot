package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/divinedev111/autopilot/internal/agent"
)

const telegramAPI = "https://api.telegram.org/bot"

// TelegramBot handles bidirectional messaging with Telegram. It long-polls
// for incoming messages and responds by running them through the agent.
type TelegramBot struct {
	token  string
	chatID string
	agent  *agent.Agent
	client http.Client
	offset int64 // tracks last processed update ID
}

// Start begins long-polling for Telegram updates. Each incoming message
// from the authorized chat is routed through the agent, and the response
// is sent back. Blocks until ctx is cancelled.
func (t *TelegramBot) Start(ctx context.Context) error {
	if t.client.Timeout == 0 {
		t.client.Timeout = 35 * time.Second
	}

	log.Printf("[telegram] starting long-poll loop for chat %s", t.chatID)

	for {
		select {
		case <-ctx.Done():
			log.Printf("[telegram] shutting down")
			return ctx.Err()
		default:
		}

		updates, err := t.getUpdates(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("[telegram] poll error: %v", err)
			time.Sleep(5 * time.Second)
			continue
		}

		for _, update := range updates {
			t.offset = update.UpdateID + 1
			t.handleUpdate(ctx, update)
		}
	}
}

// Send posts a message to the configured Telegram chat.
func (t *TelegramBot) Send(message string) error {
	if t.token == "" || t.chatID == "" {
		return fmt.Errorf("telegram: bot token or chat ID not set")
	}

	// Telegram message limit is 4096 characters.
	if len(message) > 4096 {
		message = message[:4093] + "..."
	}

	endpoint := fmt.Sprintf("%s%s/sendMessage", telegramAPI, t.token)

	params := url.Values{}
	params.Set("chat_id", t.chatID)
	params.Set("text", message)
	params.Set("parse_mode", "Markdown")

	resp, err := t.client.PostForm(endpoint, params)
	if err != nil {
		return fmt.Errorf("telegram: send message: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("telegram: send returned %d: %s", resp.StatusCode, string(body))
	}

	return nil
}

// telegramUpdate is the subset of Telegram's Update object we care about.
type telegramUpdate struct {
	UpdateID int64           `json:"update_id"`
	Message  *telegramMsg    `json:"message"`
}

type telegramMsg struct {
	MessageID int64          `json:"message_id"`
	Chat      telegramChat   `json:"chat"`
	Text      string         `json:"text"`
}

type telegramChat struct {
	ID int64 `json:"id"`
}

type telegramResponse struct {
	OK     bool              `json:"ok"`
	Result []telegramUpdate  `json:"result"`
}

// getUpdates long-polls the Telegram API for new messages.
func (t *TelegramBot) getUpdates(ctx context.Context) ([]telegramUpdate, error) {
	endpoint := fmt.Sprintf("%s%s/getUpdates?offset=%d&timeout=30", telegramAPI, t.token, t.offset)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get updates: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}

	var result telegramResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	if !result.OK {
		return nil, fmt.Errorf("telegram API returned ok=false: %s", string(body))
	}

	return result.Result, nil
}

// handleUpdate processes a single Telegram update. Only messages from the
// authorized chatID are processed — everything else is silently dropped.
func (t *TelegramBot) handleUpdate(ctx context.Context, update telegramUpdate) {
	if update.Message == nil || update.Message.Text == "" {
		return
	}

	// Only respond to the authorized chat.
	chatID := strconv.FormatInt(update.Message.Chat.ID, 10)
	if chatID != t.chatID {
		log.Printf("[telegram] ignoring message from unauthorized chat %s", chatID)
		return
	}

	log.Printf("[telegram] message from %s: %s", chatID, update.Message.Text)

	response, err := t.agent.Run(ctx, update.Message.Text)
	if err != nil {
		log.Printf("[telegram] agent error: %v", err)
		response = fmt.Sprintf("Error: %v", err)
	}

	if err := t.Send(response); err != nil {
		log.Printf("[telegram] failed to send response: %v", err)
	}
}
