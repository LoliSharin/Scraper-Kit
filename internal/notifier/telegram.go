package notifier

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"scraper-kit/internal/domain"
)

// TelegramNotifier sends alerts/files via the Telegram Bot API and polls interactive commands.
// When Token or ChatID is empty, it acts as a safe no-op for local development.
type TelegramNotifier struct {
	token   string
	chatID  string
	baseURL string
	client  *http.Client
	logger  *slog.Logger
}

// NewTelegram creates a TelegramNotifier.
func NewTelegram(token, chatID string, logger *slog.Logger) *TelegramNotifier {
	if logger == nil {
		logger = slog.Default()
	}
	return &TelegramNotifier{
		token:   strings.TrimSpace(token),
		chatID:  strings.TrimSpace(chatID),
		baseURL: "https://api.telegram.org",
		client:  &http.Client{Timeout: 35 * time.Second},
		logger:  logger,
	}
}

// Enabled reports whether Telegram credentials are configured.
func (t *TelegramNotifier) Enabled() bool {
	return t != nil && t.token != "" && t.chatID != ""
}

// Notify sends a plain text message to the configured chat.
func (t *TelegramNotifier) Notify(ctx context.Context, text string) error {
	if !t.Enabled() {
		return nil
	}
	form := url.Values{}
	form.Set("chat_id", t.chatID)
	form.Set("text", text)
	form.Set("disable_web_page_preview", "true")

	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", t.baseURL, t.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("telegram sendMessage HTTP %d: %s", resp.StatusCode, string(body))
	}
	return nil
}

// NotifyEvent formats a domain event into a human-readable Telegram alert.
func (t *TelegramNotifier) NotifyEvent(ctx context.Context, ev domain.Event) error {
	if !t.Enabled() {
		return nil
	}
	var icon string
	switch ev.Type {
	case domain.EventPriceDropped:
		icon = "[PRICE DROP]"
	case domain.EventItemCreated:
		icon = "[NEW]"
	case domain.EventBackInStock:
		icon = "[IN STOCK]"
	case domain.EventOutOfStock:
		icon = "[OUT OF STOCK]"
	case domain.EventParserDegraded:
		icon = "[DEGRADED]"
	case domain.EventAccessBlocked:
		icon = "[PAUSED / BLOCKED]"
	default:
		icon = "[INFO]"
	}

	text := fmt.Sprintf("%s [%s]\n%s", icon, ev.Source, ev.Message)
	if ev.URL != "" {
		text += "\n" + ev.URL
	}
	return t.Notify(ctx, text)
}

// SendFile uploads a document (e.g. .xlsx export) to the configured chat.
func (t *TelegramNotifier) SendFile(ctx context.Context, filename string, data []byte, caption string) error {
	if !t.Enabled() {
		return nil
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("chat_id", t.chatID)
	if caption != "" {
		_ = mw.WriteField("caption", caption)
	}
	part, err := mw.CreateFormFile("document", filename)
	if err != nil {
		return err
	}
	if _, err := part.Write(data); err != nil {
		return err
	}
	if err := mw.Close(); err != nil {
		return err
	}

	endpoint := fmt.Sprintf("%s/bot%s/sendDocument", t.baseURL, t.token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("telegram sendDocument HTTP %d: %s", resp.StatusCode, string(respBody))
	}
	return nil
}

// StartBot runs a long-polling loop handling /status, /export, /pause, and /reload commands.
func (t *TelegramNotifier) StartBot(ctx context.Context, handler domain.BotCommandHandler) error {
	if !t.Enabled() || handler == nil {
		return nil
	}

	t.logger.Info("telegram command bot started")
	var offset int64

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		updates, err := t.getUpdates(ctx, offset)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			t.logger.Warn("telegram getUpdates error", "error", err)
			timer := time.NewTimer(3 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}

		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if u.Message == nil {
				continue
			}
			if strconv.FormatInt(u.Message.Chat.ID, 10) != t.chatID {
				continue
			}
			t.handleCommand(ctx, strings.TrimSpace(u.Message.Text), handler)
		}
	}
}

func (t *TelegramNotifier) handleCommand(ctx context.Context, text string, handler domain.BotCommandHandler) {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return
	}
	cmd := strings.ToLower(strings.Split(fields[0], "@")[0])
	arg := ""
	if len(fields) > 1 {
		arg = fields[1]
	}

	switch cmd {
	case "/status":
		msg, err := handler.Status(ctx)
		if err != nil {
			_ = t.Notify(ctx, fmt.Sprintf("Error fetching status: %v", err))
			return
		}
		_ = t.Notify(ctx, msg)
	case "/export":
		name, data, err := handler.ExportXLSX(ctx, arg)
		if err != nil {
			_ = t.Notify(ctx, fmt.Sprintf("Export failed: %v", err))
			return
		}
		if err := t.SendFile(ctx, name, data, "Latest export"); err != nil {
			_ = t.Notify(ctx, fmt.Sprintf("Failed to send file: %v", err))
		}
	case "/pause":
		paused := handler.TogglePause(ctx)
		if paused {
			_ = t.Notify(ctx, "Monitoring paused. Send /pause again to resume.")
		} else {
			_ = t.Notify(ctx, "Monitoring resumed.")
		}
	case "/reload":
		msg, err := handler.Reload(ctx)
		if err != nil {
			_ = t.Notify(ctx, fmt.Sprintf("Reload warning: %s (%v)", msg, err))
			return
		}
		_ = t.Notify(ctx, msg)
	case "/help", "/start":
		_ = t.Notify(ctx, "Available commands:\n/status — engine & DB stats\n/export [source] — download .xlsx\n/pause — pause/resume monitoring\n/reload — hot-reload YAML selector profiles & reset circuit breakers")
	}
}

type tgUpdatesResponse struct {
	OK     bool       `json:"ok"`
	Result []tgUpdate `json:"result"`
}

type tgUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

type tgMessage struct {
	Chat struct {
		ID int64 `json:"id"`
	} `json:"chat"`
	Text string `json:"text"`
}

func (t *TelegramNotifier) getUpdates(ctx context.Context, offset int64) ([]tgUpdate, error) {
	endpoint := fmt.Sprintf("%s/bot%s/getUpdates?timeout=25&offset=%d", t.baseURL, t.token, offset)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}

	resp, err := t.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var parsed tgUpdatesResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	if !parsed.OK {
		return nil, fmt.Errorf("telegram getUpdates returned ok=false")
	}
	return parsed.Result, nil
}
