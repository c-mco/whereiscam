package homeassistant

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestNotifyPostsToNotifyService(t *testing.T) {
	var gotPath, gotAuth string
	var got map[string]any
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("[]"))
	}))
	defer ha.Close()

	c := NewClient(ha.URL, "tok", time.Second)
	err := c.Notify(context.Background(), "notify.mobile_app_cams_phone", Notification{
		Title: "Beer?", Message: "The Vic, now", URL: "https://example.test/dashboard/invites/1", Tag: "invite-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != "/api/services/notify/mobile_app_cams_phone" {
		t.Errorf("path = %q", gotPath)
	}
	if gotAuth != "Bearer tok" {
		t.Errorf("auth = %q", gotAuth)
	}
	if got["title"] != "Beer?" || got["message"] != "The Vic, now" {
		t.Errorf("payload = %v", got)
	}
	data, _ := got["data"].(map[string]any)
	if data["url"] != "https://example.test/dashboard/invites/1" || data["clickAction"] != data["url"] || data["tag"] != "invite-1" {
		t.Errorf("data = %v", data)
	}
}

func TestNotifyRejectsOddServiceNames(t *testing.T) {
	c := NewClient("http://127.0.0.1:1", "tok", time.Second)
	for _, s := range []string{"", "notify.", "../states", "mobile_app/../x", "Mobile App"} {
		if err := c.Notify(context.Background(), s, Notification{}); err == nil {
			t.Errorf("expected %q to be rejected", s)
		}
	}
}

func TestNotifyReportsHTTPErrors(t *testing.T) {
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ha.Close()
	c := NewClient(ha.URL, "tok", time.Second)
	if err := c.Notify(context.Background(), "mobile_app_x", Notification{Message: "hi"}); err == nil {
		t.Fatal("expected an error on 401")
	}
}

func TestNotifySendsActionsAndAlertOnce(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer srv.Close()
	err := NewClient(srv.URL, "t", 0).Notify(context.Background(), "mobile_app_phone", Notification{
		Title: "t", Message: "m", Tag: "x", AlertOnce: true,
		Actions: []Action{{Action: "A_1", Title: "On my way"}, {Action: "OPEN", Title: "Open", URI: "https://x.example/"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := got["data"].(map[string]any)
	actions, _ := data["actions"].([]any)
	if len(actions) != 2 || data["alert_once"] != true {
		t.Fatalf("data = %v", data)
	}
	first := actions[0].(map[string]any)
	if first["action"] != "A_1" || first["title"] != "On my way" || first["uri"] != nil {
		t.Errorf("first action = %v", first)
	}
	if actions[1].(map[string]any)["uri"] != "https://x.example/" {
		t.Errorf("second action = %v", actions[1])
	}
}

func TestNotifyClearSendsClearNotification(t *testing.T) {
	var got map[string]any
	ha := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusOK)
	}))
	defer ha.Close()
	c := NewClient(ha.URL, "tok", time.Second)
	if err := c.Notify(context.Background(), "mobile_app_cams_phone", Notification{Tag: "whereis-arrival", Clear: true, Title: "ignored"}); err != nil {
		t.Fatal(err)
	}
	data, _ := got["data"].(map[string]any)
	if got["message"] != "clear_notification" || got["title"] != nil || data["tag"] != "whereis-arrival" || len(data) != 1 {
		t.Errorf("payload = %v", got)
	}
	if err := c.Notify(context.Background(), "mobile_app_cams_phone", Notification{Clear: true}); err == nil {
		t.Error("clearing without a tag should be refused")
	}
}
