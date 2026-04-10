// Package finance provides portfolio monitoring, stock quotes, price alerts,
// and market briefings. Uses Yahoo Finance for real-time market data.
package finance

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
	userAgent      = "Mozilla/5.0 (compatible; AutopilotBot/1.0)"
	yahooQuoteURL  = "https://query1.finance.yahoo.com/v7/finance/quote"
	moduleName     = "finance"
	alertsStateKey = "alerts"
)

// Holding represents a single position in the user's portfolio.
type Holding struct {
	Symbol string  `json:"symbol"`
	Shares float64 `json:"shares"`
}

// PriceAlert fires when a ticker crosses a threshold.
type PriceAlert struct {
	Symbol    string  `json:"symbol"`
	Above     float64 `json:"above,omitempty"`
	Below     float64 `json:"below,omitempty"`
	Triggered bool    `json:"triggered,omitempty"`
}

// New creates and initialises a finance module, registering its tools with the agent.
func New(cfg *config.Config, mem *memory.Store, ag *agent.Agent) *Module {
	m := &Module{
		mem:    mem,
		client: &http.Client{Timeout: 15 * time.Second},
	}

	// Parse portfolio from config.
	if modCfg := cfg.ModuleConfig("finance"); modCfg != nil {
		if raw, ok := modCfg["portfolio"]; ok {
			if items, ok := raw.([]any); ok {
				for _, item := range items {
					entry, ok := item.(map[string]any)
					if !ok {
						continue
					}
					sym, _ := entry["symbol"].(string)
					shares := toFloat(entry["shares"])
					if sym != "" && shares > 0 {
						m.portfolio = append(m.portfolio, Holding{Symbol: sym, Shares: shares})
					}
				}
			}
		}
	}

	ag.RegisterTools(m.Tools())
	return m
}

// Module implements the finance module.
type Module struct {
	mem       *memory.Store
	client    *http.Client
	portfolio []Holding
}

func (m *Module) Name() string        { return "finance" }
func (m *Module) Description() string { return "Portfolio monitoring, stock quotes, and market briefings" }

func (m *Module) Init(cfg map[string]any, mem *memory.Store) error {
	m.mem = mem
	m.client = &http.Client{Timeout: 15 * time.Second}

	if raw, ok := cfg["portfolio"]; ok {
		if items, ok := raw.([]any); ok {
			for _, item := range items {
				entry, ok := item.(map[string]any)
				if !ok {
					continue
				}
				sym, _ := entry["symbol"].(string)
				shares := toFloat(entry["shares"])
				if sym != "" && shares > 0 {
					m.portfolio = append(m.portfolio, Holding{Symbol: sym, Shares: shares})
				}
			}
		}
	}

	// Initialise alerts state if absent.
	raw, _ := m.mem.GetModuleState(moduleName, alertsStateKey)
	if raw == "" {
		data, _ := json.Marshal([]PriceAlert{})
		_ = m.mem.SetModuleState(moduleName, alertsStateKey, string(data))
	}

	return nil
}

func (m *Module) Tools() []agent.Tool {
	return []agent.Tool{
		{
			Name:        "get_stock_quote",
			Description: "Get the current price and key stats for a stock ticker.",
			Parameters: map[string]agent.ParameterDef{
				"symbol": {Type: "string", Description: "Ticker symbol, e.g. AAPL", Required: true},
			},
			Fn: m.getStockQuote,
		},
		{
			Name:        "get_portfolio",
			Description: "Return the user's portfolio with current values for each holding.",
			Parameters:  map[string]agent.ParameterDef{},
			Fn:          m.getPortfolio,
		},
		{
			Name:        "get_market_summary",
			Description: "Get current prices for S&P 500, NASDAQ, DOW, BTC, and ETH.",
			Parameters:  map[string]agent.ParameterDef{},
			Fn:          m.getMarketSummary,
		},
		{
			Name:        "set_price_alert",
			Description: "Set an alert for when a ticker crosses a price threshold.",
			Parameters: map[string]agent.ParameterDef{
				"symbol": {Type: "string", Description: "Ticker symbol", Required: true},
				"above":  {Type: "number", Description: "Alert when price is at or above this value", Required: false},
				"below":  {Type: "number", Description: "Alert when price is at or below this value", Required: false},
			},
			Fn: m.setPriceAlert,
		},
	}
}

func (m *Module) ScheduledTasks() []ScheduledTask {
	return []ScheduledTask{
		{
			Name: "morning_market_briefing",
			Cron: "0 8 * * *",
			Task: m.morningBriefing,
		},
	}
}

// --- Tool implementations ---

func (m *Module) getStockQuote(ctx context.Context, args map[string]any) (string, error) {
	symbol, _ := args["symbol"].(string)
	if symbol == "" {
		return "", fmt.Errorf("symbol is required")
	}
	symbol = strings.ToUpper(symbol)

	quotes, err := m.fetchQuotes(ctx, []string{symbol})
	if err != nil {
		return "", err
	}
	if len(quotes) == 0 {
		return fmt.Sprintf("No data found for %s.", symbol), nil
	}

	q := quotes[0]
	return formatQuote(q), nil
}

func (m *Module) getPortfolio(ctx context.Context, _ map[string]any) (string, error) {
	if len(m.portfolio) == 0 {
		return "No portfolio configured. Add holdings in config.yaml under modules.finance.portfolio.", nil
	}

	symbols := make([]string, len(m.portfolio))
	for i, h := range m.portfolio {
		symbols[i] = h.Symbol
	}

	quotes, err := m.fetchQuotes(ctx, symbols)
	if err != nil {
		return "", err
	}

	priceMap := make(map[string]yahooResult)
	for _, q := range quotes {
		priceMap[strings.ToUpper(q.Symbol)] = q
	}

	var sb strings.Builder
	sb.WriteString("Portfolio:\n\n")
	totalValue := 0.0

	for _, h := range m.portfolio {
		q, ok := priceMap[strings.ToUpper(h.Symbol)]
		if !ok {
			fmt.Fprintf(&sb, "  %s: %g shares — price unavailable\n", h.Symbol, h.Shares)
			continue
		}
		value := h.Shares * q.RegularMarketPrice
		totalValue += value
		changePct := q.RegularMarketChangePercent

		fmt.Fprintf(&sb, "  %s: %g shares x $%.2f = $%.2f (%+.2f%%)\n",
			h.Symbol, h.Shares, q.RegularMarketPrice, value, changePct)
	}

	fmt.Fprintf(&sb, "\nTotal portfolio value: $%.2f\n", totalValue)
	return sb.String(), nil
}

func (m *Module) getMarketSummary(ctx context.Context, _ map[string]any) (string, error) {
	indices := []string{"^GSPC", "^IXIC", "^DJI", "BTC-USD", "ETH-USD"}
	labels := map[string]string{
		"^GSPC":   "S&P 500",
		"^IXIC":   "NASDAQ",
		"^DJI":    "DOW",
		"BTC-USD": "BTC",
		"ETH-USD": "ETH",
	}

	quotes, err := m.fetchQuotes(ctx, indices)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.WriteString("Market Summary:\n\n")
	for _, q := range quotes {
		label := labels[q.Symbol]
		if label == "" {
			label = q.ShortName
		}
		if label == "" {
			label = q.Symbol
		}
		fmt.Fprintf(&sb, "  %s: $%.2f (%+.2f%%)\n",
			label, q.RegularMarketPrice, q.RegularMarketChangePercent)
	}
	return sb.String(), nil
}

func (m *Module) setPriceAlert(_ context.Context, args map[string]any) (string, error) {
	symbol, _ := args["symbol"].(string)
	if symbol == "" {
		return "", fmt.Errorf("symbol is required")
	}
	symbol = strings.ToUpper(symbol)

	above := toFloat(args["above"])
	below := toFloat(args["below"])

	if above == 0 && below == 0 {
		return "", fmt.Errorf("at least one of above or below must be set")
	}

	alert := PriceAlert{Symbol: symbol, Above: above, Below: below}

	alerts := m.loadAlerts()
	alerts = append(alerts, alert)
	m.saveAlerts(alerts)

	parts := []string{fmt.Sprintf("Alert set for %s:", symbol)}
	if above > 0 {
		parts = append(parts, fmt.Sprintf("above $%.2f", above))
	}
	if below > 0 {
		parts = append(parts, fmt.Sprintf("below $%.2f", below))
	}
	return strings.Join(parts, " "), nil
}

// --- Scheduled task ---

func (m *Module) morningBriefing(ctx context.Context, a *agent.Agent) error {
	var sb strings.Builder
	sb.WriteString("=== Morning Market Briefing ===\n\n")

	portfolio, err := m.getPortfolio(ctx, nil)
	if err != nil {
		portfolio = "Could not fetch portfolio: " + err.Error()
	}
	sb.WriteString(portfolio)
	sb.WriteString("\n")

	market, err := m.getMarketSummary(ctx, nil)
	if err != nil {
		market = "Could not fetch market summary: " + err.Error()
	}
	sb.WriteString(market)
	sb.WriteString("\n")

	alertReport := m.checkAlerts(ctx)
	if alertReport != "" {
		sb.WriteString("Triggered Alerts:\n")
		sb.WriteString(alertReport)
		sb.WriteString("\n")
	}

	a.Notify(sb.String())
	return nil
}

func (m *Module) checkAlerts(ctx context.Context) string {
	alerts := m.loadAlerts()
	if len(alerts) == 0 {
		return ""
	}

	symbolSet := make(map[string]struct{})
	for _, al := range alerts {
		if !al.Triggered {
			symbolSet[al.Symbol] = struct{}{}
		}
	}
	symbols := make([]string, 0, len(symbolSet))
	for s := range symbolSet {
		symbols = append(symbols, s)
	}
	if len(symbols) == 0 {
		return ""
	}

	quotes, err := m.fetchQuotes(ctx, symbols)
	if err != nil {
		return "Error checking alerts: " + err.Error()
	}

	priceMap := make(map[string]float64)
	for _, q := range quotes {
		priceMap[strings.ToUpper(q.Symbol)] = q.RegularMarketPrice
	}

	var triggered []string
	changed := false
	for i := range alerts {
		if alerts[i].Triggered {
			continue
		}
		price, ok := priceMap[alerts[i].Symbol]
		if !ok {
			continue
		}
		if alerts[i].Above > 0 && price >= alerts[i].Above {
			triggered = append(triggered,
				fmt.Sprintf("  %s hit $%.2f (alert: above $%.2f)", alerts[i].Symbol, price, alerts[i].Above))
			alerts[i].Triggered = true
			changed = true
		}
		if alerts[i].Below > 0 && price <= alerts[i].Below {
			triggered = append(triggered,
				fmt.Sprintf("  %s hit $%.2f (alert: below $%.2f)", alerts[i].Symbol, price, alerts[i].Below))
			alerts[i].Triggered = true
			changed = true
		}
	}

	if changed {
		m.saveAlerts(alerts)
	}
	return strings.Join(triggered, "\n")
}

// --- State helpers ---

func (m *Module) loadAlerts() []PriceAlert {
	raw, err := m.mem.GetModuleState(moduleName, alertsStateKey)
	if err != nil || raw == "" {
		return nil
	}
	var alerts []PriceAlert
	if err := json.Unmarshal([]byte(raw), &alerts); err != nil {
		return nil
	}
	return alerts
}

func (m *Module) saveAlerts(alerts []PriceAlert) {
	data, err := json.Marshal(alerts)
	if err != nil {
		return
	}
	_ = m.mem.SetModuleState(moduleName, alertsStateKey, string(data))
}

// --- Yahoo Finance helpers ---

type yahooResponse struct {
	QuoteResponse struct {
		Result []yahooResult `json:"result"`
	} `json:"quoteResponse"`
}

type yahooResult struct {
	Symbol                     string  `json:"symbol"`
	ShortName                  string  `json:"shortName"`
	RegularMarketPrice         float64 `json:"regularMarketPrice"`
	RegularMarketChange        float64 `json:"regularMarketChange"`
	RegularMarketChangePercent float64 `json:"regularMarketChangePercent"`
	RegularMarketVolume        int64   `json:"regularMarketVolume"`
	MarketCap                  float64 `json:"marketCap"`
	FiftyTwoWeekHigh           float64 `json:"fiftyTwoWeekHigh"`
	FiftyTwoWeekLow            float64 `json:"fiftyTwoWeekLow"`
}

func (m *Module) fetchQuotes(ctx context.Context, symbols []string) ([]yahooResult, error) {
	url := fmt.Sprintf("%s?symbols=%s", yahooQuoteURL, strings.Join(symbols, ","))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("building request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)

	resp, err := m.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("yahoo finance request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, fmt.Errorf("yahoo finance returned %d: %s", resp.StatusCode, string(body))
	}

	var parsed yahooResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("parsing yahoo response: %w", err)
	}

	return parsed.QuoteResponse.Result, nil
}

func formatQuote(q yahooResult) string {
	name := q.ShortName
	if name == "" {
		name = q.Symbol
	}
	return fmt.Sprintf(
		"%s (%s)\n  Price: $%.2f\n  Change: $%.2f (%+.2f%%)\n  Volume: %d\n  Market Cap: $%.0f\n  52W Range: $%.2f - $%.2f",
		name, q.Symbol,
		q.RegularMarketPrice,
		q.RegularMarketChange, q.RegularMarketChangePercent,
		q.RegularMarketVolume,
		q.MarketCap,
		q.FiftyTwoWeekLow, q.FiftyTwoWeekHigh,
	)
}

func toFloat(v any) float64 {
	switch n := v.(type) {
	case float64:
		return n
	case float32:
		return float64(n)
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case json.Number:
		f, _ := n.Float64()
		return f
	default:
		return 0
	}
}

// ScheduledTask matches the interface expected by the module system.
type ScheduledTask struct {
	Name string
	Cron string
	Task func(ctx context.Context, a *agent.Agent) error
}
