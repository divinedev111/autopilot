// Package router handles message routing between the user and the agent
// through different channels — Discord webhooks for outbound alerts and
// Telegram bot API for bidirectional messaging.
package router

import (
	"context"
	"fmt"
	"log"

	"github.com/divinedev111/autopilot/internal/agent"
	"github.com/divinedev111/autopilot/internal/config"
)

// Router connects the agent to external messaging channels.
type Router struct {
	agent    *agent.Agent
	discord  *DiscordSender
	telegram *TelegramBot
}

// New creates a Router wired to the agent and configured channels.
func New(ag *agent.Agent, cfg *config.Config) *Router {
	r := &Router{agent: ag}

	if cfg.Discord.Enabled && cfg.Discord.WebhookURL != "" {
		r.discord = &DiscordSender{webhookURL: cfg.Discord.WebhookURL}
		log.Printf("[router] discord enabled")
	}

	if cfg.Telegram.Enabled && cfg.Telegram.BotToken != "" {
		r.telegram = &TelegramBot{
			token:  cfg.Telegram.BotToken,
			chatID: cfg.Telegram.ChatID,
			agent:  ag,
		}
		log.Printf("[router] telegram enabled")
	}

	return r
}

// SendAlert sends a message to the specified channel. Supported channels:
// "discord", "telegram", "all". Falls back to logging if the channel is
// not configured.
func (r *Router) SendAlert(channel, message string) error {
	switch channel {
	case "discord":
		if r.discord == nil {
			return fmt.Errorf("router: discord not configured")
		}
		return r.discord.Send(message)

	case "telegram":
		if r.telegram == nil {
			return fmt.Errorf("router: telegram not configured")
		}
		return r.telegram.Send(message)

	case "all":
		var errs []error
		if r.discord != nil {
			if err := r.discord.Send(message); err != nil {
				errs = append(errs, fmt.Errorf("discord: %w", err))
			}
		}
		if r.telegram != nil {
			if err := r.telegram.Send(message); err != nil {
				errs = append(errs, fmt.Errorf("telegram: %w", err))
			}
		}
		if len(errs) > 0 {
			return fmt.Errorf("router: partial failure: %v", errs)
		}
		return nil

	default:
		return fmt.Errorf("router: unknown channel %q", channel)
	}
}

// StartTelegram begins listening for incoming Telegram messages and
// routing them through the agent. Blocks until ctx is cancelled.
func (r *Router) StartTelegram(ctx context.Context) error {
	if r.telegram == nil {
		return fmt.Errorf("router: telegram not configured")
	}
	return r.telegram.Start(ctx)
}
