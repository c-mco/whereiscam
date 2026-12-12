package handlers

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"whereis.cam/internal/pub"
)

func TestAPIDocsPage(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatalf("createMockServer failed: %v", err)
	}
	defer mockHA.Close()

	for _, path := range []string{"/api", "/api/"} {
		rec := get(t, srv, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d", path, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("%s: content type %q", path, ct)
		}
	}
	body := get(t, srv, "/api").Body.String()

	// Every field /api/status can return is documented, so the page can't
	// drift from the JSON.
	for _, typ := range []reflect.Type{
		reflect.TypeOf(pub.Status{}), reflect.TypeOf(pub.Pub{}),
		reflect.TypeOf(pub.DirectionsLinks{}), reflect.TypeOf(pub.PubSummary{}),
	} {
		for i := 0; i < typ.NumField(); i++ {
			name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
			if name == "" || name == "-" {
				continue
			}
			if !strings.Contains(body, `"`+name+`"`) && !strings.Contains(body, "<code>"+name+"</code>") && !strings.Contains(body, "."+name+"</code>") {
				t.Errorf("API docs don't mention %s.%s", typ.Name(), name)
			}
		}
	}

	for _, endpoint := range []string{
		"/api/status", "/api/alerts/subscribe", "/api/push/vapid-public-key",
		"/api/push/subscribe", "/api/push/unsubscribe", "/api/invite",
		"/api/invite/{token}", "/api/invite/{token}/notify", "/health",
	} {
		if !strings.Contains(body, endpoint) {
			t.Errorf("API docs don't mention %s", endpoint)
		}
	}
	if strings.Contains(body, "/api/admin") {
		t.Error("API docs shouldn't describe the admin endpoints")
	}
}

func TestFooterLinksToAPIDocs(t *testing.T) {
	mockHA, srv, err := createMockServer("home", []string{"zone.home"})
	if err != nil {
		t.Fatalf("createMockServer failed: %v", err)
	}
	defer mockHA.Close()
	body := get(t, srv, "/").Body.String()
	if !strings.Contains(body, `<a href="/api" class="footer-link">JSON API</a>`) {
		t.Error("footer's JSON API link should open the API docs at /api")
	}
}
