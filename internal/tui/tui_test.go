package tui

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/wjkoh/ghostaudio/internal/api"
)

func TestTUIModelLifecycleControlsAndView(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	failVolume := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		shouldFail := failVolume && r.URL.Path == "/api/v1/volume"
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if shouldFail {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"volume cap exceeded"}`))
			return
		}
		if r.URL.Path == "/api/v1/status" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"zones": []api.ZoneStatus{
					{ZoneID: "bedroom", Name: "Bedroom", Kind: "sonos", State: "PLAYING", Title: "Heart Sutra", Volume: 98, PositionSec: 42, DurationSec: 3600},
					{ZoneID: "mac-local", Name: "Mac Local", Kind: "darwin", State: "STOPPED", Title: "", Volume: 2, PositionSec: 0, DurationSec: 0},
				},
			})
			return
		}
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	m := model{addr: addr, client: srv.Client()}

	// Initial connecting view before zones arrive.
	if v := m.View(); !strings.Contains(v, "Connecting to ghostaudio daemon") {
		t.Fatalf("unexpected initial view: %s", v)
	}

	// Init returns a batch command; verify fetchStatusCmd retrieves live zones.
	if cmd := m.Init(); cmd == nil {
		t.Fatalf("expected non-nil Init cmd")
	}
	msg := m.fetchStatusCmd()()
	updated, _ := m.Update(msg)
	m = updated.(model)
	if len(m.zones) != 2 || m.lastErr != "" {
		t.Fatalf("expected 2 zones with no error, got %+v err=%q", m.zones, m.lastErr)
	}

	// WindowSizeMsg + tickMsg.
	updated, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	m = updated.(model)
	if m.width != 120 {
		t.Fatalf("expected width 120, got %d", m.width)
	}
	if _, cmd := m.Update(tickMsg(time.Now())); cmd == nil {
		t.Fatalf("expected tickMsg to schedule refresh batch")
	}

	// View shows selected marker and both zones.
	view := m.View()
	if !strings.Contains(view, "> Bedroom") || !strings.Contains(view, "Heart Sutra") || !strings.Contains(view, "Mac Local") {
		t.Fatalf("unexpected populated view:\n%s", view)
	}

	// Space on PLAYING zone sends /api/v1/pause.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{' '}})
	if cmd == nil {
		t.Fatalf("expected pause cmd")
	}
	_ = cmd()

	// '+' clamps volume at 100 (98 + 5 -> 100).
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'+'}})
	_ = cmd()

	// Move down ('j') to STOPPED zone; space sends /api/v1/resume; '-' clamps at 0; 's' sends stop; 'r' refreshes.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = updated.(model)
	if m.selected != 1 {
		t.Fatalf("expected selected=1, got %d", m.selected)
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{' '}})
	_ = cmd()
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'-'}})
	_ = cmd()
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'s'}})
	_ = cmd()
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	_ = cmd()

	// Move back up ('k') and test HTTP error rendering in View.
	updated, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	m = updated.(model)
	if m.selected != 0 {
		t.Fatalf("expected selected=0, got %d", m.selected)
	}
	mu.Lock()
	failVolume = true
	mu.Unlock()
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'+'}})
	errMsg := cmd()
	updated, _ = m.Update(errMsg)
	m = updated.(model)
	if !strings.Contains(m.View(), "Error:") || !strings.Contains(m.lastErr, "volume cap exceeded") {
		t.Fatalf("expected volume cap error in View, got err=%q view=\n%s", m.lastErr, m.View())
	}

	// Selection clamping when zone list shrinks.
	m.selected = 5
	updated, _ = m.Update(statusMsg{zones: m.zones[:1]})
	m = updated.(model)
	if m.selected != 0 {
		t.Fatalf("expected selected clamped to 0, got %d", m.selected)
	}

	// 'q' quits cleanly.
	_, quitCmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'q'}})
	if quitCmd == nil {
		t.Fatalf("expected quit cmd on 'q'")
	}

	mu.Lock()
	gotCalls := strings.Join(calls, ",")
	mu.Unlock()
	for _, want := range []string{"POST /api/v1/pause", "POST /api/v1/resume", "POST /api/v1/stop", "POST /api/v1/volume"} {
		if !strings.Contains(gotCalls, want) {
			t.Errorf("missing expected call %q in %s", want, gotCalls)
		}
	}
}
