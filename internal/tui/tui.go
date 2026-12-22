package tui

import (
	"context"
	"errors"
	"fmt"
	"image/color"
	"io"
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/ZhiWei-Ou/xserial/internal/middleware"
	"github.com/charmbracelet/x/ansi"
)

type Config struct {
	Input      io.Reader
	Output     io.Writer
	TimeFormat string
	PortName   string
	Baud       int
	Frame      string
	DataBits   int
	Parity     string
	StopBits   string
	ListPorts  func() ([]PortOption, error)
}

type PortOption struct {
	Name   string
	Detail string
}

type Frontend struct{ cfg Config }

func New(cfg Config) *Frontend { return &Frontend{cfg: cfg} }

func (f *Frontend) Run(ctx context.Context, endpoint middleware.Endpoint) error {
	if f.cfg.Input == nil {
		return errors.New("TUI input is nil")
	}
	if f.cfg.Output == nil {
		return errors.New("TUI output is nil")
	}
	m := newModel(endpoint, f.cfg)
	program := tea.NewProgram(m, tea.WithContext(ctx), tea.WithInput(f.cfg.Input), tea.WithOutput(f.cfg.Output))
	final, err := program.Run()
	if model, ok := final.(*model); ok && model.err != nil {
		return model.err
	}
	if err != nil && ctx.Err() == nil && !errors.Is(err, tea.ErrInterrupted) && !errors.Is(err, tea.ErrProgramKilled) {
		return err
	}
	return nil
}

type endpointEventMsg struct{ event middleware.Event }
type endpointClosedMsg struct{}
type terminalScrollMsg int
type terminalFocusMsg struct{}
type configurationOpenMsg struct {
	mode  configurationMode
	index int
}
type configurationClickMsg struct {
	mode  configurationMode
	index int
}
type sendResultMsg struct {
	data []byte
	err  error
}

type command struct {
	key     string
	label   string
	enabled func(*model) bool
	run     func(*model) tea.Cmd
}

var commands = []command{
	{label: "Clear terminal", run: func(m *model) tea.Cmd { m.clearTranscript(); return nil }},
	{key: "c", label: "Focus configuration", enabled: func(m *model) bool { return showSidebar(max(20, m.width)) }, run: func(m *model) tea.Cmd {
		m.focus, m.configurationFocusIndex = focusConfiguration, 0
		return nil
	}},
	{label: "Quit", run: func(m *model) tea.Cmd { m.endpoint.Quit(); return tea.Quit }},
}

type model struct {
	endpoint  middleware.Endpoint
	listPorts func() ([]PortOption, error)
	portName  string
	baud      int
	dataBits  int
	parity    string
	stopBits  string
	width     int
	height    int
	terminalScreen
	connected               bool
	palette                 bool
	paletteIndex            int
	status                  string
	scroll                  int
	rxBytes                 int64
	txBytes                 int64
	err                     error
	sendQueue               [][]byte
	sending                 bool
	configuration           configurationState
	focus                   focusTarget
	configurationFocusIndex int
}

func newModel(endpoint middleware.Endpoint, cfg Config) *model {
	dataBits, parity, stopBits := connectionFrame(cfg)
	return &model{
		endpoint: endpoint, listPorts: cfg.ListPorts, portName: cfg.PortName,
		baud: cfg.Baud, dataBits: dataBits, parity: parity, stopBits: stopBits,
		connected: true, status: "Ready",
		terminalScreen: newTerminalScreen(),
	}
}

func (m *model) Init() tea.Cmd { return waitEvent(m.endpoint.Events()) }

func waitEvent(events <-chan middleware.Event) tea.Cmd {
	return func() tea.Msg {
		event, ok := <-events
		if !ok {
			return endpointClosedMsg{}
		}
		return endpointEventMsg{event: event}
	}
}

func (m *model) Update(message tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := message.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clampScroll()
	case endpointClosedMsg:
		return m, tea.Quit
	case endpointEventMsg:
		m.handleEvent(msg.event)
		return m, waitEvent(m.endpoint.Events())
	case sendResultMsg:
		m.sending = false
		if msg.err != nil && !errors.Is(msg.err, middleware.ErrDisconnected) {
			m.status = fmt.Sprintf("Send failed: %v", msg.err)
		} else {
			if msg.err == nil {
				m.txBytes += int64(len(msg.data))
			}
		}
		return m, m.sendNext()
	case terminalScrollMsg:
		m.scroll += int(msg)
		m.clampScroll()
	case terminalFocusMsg:
		m.focus = focusTerminal
	case configurationOpenMsg:
		returnToConfiguration := m.focus == focusConfiguration
		command := m.openConfiguration(msg.mode)
		if msg.mode == configurationFrame {
			m.configuration.index = msg.index
		}
		if m.configuration.mode != configurationNone {
			m.configuration.returnToConfiguration = returnToConfiguration
		}
		return m, command
	case configurationClickMsg:
		return m, m.handleConfigurationClick(msg)
	case portsLoadedMsg:
		return m, m.handlePortsLoaded(msg)
	case refreshPortsMsg:
		if m.configuration.mode == configurationPort {
			return m, m.loadPorts()
		}
	case configurationAppliedMsg:
		m.handleConfigurationApplied(msg)
	case tea.KeyPressMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

func (m *model) handleEvent(event middleware.Event) {
	switch event := event.(type) {
	case middleware.Disconnected:
		m.connected = false
		m.sendQueue = nil
	case middleware.Reconnecting:
		m.connected = false
	case middleware.Reconnected:
		m.connected = true
	case middleware.Received:
		atBottom := m.scroll == 0
		before := len(m.visualLines(m.transcriptWidth()))
		m.appendTerminalData(event.Data)
		m.rxBytes += int64(len(event.Data))
		m.trimTranscript()
		if !atBottom {
			after := len(m.visualLines(m.transcriptWidth()))
			m.scroll += after - before
		}
		m.clampScroll()
	}
}

func (m *model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	key := msg.Keystroke()
	if m.configuration.mode != configurationNone {
		return m.handleConfigurationKey(msg)
	}
	if m.focus == focusConfiguration {
		return m.handleConfigurationFocusKey(key)
	}
	if key == "ctrl+p" {
		if m.palette {
			m.palette = false
			if m.connected {
				return m, m.queueSend([]byte{0x10})
			}
			return m, nil
		}
		m.palette = !m.palette
		m.paletteIndex = 0
		return m, nil
	}
	if m.palette {
		return m.handlePalette(key)
	}
	switch key {
	case "shift+pgup":
		m.scroll += max(1, m.transcriptHeight()-1)
		m.clampScroll()
		return m, nil
	case "shift+pgdown":
		m.scroll -= max(1, m.transcriptHeight()-1)
		if m.scroll < 0 {
			m.scroll = 0
		}
		return m, nil
	}
	if !m.connected {
		return m, nil
	}
	return m, m.queueSend(terminalKeyBytes(msg.Key()))
}

func (m *model) handlePalette(key string) (tea.Model, tea.Cmd) {
	for index, cmd := range commands {
		if cmd.key == key {
			m.paletteIndex = index
			return m.runPaletteCommand(cmd)
		}
	}
	key = navigationKey(key)
	switch key {
	case "esc", "q":
		m.palette = false
	case "up":
		m.paletteIndex = (m.paletteIndex - 1 + len(commands)) % len(commands)
	case "down":
		m.paletteIndex = (m.paletteIndex + 1) % len(commands)
	case "enter":
		return m.runPaletteCommand(commands[m.paletteIndex])
	}
	return m, nil
}

func (m *model) runPaletteCommand(cmd command) (tea.Model, tea.Cmd) {
	if cmd.enabled != nil && !cmd.enabled(m) {
		m.status = cmd.label + " is unavailable"
		return m, nil
	}
	m.palette = false
	return m, cmd.run(m)
}

func navigationKey(key string) string {
	switch key {
	case "h":
		return "left"
	case "j":
		return "down"
	case "k":
		return "up"
	case "l":
		return "right"
	default:
		return key
	}
}

func (m *model) clearTranscript() {
	m.terminalScreen.clear()
	m.scroll = 0
	m.status = "Terminal cleared"
}

func (m *model) queueSend(data []byte) tea.Cmd {
	if len(data) == 0 {
		return nil
	}
	m.sendQueue = append(m.sendQueue, append([]byte(nil), data...))
	return m.sendNext()
}

func (m *model) sendNext() tea.Cmd {
	if m.sending || len(m.sendQueue) == 0 {
		return nil
	}
	data := m.sendQueue[0]
	m.sendQueue = m.sendQueue[1:]
	m.sending = true
	return func() tea.Msg {
		err := m.endpoint.Send(context.Background(), data)
		return sendResultMsg{data: data, err: err}
	}
}

func terminalKeyBytes(key tea.Key) []byte {
	if key.Mod&tea.ModCtrl != 0 {
		code := unicode.ToLower(key.Code)
		if code >= 'a' && code <= 'z' {
			return withAlt(key.Mod, []byte{byte(code-'a') + 1})
		}
		switch code {
		case ' ', '@':
			return withAlt(key.Mod, []byte{0})
		case '[':
			return withAlt(key.Mod, []byte{0x1b})
		case '\\':
			return withAlt(key.Mod, []byte{0x1c})
		case ']':
			return withAlt(key.Mod, []byte{0x1d})
		case '^':
			return withAlt(key.Mod, []byte{0x1e})
		case '_':
			return withAlt(key.Mod, []byte{0x1f})
		}
	}

	if key.Text != "" {
		return withAlt(key.Mod, []byte(key.Text))
	}

	var data []byte
	switch key.Code {
	case tea.KeyEnter, tea.KeyKpEnter:
		data = []byte{'\r'}
	case tea.KeyTab:
		if key.Mod&tea.ModShift != 0 {
			data = []byte("\x1b[Z")
		} else {
			data = []byte{'\t'}
		}
	case tea.KeyBackspace:
		data = []byte{0x7f}
	case tea.KeyEscape:
		data = []byte{0x1b}
	case tea.KeyUp:
		data = []byte("\x1b[A")
	case tea.KeyDown:
		data = []byte("\x1b[B")
	case tea.KeyRight:
		data = []byte("\x1b[C")
	case tea.KeyLeft:
		data = []byte("\x1b[D")
	case tea.KeyHome:
		data = []byte("\x1b[H")
	case tea.KeyEnd:
		data = []byte("\x1b[F")
	case tea.KeyInsert:
		data = []byte("\x1b[2~")
	case tea.KeyDelete:
		data = []byte("\x1b[3~")
	case tea.KeyPgUp:
		data = []byte("\x1b[5~")
	case tea.KeyPgDown:
		data = []byte("\x1b[6~")
	}
	return withAlt(key.Mod, data)
}

func withAlt(mod tea.KeyMod, data []byte) []byte {
	if len(data) == 0 || mod&tea.ModAlt == 0 {
		return data
	}
	return append([]byte{0x1b}, data...)
}

func (m *model) View() tea.View {
	width, height := m.width, m.height
	if width < 20 {
		width = 20
	}
	if height < 12 {
		height = 12
	}
	bodyHeight := height - 1
	workbenchWidth := width
	if showSidebar(width) {
		workbenchWidth -= sidebarWidthFor(width) + 1
	}
	m.resizeTerminalScreen(max(1, workbenchWidth-4), max(1, bodyHeight-4))
	workbench := m.renderWorkbench(workbenchWidth, bodyHeight)
	body := workbench
	if showSidebar(width) {
		sidebar := m.renderSidebar(sidebarWidthFor(width), bodyHeight)
		body = lipgloss.JoinHorizontal(lipgloss.Top, sidebar, gapStyle.Render(" "), workbench)
	}
	footer := m.renderFooter(width)
	content := strings.Join([]string{body, fitLine(footer, width)}, "\n")
	var popup string
	if m.palette {
		popup = m.renderPalettePopup(min(52, max(28, width-8)))
	} else if m.configuration.mode != configurationNone {
		popup = m.renderConfigurationPopup(min(64, max(36, width-8)))
	}
	if popup != "" {
		popupWidth, popupHeight := lipgloss.Width(popup), lipgloss.Height(popup)
		canvas := lipgloss.NewCanvas(width, height)
		baseLayer := lipgloss.NewLayer(content)
		popupLayer := lipgloss.NewLayer(popup).
			X(max(0, (width-popupWidth)/2)).
			Y(max(0, (height-popupHeight)/2)).
			Z(1)
		canvas.Compose(lipgloss.NewCompositor(baseLayer, popupLayer))
		content = canvas.Render()
	}
	view := tea.NewView(content)
	view.AltScreen = true
	view.BackgroundColor = color.Black
	view.MouseMode = tea.MouseModeCellMotion
	view.WindowTitle = "xserial — " + m.portName
	if !m.palette && m.configuration.mode == configurationNone {
		workbenchX := 0
		if showSidebar(width) {
			workbenchX = sidebarWidthFor(width) + 1
		}
		view.OnMouse = mainMouseHandler(showSidebar(width), sidebarWidthFor(width), workbenchX, workbenchWidth, bodyHeight)
	} else if m.configuration.mode != configurationNone && popup != "" {
		popupWidth, popupHeight := lipgloss.Width(popup), lipgloss.Height(popup)
		portStart, _ := m.portWindow()
		view.OnMouse = configurationMouseHandler(
			m.configuration.mode,
			max(0, (width-popupWidth)/2),
			max(0, (height-popupHeight)/2),
			popupWidth,
			portStart,
			len(m.configuration.ports),
		)
	}
	if !m.palette && m.configuration.mode == configurationNone && m.focus == focusTerminal {
		if cursorX, cursorY, ok := m.terminalCursorPosition(workbenchWidth, bodyHeight); ok {
			workbenchX := 0
			if showSidebar(width) {
				workbenchX = sidebarWidthFor(width) + 1
			}
			view.Cursor = tea.NewCursor(workbenchX+2+cursorX, 3+cursorY)
			view.Cursor.Blink = false
		}
	}
	return view
}

func mainMouseHandler(sidebarVisible bool, sidebarWidth, workbenchX, workbenchWidth, bodyHeight int) func(tea.MouseMsg) tea.Cmd {
	return func(msg tea.MouseMsg) tea.Cmd {
		mouse := msg.Mouse()
		if _, ok := msg.(tea.MouseClickMsg); ok && mouse.Button == tea.MouseLeft && sidebarVisible && mouse.X < sidebarWidth {
			var mode configurationMode
			index := 0
			switch mouse.Y {
			case 3, 4:
				mode = configurationPort
			case 5, 6:
				mode = configurationBaud
			case 7, 8:
				mode = configurationFrame
			case 9, 10:
				mode, index = configurationFrame, 1
			case 11, 12:
				mode, index = configurationFrame, 2
			}
			if mode != configurationNone {
				return func() tea.Msg { return configurationOpenMsg{mode: mode, index: index} }
			}
		}
		if mouse.X < workbenchX || mouse.X >= workbenchX+workbenchWidth || mouse.Y < 3 || mouse.Y >= bodyHeight-1 {
			return nil
		}
		if _, ok := msg.(tea.MouseClickMsg); ok && mouse.Button == tea.MouseLeft {
			return func() tea.Msg { return terminalFocusMsg{} }
		}
		var delta terminalScrollMsg
		switch mouse.Button {
		case tea.MouseWheelUp:
			delta = 3
		case tea.MouseWheelDown:
			delta = -3
		default:
			return nil
		}
		return func() tea.Msg { return delta }
	}
}

func showSidebar(width int) bool { return width >= 60 }

func sidebarWidthFor(width int) int { return min(30, max(24, width/4)) }

func (m *model) renderSidebar(width, height int) string {
	rows := []string{
		sectionTitleStyle.Render("CONFIGURATION"),
		divider(width - 4),
	}
	rows = append(rows, m.renderSidebarField(0, "PORT", m.portName)...)
	rows = append(rows, m.renderSidebarField(1, "BAUD RATE", strconv.Itoa(m.baud))...)
	rows = append(rows, m.renderSidebarField(2, "DATA BITS", strconv.Itoa(m.dataBits))...)
	rows = append(rows, m.renderSidebarField(3, "PARITY", strings.ToUpper(m.parity))...)
	rows = append(rows, m.renderSidebarField(4, "STOP BITS", m.stopBits)...)
	content := strings.Join(rows, "\n")
	return sidebarStyle.Width(width).Height(height).Render(content)
}

func (m *model) renderSidebarField(index int, label, value string) []string {
	labelStyle := sidebarLabelStyle
	if m.focus == focusConfiguration && m.configurationFocusIndex == index && m.configuration.mode == configurationNone {
		labelStyle = sidebarFocusedLabelStyle
	}
	return []string{labelStyle.Render(label), sidebarValueStyle.Render(value)}
}

func (m *model) renderFooter(width int) string {
	if m.err != nil {
		return errorStyle.Width(width).Render(fitLine("  "+m.err.Error(), width))
	}
	connection := connectionStyle(m.connected).Render(m.connectionName())
	session := fieldValueStyle.Render(m.modeName()) +
		metaStyle.Render("  RX ") + fieldValueStyle.Render(formatBytes(m.rxBytes)) +
		metaStyle.Render("  TX ") + fieldValueStyle.Render(formatBytes(m.txBytes))
	status := metaStyle.Render(m.status)
	if m.focus == focusConfiguration && m.configuration.mode == configurationNone && !m.palette {
		hints := metaStyle.Render("j/k select  •  Enter edit  •  Esc/q terminal")
		content := "  " + connection + "  •  " + session + "  •  " + hints
		return footerStyle.Width(width).Render(fitLine(content, width))
	}
	hints := metaStyle.Render("Ctrl+P commands")
	content := "  " + connection + "  •  " + session + "  •  " + status + "  •  " + hints
	return footerStyle.Width(width).Render(fitLine(content, width))
}

func (m *model) renderWorkbench(width, height int) string {
	innerWidth := max(1, width-4)
	transcriptHeight := max(1, height-4)
	title := sectionTitleStyle.Render("TERMINAL")
	transcript := m.renderTranscript(innerWidth, transcriptHeight)
	content := strings.Join([]string{
		fitLine(title, innerWidth),
		divider(innerWidth),
		transcript,
	}, "\n")
	return workbenchStyle.Width(width).Height(height).Render(content)
}

func connectionStyle(connected bool) lipgloss.Style {
	if connected {
		return connectedStyle
	}
	return reconnectingStyle
}

func divider(width int) string {
	return dividerStyle.Render(strings.Repeat("─", max(1, width)))
}

func (m *model) modeName() string {
	return "Interactive"
}

func (m *model) connectionName() string {
	if m.connected {
		return "CONNECTED"
	}
	return "DISCONNECTED"
}

func (m *model) transcriptWidth() int {
	width := max(20, m.width)
	if showSidebar(width) {
		width -= sidebarWidthFor(width) + 1
	}
	return max(1, width-4)
}

func (m *model) transcriptHeight() int { return max(1, max(12, m.height)-5) }

func (m *model) renderTranscript(width, height int) string {
	return m.terminalScreen.render(width, height, m.scroll)
}

func (m *model) terminalCursorPosition(workbenchWidth, bodyHeight int) (x, y int, ok bool) {
	return m.terminalScreen.cursorPosition(max(1, workbenchWidth-4), max(1, bodyHeight-4), m.scroll)
}

func (m *model) renderPalettePopup(width int) string {
	rows := []string{sectionTitleStyle.Render("Command Palette")}
	for i, command := range commands {
		prefix := "  "
		if i == m.paletteIndex {
			prefix = "› "
		}
		label := command.label
		if command.key != "" {
			label = "[" + command.key + "] " + label
		}
		if command.enabled != nil && !command.enabled(m) {
			label += " (inactive)"
		}
		row := prefix + label
		if i == m.paletteIndex {
			row = paletteSelectionStyle.Render(row)
		} else if command.enabled != nil && !command.enabled(m) {
			row = metaStyle.Render(row)
		}
		rows = append(rows, row)
	}
	rows = append(rows, "", footerStyle.Render("↑/↓ or j/k select  •  Enter run  •  Esc/q close"))
	for i := range rows {
		rows[i] = fitLine(rows[i], width-4)
	}
	return paletteStyle.Width(width).Render(strings.Join(rows, "\n"))
}

func (m *model) clampScroll() {
	maximum := max(0, len(m.visualLines(m.transcriptWidth()))-m.transcriptHeight())
	if m.scroll > maximum {
		m.scroll = maximum
	}
	if m.scroll < 0 {
		m.scroll = 0
	}
}

func fitLine(line string, width int) string {
	if lipgloss.Width(line) > width {
		return ansi.Truncate(line, width, "")
	}
	return line
}

func formatBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	if n < 1024*1024 {
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
}

var (
	background               = lipgloss.Color("#000000")
	accent                   = lipgloss.Color("#D97757")
	accentBright             = lipgloss.Color("#E99578")
	green                    = lipgloss.Color("#34D399")
	muted                    = lipgloss.Color("#A8A29E")
	panelBorder              = accent
	red                      = lipgloss.Color("#FB7185")
	surface                  = background
	metaStyle                = lipgloss.NewStyle().Foreground(muted)
	valueStyle               = lipgloss.NewStyle().Foreground(accentBright).Bold(true)
	sectionTitleStyle        = lipgloss.NewStyle().Foreground(accentBright).Bold(true)
	sidebarLabelStyle        = lipgloss.NewStyle().Foreground(lipgloss.Color("#FFFFFF")).Bold(true)
	sidebarFocusedLabelStyle = lipgloss.NewStyle().Foreground(accentBright).Bold(true).Underline(true)
	sidebarValueStyle        = lipgloss.NewStyle().Foreground(green)
	fieldLabelStyle          = lipgloss.NewStyle().Foreground(muted).Bold(true)
	fieldValueStyle          = lipgloss.NewStyle().Foreground(lipgloss.Color("#F8FAFC"))
	connectedStyle           = lipgloss.NewStyle().Foreground(green).Bold(true)
	reconnectingStyle        = lipgloss.NewStyle().Foreground(red).Bold(true)
	dividerStyle             = lipgloss.NewStyle().Foreground(panelBorder)
	sidebarStyle             = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(panelBorder).Background(surface).Padding(0, 1)
	workbenchStyle           = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(panelBorder).Background(surface).Padding(0, 1)
	gapStyle                 = lipgloss.NewStyle().Background(background)
	inputBarStyle            = lipgloss.NewStyle().Background(surface)
	paletteStyle             = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(accent).Background(surface).Padding(1, 2)
	paletteSelectionStyle    = lipgloss.NewStyle().Foreground(accentBright).Bold(true)
	promptStyle              = lipgloss.NewStyle().Foreground(accentBright).Bold(true)
	footerStyle              = lipgloss.NewStyle().Foreground(muted).Background(background)
	errorStyle               = lipgloss.NewStyle().Foreground(red).Background(background).Bold(true)
)

var _ middleware.Frontend = (*Frontend)(nil)
