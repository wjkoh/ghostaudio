package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/wjkoh/ghostaudio/internal/api"
)

type statusMsg struct {
	zones []api.ZoneStatus
	err   error
}

type tickMsg time.Time

type model struct {
	addr     string
	client   *http.Client
	zones    []api.ZoneStatus
	selected int
	lastErr  string
	width    int
}

// Run starts the interactive Bubble Tea TUI attached to the running daemon on controlAddr.
func Run(controlAddr string) error {
	m := model{
		addr:   controlAddr,
		client: &http.Client{Timeout: 3 * time.Second},
	}
	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	return err
}

func (m model) Init() tea.Cmd {
	return tea.Batch(m.fetchStatusCmd(), tickCmd())
}

func tickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg {
		return tickMsg(t)
	})
}

func (m model) fetchStatusCmd() tea.Cmd {
	return func() tea.Msg {
		resp, err := m.client.Get("http://" + m.addr + "/api/v1/status")
		if err != nil {
			return statusMsg{err: err}
		}
		defer resp.Body.Close()
		var parsed struct {
			Zones []api.ZoneStatus `json:"zones"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
			return statusMsg{err: err}
		}
		return statusMsg{zones: parsed.Zones}
	}
}

func (m model) postCmd(endpoint string, payload any) tea.Cmd {
	return func() tea.Msg {
		raw, _ := json.Marshal(payload)
		resp, err := m.client.Post("http://"+m.addr+endpoint, "application/json", bytes.NewReader(raw))
		if err != nil {
			return statusMsg{err: err}
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			return statusMsg{err: fmt.Errorf("%s: %s", endpoint, strings.TrimSpace(string(body)))}
		}
		return m.fetchStatusCmd()()
	}
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		return m, nil
	case tickMsg:
		return m, tea.Batch(m.fetchStatusCmd(), tickCmd())
	case statusMsg:
		if msg.err != nil {
			m.lastErr = msg.err.Error()
		} else {
			m.lastErr = ""
			m.zones = msg.zones
			if m.selected >= len(m.zones) && len(m.zones) > 0 {
				m.selected = len(m.zones) - 1
			}
		}
		return m, nil
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "up", "k":
			if m.selected > 0 {
				m.selected--
			}
		case "down", "j":
			if m.selected < len(m.zones)-1 {
				m.selected++
			}
		case "r":
			return m, m.fetchStatusCmd()
		case " ":
			if len(m.zones) > 0 {
				z := m.zones[m.selected]
				ep := "/api/v1/pause"
				if z.State != "PLAYING" {
					ep = "/api/v1/resume"
				}
				return m, m.postCmd(ep, map[string]any{"zone_id": z.ZoneID})
			}
		case "s":
			if len(m.zones) > 0 {
				z := m.zones[m.selected]
				return m, m.postCmd("/api/v1/stop", map[string]any{"zone_id": z.ZoneID})
			}
		case "n":
			if len(m.zones) > 0 {
				z := m.zones[m.selected]
				return m, m.postCmd("/api/v1/next", map[string]any{"zone_id": z.ZoneID})
			}
		case "t":
			if len(m.zones) > 0 {
				z := m.zones[m.selected]
				mins := 15
				if z.SleepTimerRemaining != "" {
					mins = 0
				}
				return m, m.postCmd("/api/v1/sleep", map[string]any{"zone_id": z.ZoneID, "minutes": mins})
			}
		case "+", "=":
			if len(m.zones) > 0 {
				z := m.zones[m.selected]
				vol := z.Volume + 5
				if vol > 100 {
					vol = 100
				}
				return m, m.postCmd("/api/v1/volume", map[string]any{"zone_id": z.ZoneID, "volume": vol})
			}
		case "-":
			if len(m.zones) > 0 {
				z := m.zones[m.selected]
				vol := z.Volume - 5
				if vol < 0 {
					vol = 0
				}
				return m, m.postCmd("/api/v1/volume", map[string]any{"zone_id": z.ZoneID, "volume": vol})
			}
		}
	}
	return m, nil
}

func (m model) View() string {
	titleStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("12"))
	selectedStyle := lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("10"))
	dimStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	errStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("9"))

	var b strings.Builder
	b.WriteString(titleStyle.Render("GhostAudio TUI") + "  " + dimStyle.Render("http://"+m.addr) + "\n\n")

	if len(m.zones) == 0 {
		b.WriteString(dimStyle.Render("Connecting to ghostaudio daemon...") + "\n")
	} else {
		for i, z := range m.zones {
			cursor := "  "
			var tags []string
			if z.RepeatTotal > 1 {
				tags = append(tags, fmt.Sprintf("[%d/%d]", z.RepeatPass, z.RepeatTotal))
			} else if z.RepeatTotal == -1 {
				tags = append(tags, "[loop]")
			}
			if z.QueueLen > 0 {
				tags = append(tags, fmt.Sprintf("+%d queued", z.QueueLen))
			}
			if z.SleepTimerRemaining != "" {
				tags = append(tags, "sleep:"+z.SleepTimerRemaining)
			}
			tagStr := ""
			if len(tags) > 0 {
				tagStr = " " + strings.Join(tags, " ")
			}
			titleText := z.Title
			if z.Chapter != "" {
				titleText = titleText + " (" + z.Chapter + ")"
			}
			line := fmt.Sprintf("%-15s %-6s %-15s vol:%3d%%  %.0fs/%.0fs%s  %s",
				z.Name, z.Kind, z.State, z.Volume, z.PositionSec, z.DurationSec, tagStr, titleText)
			if i == m.selected {
				cursor = "> "
				b.WriteString(selectedStyle.Render(cursor+line) + "\n")
			} else {
				b.WriteString(cursor + line + "\n")
			}
		}
	}

	if m.lastErr != "" {
		b.WriteString("\n" + errStyle.Render("Error: "+m.lastErr) + "\n")
	}

	b.WriteString("\n" + dimStyle.Render("Keys: j/k select | space pause/resume | n next | s stop | t sleep 15m | +/- vol | r refresh | q quit") + "\n")
	return b.String()
}
