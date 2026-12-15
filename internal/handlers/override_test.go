package handlers

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"whereis.cam/internal/pub"
	"whereis.cam/internal/storage"
)

func liveStatusOf(t *testing.T, srv *Server) (pub.Status, int) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var st pub.Status
	_ = json.Unmarshal(rec.Body.Bytes(), &st)
	return st, rec.Code
}

// Stealth must not have a line of its own: anyone polling the API would
// spot it and know Cam was having a secret pint.
func TestStealthLineComesFromTheNormalPool(t *testing.T) {
	mockHA, srv, err := createMockServer("The Vic", []string{"zone.the_vic"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	if err := srv.store.SetOverrideState(storage.OverrideState{Mode: "secret_pint_stealth"}); err != nil {
		t.Fatal(err)
	}

	// Any line an evening off can show: general and date lines, not the
	// work or busy ones.
	general := map[string]bool{}
	for _, l := range pub.DefaultLines() {
		if l.Context != "work" && l.Context != "busy" {
			general[l.Text] = true
		}
	}
	for i := 0; i < 30; i++ {
		st, code := liveStatusOf(t, srv)
		if code != http.StatusOK || st.AtPub {
			t.Fatalf("stealth: got %d at_pub=%v", code, st.AtPub)
		}
		if st.Subtext == "Cam is off-duty right now. Checked his regular locals: all clear." {
			t.Fatalf("stealth still uses its own giveaway line")
		}
		// Besides the stored lines, the page's own "N tracked locals" quips
		// can show on any evening off.
		if !general[st.Subtext] && !looksLikeLocalsQuip(st.Subtext) {
			t.Errorf("stealth line %q isn't one an ordinary evening off could show", st.Subtext)
		}
	}
}

func looksLikeLocalsQuip(s string) bool {
	for _, prefix := range []string{"Scanning ", "Taps are pouring at ", "Not at "} {
		if len(s) >= len(prefix) && s[:len(prefix)] == prefix {
			return true
		}
	}
	return false
}

// With Home Assistant down, an evening off shows "can't see Cam" (503 from
// the API). Stealth has to do the same.
func TestStealthWithHomeAssistantDownLooksLikeAnyOtherOutage(t *testing.T) {
	mockHA, srv, err := createMockServer("The Vic", []string{"zone.the_vic"})
	if err != nil {
		t.Fatal(err)
	}
	mockHA.Close() // Home Assistant unreachable
	if err := srv.store.SetOverrideState(storage.OverrideState{Mode: "secret_pint_stealth"}); err != nil {
		t.Fatal(err)
	}
	if _, code := liveStatusOf(t, srv); code != http.StatusServiceUnavailable {
		t.Errorf("stealth with Home Assistant down: got %d, want 503 like any outage", code)
	}
}

// Pre-release reads its override from production. Whatever its own copy
// says, production's stealth hides Cam.
func TestOverrideSourceWinsOverOwnDatabase(t *testing.T) {
	mockHA, srv, err := createMockServer("The Vic", []string{"zone.the_vic"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()

	if st, _ := liveStatusOf(t, srv); !st.AtPub {
		t.Fatalf("expected Cam at The Vic before any override")
	}
	srv.SetOverrideSource(func() (storage.OverrideState, error) {
		return storage.OverrideState{Mode: "secret_pint_stealth"}, nil
	})
	if st, _ := liveStatusOf(t, srv); st.AtPub || st.Pub != nil {
		t.Errorf("production's stealth should hide Cam, got %+v", st)
	}

	srv.SetOverrideSource(func() (storage.OverrideState, error) {
		return storage.OverrideState{Mode: "none"}, nil
	})
	if st, _ := liveStatusOf(t, srv); !st.AtPub {
		t.Errorf("with production's override off, Cam should show at The Vic")
	}
}

// If production's override can't be read, hide Cam rather than guess.
func TestOverrideSourceFailureHidesCam(t *testing.T) {
	mockHA, srv, err := createMockServer("The Vic", []string{"zone.the_vic"})
	if err != nil {
		t.Fatal(err)
	}
	defer mockHA.Close()
	srv.SetOverrideSource(func() (storage.OverrideState, error) {
		return storage.OverrideState{}, errors.New("database is locked")
	})
	st, _ := liveStatusOf(t, srv)
	if st.AtPub || st.Pub != nil {
		t.Errorf("a failed override read should hide Cam, got %+v", st)
	}
}
