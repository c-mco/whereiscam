package homeassistant

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
)

var serviceName = regexp.MustCompile(`^[a-z0-9_]+$`)

// Notification is a message for a Home Assistant notify service, such as the
// companion app's notify.mobile_app_<phone>.
type Notification struct {
	Title   string
	Message string
	// URL opens when the notification is tapped (iOS uses "url", Android
	// uses "clickAction"; both are sent).
	URL string
	// Tag replaces an earlier notification with the same tag.
	Tag string
	// Actions are buttons on the notification (the companion app shows up
	// to three). Tapping one fires a mobile_app_notification_action event
	// carrying the button's Action, or opens URI if it has one.
	Actions []Action
	// AlertOnce stops a replacement (same Tag) buzzing the phone again.
	AlertOnce bool
	// Clear removes the notification with this Tag from the phone instead
	// of showing anything (the companion app's "clear_notification").
	Clear bool
}

// Action is one notification button.
type Action struct {
	Action string `json:"action"`
	Title  string `json:"title"`
	URI    string `json:"uri,omitempty"`
}

// Notify sends a notification through a notify service. service may be given
// as "notify.mobile_app_phone" or just "mobile_app_phone".
func (c *Client) Notify(ctx context.Context, service string, n Notification) error {
	service = strings.TrimPrefix(strings.TrimSpace(service), "notify.")
	if !serviceName.MatchString(service) {
		return fmt.Errorf("invalid notify service %q", service)
	}

	data := map[string]any{}
	if n.URL != "" {
		data["url"] = n.URL
		data["clickAction"] = n.URL
	}
	if n.Tag != "" {
		data["tag"] = n.Tag
		data["group"] = "whereis-cam"
	}
	if len(n.Actions) > 0 {
		data["actions"] = n.Actions
	}
	if n.AlertOnce {
		data["alert_once"] = true
	}
	payload := map[string]any{
		"title":   n.Title,
		"message": n.Message,
	}
	if n.Clear {
		if n.Tag == "" {
			return fmt.Errorf("clearing a notification needs its tag")
		}
		data = map[string]any{"tag": n.Tag}
		payload = map[string]any{"message": "clear_notification"}
	}
	if len(data) > 0 {
		payload["data"] = data
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	reqURL := fmt.Sprintf("%s/api/services/notify/%s", c.baseURL, service)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("home assistant notify failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("home assistant notify returned HTTP %d: %s", resp.StatusCode, string(msg))
	}
	return nil
}
