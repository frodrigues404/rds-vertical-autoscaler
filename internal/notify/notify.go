// Package notify posts scaling notifications to Microsoft Teams through a
// Power Automate flow, which posts the Adaptive Card it receives to the
// configured channel or chat.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

// Level sets the color of the card.
type Level string

const (
	LevelInfo    Level = "info"
	LevelSuccess Level = "success"
	LevelFailure Level = "failure"
	// LevelSimulation reports what automatic mode would have done.
	LevelSimulation Level = "simulation"
)

// Fact is one label/value line of the card.
type Fact struct {
	Title string `json:"title"`
	Value string `json:"value"`
}

// Message is one notification.
type Message struct {
	Level   Level
	Title   string
	Summary string
	Facts   []Fact
}

// Notifier sends notifications.
type Notifier interface {
	Notify(ctx context.Context, m Message) error
}

// Format is the request body the flow expects.
type Format string

const (
	// FormatCard posts the Adaptive Card itself, for flows that pass the
	// request body straight to "Post card in a chat or channel".
	FormatCard Format = "card"
	// FormatMessage wraps the card in a message with attachments, the format
	// of the Teams "Post to a channel when a webhook request is received"
	// workflow template.
	FormatMessage Format = "message"
)

// ParseFormat returns the format named by s; empty means FormatCard.
func ParseFormat(s string) (Format, error) {
	switch f := Format(s); f {
	case "":
		return FormatCard, nil
	case FormatCard, FormatMessage:
		return f, nil
	default:
		return "", fmt.Errorf("unknown notification format %q (card or message)", s)
	}
}

// Webhook posts Adaptive Cards to a Power Automate HTTP trigger.
type Webhook struct {
	URL    string
	Format Format
	Client *http.Client
}

// New returns a webhook notifier, or nil when url is empty.
func New(url string, format Format) Notifier {
	if url == "" {
		return nil
	}
	return &Webhook{URL: url, Format: format, Client: &http.Client{Timeout: 10 * time.Second}}
}

// FromEnv returns the notifier configured by NOTIFY_WEBHOOK_URL (empty
// disables notifications) and NOTIFY_FORMAT (card or message, default card).
func FromEnv() (Notifier, error) {
	f, err := ParseFormat(os.Getenv("NOTIFY_FORMAT"))
	if err != nil {
		return nil, err
	}
	return New(os.Getenv("NOTIFY_WEBHOOK_URL"), f), nil
}

var colors = map[Level]string{LevelInfo: "Accent", LevelSuccess: "Good", LevelFailure: "Attention", LevelSimulation: "Warning"}

// Card returns the Adaptive Card of a message.
func Card(m Message) map[string]any {
	body := []any{
		map[string]any{"type": "TextBlock", "text": m.Title, "weight": "Bolder", "size": "Medium", "color": colors[m.Level], "wrap": true},
	}
	if m.Summary != "" {
		body = append(body, map[string]any{"type": "TextBlock", "text": m.Summary, "wrap": true})
	}
	if len(m.Facts) > 0 {
		body = append(body, map[string]any{"type": "FactSet", "facts": m.Facts})
	}
	return map[string]any{
		"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
		"type":    "AdaptiveCard",
		"version": "1.4",
		"msteams": map[string]any{"width": "Full"},
		"body":    body,
	}
}

// Payload returns the request body of a message in the given format.
func Payload(m Message, f Format) map[string]any {
	card := Card(m)
	if f != FormatMessage {
		return card
	}
	return map[string]any{
		"type": "message",
		"attachments": []any{map[string]any{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"contentUrl":  nil,
			"content":     card,
		}},
	}
}

// Notify posts the card. Power Automate answers 202 Accepted.
func (w *Webhook) Notify(ctx context.Context, m Message) error {
	payload, err := json.Marshal(Payload(m, w.Format))
	if err != nil {
		return fmt.Errorf("encode notification: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("notification request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.Client.Do(req)
	if err != nil {
		// The URL carries the flow signature: never log it.
		return fmt.Errorf("post notification: %w", redact(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("post notification: status %d: %s", resp.StatusCode, bytes.TrimSpace(body))
	}
	return nil
}

// redact drops the URL from an http.Client error.
func redact(err error) error {
	type unwrapper interface{ Unwrap() error }
	if u, ok := err.(unwrapper); ok && u.Unwrap() != nil {
		return u.Unwrap()
	}
	return err
}
