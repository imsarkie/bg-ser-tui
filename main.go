package main

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/table"
	"github.com/charmbracelet/bubbles/textinput"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

type column struct {
	title  string
	weight int // relative share of the terminal width
}

type view struct {
	name    string
	cols    []column
	fetch   func() ([][]string, error)
	rows    [][]string
	err     error
	updated time.Time
	noSort  bool // keep the order the fetcher produced
}

type fetchedMsg struct {
	view int
	rows [][]string
	err  error
}

type detailMsg struct {
	limited bool   // result is reduced because we lack privileges
	kind    string // "details" or "logs"
	id      string
	content string
	err     error
}

type model struct {
	// Docker drill-down pane (details / logs) for one container.
	pane         bool
	paneKind     string
	paneID       string
	paneProto    string // ports: tcp/udp and local address, used to re-resolve the owner under sudo
	paneAddr     string
	paneLimited  bool   // current result is reduced (needs root/sudo to see more)
	paneElev     bool   // current result was fetched with sudo
	paneDeclined bool   // user chose to stay as a normal user for this pane
	sudoReady    bool   // sudo credentials were cached this session
	paneTab      int    // which tab opened the pane: 0 docker, 1 services, 2 ports
	paneScope    string // systemd scope (system/user) for services
	paneName     string
	paneErr      error
	paneAt       time.Time
	paneReady    bool
	vp           viewport.Model

	views     []*view
	active    int
	table     table.Model
	filter    textinput.Model
	filtering bool
	source    string // services source filter: "" (all), package, external, runtime
	w, h      int
}

var (
	titleStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("212"))
	tabStyle   = lipgloss.NewStyle().Padding(0, 2).Foreground(lipgloss.Color("245"))
	activeTab  = tabStyle.Bold(true).Foreground(lipgloss.Color("230")).Background(lipgloss.Color("63"))
	warnStyle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214"))
	dimStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	errStyle   = lipgloss.NewStyle().Foreground(lipgloss.Color("203"))
)

func newModel() model {
	ti := textinput.New()
	ti.Prompt = "/ "
	ti.Placeholder = "filter"

	m := model{
		views: []*view{
			{name: "Docker", fetch: fetchDocker, cols: []column{{"ID", 12}, {"NAME", 20}, {"IMAGE", 30}, {"STATUS", 20}, {"PORTS", 40}}},
			{name: "Services", fetch: fetchServices, cols: []column{{"UNIT", 36}, {"SCOPE", 7}, {"SOURCE", 9}, {"PACKAGE", 22}, {"DESCRIPTION", 40}}, noSort: true},
			{name: "Ports", fetch: fetchPorts, cols: []column{{"PROTO", 8}, {"LOCAL ADDRESS", 30}, {"PID", 8}, {"PROCESS", 30}}},
		},
		filter: ti,
		vp:     viewport.New(80, 20),
		table:  table.New(table.WithFocused(true)),
	}
	st := table.DefaultStyles()
	st.Header = st.Header.Bold(true).Foreground(lipgloss.Color("212")).
		BorderStyle(lipgloss.NormalBorder()).BorderBottom(true).BorderForeground(lipgloss.Color("240"))
	st.Selected = st.Selected.Foreground(lipgloss.Color("230")).Background(lipgloss.Color("63")).Bold(true)
	m.table.SetStyles(st)
	return m
}

func (m model) Init() tea.Cmd {
	var cmds []tea.Cmd
	for i := range m.views {
		cmds = append(cmds, fetchCmd(i, m.views[i]))
	}
	return tea.Batch(cmds...)
}

func fetchCmd(i int, v *view) tea.Cmd {
	fn := v.fetch
	return func() tea.Msg {
		rows, err := fn()
		return fetchedMsg{view: i, rows: rows, err: err}
	}
}

// layout sizes the table columns to the terminal and loads the filtered rows.
func (m *model) layout() {
	v := m.views[m.active]
	avail := m.w - 2*len(v.cols) - 2
	if avail < 20 {
		avail = 20
	}
	total := 0
	for _, c := range v.cols {
		total += c.weight
	}
	cols := make([]table.Column, len(v.cols))
	for i, c := range v.cols {
		cols[i] = table.Column{Title: c.title, Width: max(avail*c.weight/total, len(c.title))}
	}

	q := strings.ToLower(m.filter.Value())
	var rows []table.Row
	for _, r := range v.rows {
		if m.active == 1 && m.source != "" && r[2] != m.source {
			continue
		}
		if q == "" || strings.Contains(strings.ToLower(strings.Join(r, " ")), q) {
			rows = append(rows, table.Row(r))
		}
	}
	cursor := m.table.Cursor()
	// Clear rows first so a column-count change can't index out of range.
	m.table.SetRows(nil)
	m.table.SetColumns(cols)
	m.table.SetRows(rows)
	m.table.SetHeight(max(m.h-7, 3))
	m.table.SetCursor(min(cursor, max(len(rows)-1, 0)))
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		m.vp.Width, m.vp.Height = m.w, max(m.h-5, 3)
		m.layout()
		return m, nil

	case fetchedMsg:
		v := m.views[msg.view]
		v.err = msg.err
		if msg.err == nil {
			if !v.noSort {
				sort.SliceStable(msg.rows, func(a, b int) bool {
					return msg.rows[a][min(1, len(msg.rows[a])-1)] < msg.rows[b][min(1, len(msg.rows[b])-1)]
				})
			}
			v.rows = msg.rows
			v.updated = time.Now()
		}
		if msg.view == m.active {
			m.layout()
		}
		return m, nil

	case detailMsg:
		if !m.pane || msg.id != m.paneID || msg.kind != m.paneKind {
			return m, nil // stale result from a pane the user already left
		}
		m.paneErr, m.paneReady, m.paneAt = msg.err, true, time.Now()
		m.paneLimited = msg.limited
		if msg.err != nil && m.paneElev && strings.Contains(msg.err.Error(), "password is required") {
			// sudo's cached credentials expired: fall back and offer to re-authenticate
			m.sudoReady, m.paneElev, m.paneLimited, m.paneDeclined = false, false, true, false
			m.paneErr = nil
			m.vp.SetContent("The sudo session expired.")
			return m, nil
		}
		if msg.err == nil {
			m.vp.SetContent(msg.content)
			if msg.kind == "logs" {
				m.vp.GotoBottom()
			} else {
				m.vp.GotoTop()
			}
		}
		return m, nil

	case sudoDoneMsg:
		if msg.err != nil {
			m.paneErr = fmt.Errorf("sudo authentication failed: %w", msg.err)
			return m, nil
		}
		m.sudoReady, m.paneElev, m.paneReady = true, true, false
		return m, m.paneCmd()

	case tea.KeyMsg:
		if m.pane {
			return m.updatePane(msg)
		}
		if m.filtering {
			switch msg.String() {
			case "enter":
				m.filtering = false
				m.filter.Blur()
			case "esc":
				m.filtering = false
				m.filter.Blur()
				m.filter.SetValue("")
			default:
				var cmd tea.Cmd
				m.filter, cmd = m.filter.Update(msg)
				m.layout()
				return m, cmd
			}
			m.layout()
			return m, nil
		}
		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "tab", "right", "l":
			return m.switchTo((m.active + 1) % len(m.views))
		case "shift+tab", "left", "h":
			return m.switchTo((m.active + len(m.views) - 1) % len(m.views))
		case "1", "2", "3":
			return m.switchTo(int(msg.String()[0] - '1'))
		case "/":
			m.filtering = true
			m.filter.Focus()
			return m, textinput.Blink
		case "esc":
			m.filter.SetValue("")
			m.layout()
			return m, nil
		case "r":
			return m, fetchCmd(m.active, m.views[m.active])
		case "s":
			if m.active == 1 {
				next := map[string]string{"": srcExternal, srcExternal: srcPackage, srcPackage: srcRuntime, srcRuntime: ""}
				m.source = next[m.source]
				m.table.SetCursor(0)
				m.layout()
			}
			return m, nil
		case "enter", "d":
			return m.openPane("details")
		case "L":
			return m.openPane("logs")
		}
	}
	var cmd tea.Cmd
	m.table, cmd = m.table.Update(msg)
	return m, cmd
}

type sudoDoneMsg struct{ err error }

func (m model) paneCmd() tea.Cmd {
	view, scope, kind, id := m.paneTab, m.paneScope, m.paneKind, m.paneID
	proto, addr, elev := m.paneProto, m.paneAddr, m.paneElev
	return func() tea.Msg {
		var out string
		var limited bool
		var err error
		switch {
		case view == 0 && kind == "logs":
			out, err = dockerLogs(id)
		case view == 0:
			out, err = dockerDetails(id)
		case view == 1 && kind == "logs":
			out, limited, err = serviceLogs(id, scope, elev)
		case view == 1:
			out, err = serviceDetails(id, scope)
		default:
			out, limited, err = portDetails(id, proto, addr, elev)
		}
		return detailMsg{kind: kind, id: id, content: out, limited: limited, err: err}
	}
}

// openPane opens the details/logs pane for the selected Docker container.
func (m model) openPane(kind string) (tea.Model, tea.Cmd) {
	row := m.table.SelectedRow()
	if len(row) < 4 || (m.active == 2 && kind == "logs") {
		return m, nil // nothing selected, or ports have no logs
	}
	m.paneTab, m.paneScope = m.active, ""
	switch m.active {
	case 0: // docker: ID, NAME, ...
		m.paneID, m.paneName = row[0], row[1]
	case 1: // services: UNIT, SCOPE, ...
		m.paneID, m.paneName, m.paneScope = row[0], row[0], row[1]
	case 2: // ports: PROTO, LOCAL ADDRESS, PID, PROCESS
		m.paneID, m.paneName = row[2], row[3]+"  "+row[1]
		m.paneProto, m.paneAddr = row[0], row[1]
	}
	m.pane, m.paneKind = true, kind
	m.paneErr, m.paneReady = nil, false
	m.paneLimited, m.paneDeclined = false, false
	m.paneElev = m.sudoReady // reuse sudo if the user already authorised it this session
	m.vp.SetContent("")
	return m, m.paneCmd()
}

func (m model) updatePane(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q", "backspace":
		m.pane = false
		return m, nil
	case "ctrl+c":
		return m, tea.Quit
	case "d", "enter":
		if m.paneKind != "details" {
			m.paneKind, m.paneReady = "details", false
			return m, m.paneCmd()
		}
		return m, nil
	case "L", "l":
		if m.paneKind != "logs" && m.paneTab != 2 {
			m.paneKind, m.paneReady = "logs", false
			return m, m.paneCmd()
		}
		return m, nil
	case "r":
		m.paneReady = false
		return m, m.paneCmd()
	case "s":
		if !m.paneLimited || m.paneElev || isRoot() {
			return m, nil
		}
		if m.sudoReady {
			m.paneElev, m.paneReady = true, false
			return m, m.paneCmd()
		}
		// Hand the terminal to `sudo -v` so it can ask for the password, then resume.
		return m, tea.ExecProcess(exec.Command("sudo", "-v"), func(err error) tea.Msg { return sudoDoneMsg{err} })
	case "n":
		if m.paneLimited && !m.paneElev {
			m.paneDeclined = true
		}
		return m, nil
	}
	var cmd tea.Cmd
	m.vp, cmd = m.vp.Update(msg)
	return m, cmd
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (m model) paneView() string {
	label := func(name, key string, on bool) string {
		if on {
			return activeTab.Render(name)
		}
		return tabStyle.Render(name + " (" + key + ")")
	}
	idLabel := m.paneID
	if m.paneTab == 2 {
		idLabel = "pid " + m.paneID
	}
	head := titleStyle.Render(m.paneName) + "  " + dimStyle.Render(idLabel) + "  " +
		label("Details", "d", m.paneKind == "details")
	if m.paneTab != 2 {
		head += label("Logs", "L", m.paneKind == "logs")
	}

	if m.paneElev && m.paneTab != 0 {
		head += "  " + warnStyle.Render("[sudo]")
	}

	// Offer privilege escalation when this view is reduced for a normal user.
	banner := ""
	if m.paneLimited && !m.paneElev && !isRoot() {
		if m.paneDeclined {
			banner = dimStyle.Render("Viewing as a normal user. Press s to use sudo for more details.")
		} else {
			banner = warnStyle.Render("Access: normal user or sudo?") + "\n" +
				"Some details are hidden from a normal user. With root/sudo you can see more\n" +
				"(owning process, full journal).  " + warnStyle.Render("[s]") + " continue with sudo   " +
				warnStyle.Render("[n]") + " stay as normal user"
		}
	}
	vp := m.vp
	vp.Height = max(m.h-5-strings.Count(banner, "\n")-btoi(banner != ""), 3)

	body := vp.View()
	status := dimStyle.Render("loading…")
	switch {
	case m.paneErr != nil:
		body, status = "", errStyle.Render("error: "+m.paneErr.Error())
	case m.paneReady:
		status = dimStyle.Render(fmt.Sprintf("last refreshed at %s • %3.f%%", m.paneAt.Format("15:04:05"), m.vp.ScrollPercent()*100))
	}
	help := dimStyle.Render("↑↓/pgup/pgdn scroll • d details • L logs (last 500 lines, not for ports) • r refresh • esc back")
	parts := []string{head, "", body}
	if banner != "" {
		parts = append(parts, banner)
	}
	return strings.Join(append(parts, status, help), "\n")
}

func (m model) switchTo(i int) (tea.Model, tea.Cmd) {
	m.active = i
	m.table.SetCursor(0)
	m.layout()
	return m, nil
}

func (m model) View() string {
	if m.pane {
		return m.paneView()
	}
	var tabs []string
	for i, v := range m.views {
		label := fmt.Sprintf("%d %s (%d)", i+1, v.name, len(v.rows))
		if i == m.active {
			tabs = append(tabs, activeTab.Render(label))
		} else {
			tabs = append(tabs, tabStyle.Render(label))
		}
	}
	v := m.views[m.active]

	var status string
	switch {
	case v.err != nil:
		status = errStyle.Render("error: " + v.err.Error())
	case !v.updated.IsZero():
		status = dimStyle.Render("last refreshed at " + v.updated.Format("15:04:05"))
		if m.active == 1 {
			src := "all"
			if m.source != "" {
				src = m.source
			}
			status += dimStyle.Render(fmt.Sprintf(" • source: %s (%d shown)", src, len(m.table.Rows())))
		}
	default:
		status = dimStyle.Render("loading…")
	}

	filter := ""
	if m.filtering || m.filter.Value() != "" {
		filter = m.filter.View()
	}
	help := dimStyle.Render("tab/1-3 switch • s source (services) • enter details • L logs • ↑↓ move • / filter • esc clear • r refresh (manual only) • q quit")

	return strings.Join([]string{
		titleStyle.Render("bg-ser-tui") + " " + dimStyle.Render("["+whoami()+"]") + "  " + lipgloss.JoinHorizontal(lipgloss.Top, tabs...),
		"",
		m.table.View(),
		filter,
		status,
		help,
	}, "\n")
}

// version is set at build time: -ldflags "-X main.version=1.2.3".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "bg-ser-tui %s - browse Docker containers, systemd services and listening ports\n\n"+
			"Usage: bg-ser-tui [--version]\n\n"+
			"Keys: tab/1-3 switch tab, enter details, L logs, s source filter (services),\n"+
			"      / filter, r refresh, q quit\n", version)
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("bg-ser-tui", version)
		return
	}
	if _, err := tea.NewProgram(newModel(), tea.WithAltScreen()).Run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func whoami() string {
	if isRoot() {
		return "root"
	}
	return "normal user"
}
