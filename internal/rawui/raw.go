package rawui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/muesli/cancelreader"
	"github.com/zw-ou/xserial/internal/iox"
	"github.com/zw-ou/xserial/internal/linetime"
	"github.com/zw-ou/xserial/internal/logging"
	session "github.com/zw-ou/xserial/internal/middleware"
	"github.com/zw-ou/xserial/internal/terminal"
	"golang.org/x/term"
)

const (
	DefaultPrefixKey    byte = 0x10
	highlightFlushDelay      = 25 * time.Millisecond
)

type Config struct {
	Connection    session.ConnectionConfig
	Terminal      terminal.Terminal
	Input         io.Reader
	Output        io.Writer
	Local         io.Writer
	PrefixKey     byte
	TimeFormat    string
	Hexdump       bool
	ChopLongLines bool
	StatusBar     *StatusBar
	Logger        *logging.Logger
	OnClear       func()
}

type Frontend struct {
	cfg Config
}

func New(cfg Config) *Frontend {
	if cfg.PrefixKey == 0 {
		cfg.PrefixKey = DefaultPrefixKey
	}
	return &Frontend{cfg: cfg}
}

type inputResult struct {
	b   byte
	err error
}

type inputState int

const (
	inputNormal inputState = iota
	inputAfterPrefix
	inputSearch
	inputYMODEMUploadPath
	inputYMODEMTransfer
	inputCancellingTransfer
)

type localAction int

const (
	actionHelp localAction = iota
	actionClear
	actionInfo
	actionSearch
	actionYMODEMUpload
	actionYMODEMDownload
	actionQuit
)

type localCommand struct {
	keys        string
	label       string
	description string
	action      localAction
}

var localCommands = []localCommand{
	{keys: "/", label: "/", description: "highlight matching output", action: actionSearch},
	{keys: "lL\x0c", label: "l", description: "clear screen and MCP history", action: actionClear},
	{keys: "iI", label: "i", description: "show connection configuration", action: actionInfo},
	{keys: "hH?", label: "h", description: "show this help", action: actionHelp},
	{keys: "\x15", label: "<C-u>", description: "upload file with YMODEM", action: actionYMODEMUpload},
	{keys: "\x04", label: "<C-d>", description: "download file with YMODEM", action: actionYMODEMDownload},
	{keys: "qQ", label: "q", description: "quit", action: actionQuit},
}

func (f *Frontend) Run(ctx context.Context, endpoint session.Endpoint) (runErr error) {
	if f.cfg.Terminal == nil {
		return errors.New("terminal is nil")
	}
	if f.cfg.Input == nil || f.cfg.Output == nil || f.cfg.Local == nil {
		return errors.New("raw frontend input/output is nil")
	}
	if err := f.cfg.Terminal.MakeRaw(); err != nil {
		return fmt.Errorf("enter raw mode: %w", err)
	}
	defer func() {
		if err := f.cfg.Terminal.Restore(); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("restore terminal: %w", err))
		}
	}()

	bar := f.cfg.StatusBar
	defer func() { runErr = errors.Join(runErr, bar.close()) }()
	if err := bar.start(f.cfg.Connection); err != nil {
		return fmt.Errorf("start status bar: %w", err)
	}
	var refresh <-chan time.Time
	if bar != nil && bar.size != nil {
		ticker := time.NewTicker(200 * time.Millisecond)
		defer ticker.Stop()
		refresh = ticker.C
	}

	reader, err := cancelreader.NewReader(f.cfg.Input)
	if err != nil {
		return fmt.Errorf("create cancelable input: %w", err)
	}
	defer reader.Close()
	go func() {
		<-ctx.Done()
		reader.Cancel()
	}()

	requests := make(chan struct{}, 1)
	input := make(chan inputResult, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		buf := []byte{0}
		for range requests {
			n, readErr := reader.Read(buf)
			result := inputResult{err: readErr}
			if n > 0 {
				result.b = buf[0]
			}
			select {
			case input <- result:
			case <-ctx.Done():
				return
			}
			if readErr != nil {
				return
			}
		}
	}()
	defer func() {
		reader.Cancel()
		close(requests)
		<-readerDone
	}()

	state := inputNormal
	ymodemMode := false
	var progress transferProgress
	defer progress.endLine(f.cfg.Local)
	var path pathPrompt
	var lastUploadPath string
	var search searchPrompt
	var activeSearchQuery string
	escapeTimer := time.NewTimer(time.Hour)
	escapeTimer.Stop()
	defer escapeTimer.Stop()
	highlightFlushTimer := time.NewTimer(time.Hour)
	highlightFlushTimer.Stop()
	defer highlightFlushTimer.Stop()
	cancelSelection := func() {
		ymodemMode = false
		state = inputNormal
		path.clearCandidates(f.cfg.Local)
		bar.update("", state)
		fmt.Fprint(f.cfg.Local, "\x1b[?2004l\r\n")
		printLocalLine(f.cfg.Local, localColor("File selection canceled", localWarningColor))
	}
	defer func() {
		if state == inputYMODEMUploadPath {
			path.clearCandidates(f.cfg.Local)
			fmt.Fprint(f.cfg.Local, "\x1b[?2004l")
		} else if state == inputSearch && !bar.isActive() {
			fmt.Fprint(f.cfg.Local, "\r\n")
		}
	}()
	requestRead := func() {
		select {
		case requests <- struct{}{}:
		case <-ctx.Done():
		default:
		}
	}
	requestRead()
	deviceOutput := f.cfg.Output
	if f.cfg.ChopLongLines {
		deviceOutput = chopTerminalOutput(deviceOutput)
	}
	chopped, _ := deviceOutput.(*chopWriter)
	highlighter := newHighlightWriter(deviceOutput)
	deviceOutput = highlighter
	if f.cfg.TimeFormat != "" {
		deviceOutput = linetime.NewWriter(deviceOutput, f.cfg.TimeFormat)
	}

	if f.cfg.Hexdump {
		deviceOutput = &hexWriter{dst: deviceOutput}
	}

	applySearchQuery := func(query string) error {
		highlightFlushTimer.Stop()
		return highlighter.SetQuery(query)
	}
	syncSearchBar := func() error {
		if state == inputSearch {
			return bar.setSearch(state, statusSearch{
				activeQuery: activeSearchQuery,
				input:       search.text(),
				cursor:      search.cursor,
			})
		}
		return bar.setSearch(state, statusSearch{activeQuery: activeSearchQuery})
	}
	renderLocalSearchPrompt := func() {
		fmt.Fprintf(f.cfg.Local, "\r\x1b[2K%s%s", localColor("Search (/): ", localInfoColor), search.text())
	}
	cancelSearch := func() error {
		escapeTimer.Stop()
		search.clearPending()
		state = inputNormal
		if err := syncSearchBar(); err != nil {
			return err
		}
		if !bar.isActive() {
			fmt.Fprint(f.cfg.Local, "\r\n")
			printLocalLine(f.cfg.Local, localColor("Search canceled", localWarningColor))
		}
		return nil
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-refresh:
			resized, err := bar.refresh()
			if err != nil {
				return fmt.Errorf("refresh status bar: %w", err)
			}
			if state == inputYMODEMUploadPath && (resized || path.width != bar.width || path.height != bar.height) {
				path.width, path.height = bar.width, bar.height
				path.render(f.cfg.Local)
			}
		case <-escapeTimer.C:
			if state == inputYMODEMUploadPath && len(path.pending) > 0 && path.pending[0] == 0x1b {
				if len(path.pending) == 1 && !path.paste {
					cancelSelection()
				}
				path.pending = nil
			} else if state == inputSearch && search.hasPendingBareEsc() {
				if err := cancelSearch(); err != nil {
					return err
				}
			}
		case <-highlightFlushTimer.C:
			if err := highlighter.Flush(); err != nil {
				return fmt.Errorf("flush highlighted output: %w", err)
			}
		case event, ok := <-endpoint.Events():
			if !ok {
				return nil
			}
			switch event := event.(type) {
			case session.Disconnected:
				bar.update("Disconnected", state)
			case session.Reconnecting:
				bar.update("Reconnecting", state)
			case session.Reconnected:
				chopped.resetLine()
				bar.update("Connected", state)
			case session.Received:
				if ymodemMode {
					continue
				}
				if err := iox.WriteFull(deviceOutput, event.Data); err != nil {
					return fmt.Errorf("write device output: %w", err)
				}
				if highlighter.HasPending() {
					highlightFlushTimer.Reset(highlightFlushDelay)
				} else {
					highlightFlushTimer.Stop()
				}
			case session.YMODEMProgress:
				progress.render(f.cfg.Local, event)
			case session.YMODEMFrameRetry:
				progress.endLine(f.cfg.Local)
				f.cfg.Logger.Warnf("YMODEM block %d: %s, attempt %d", event.Block, event.Reason, event.Attempt)
			case session.YMODEMBaudRate:
				progress.endLine(f.cfg.Local)
				if event.Err != nil {
					f.cfg.Logger.Errorf("cannot restore %d baud: %v", event.Configured, event.Err)
				} else {
					f.cfg.Logger.Warnf("YMODEM receiver at %d baud (configured %d)", event.BaudRate, event.Configured)
				}
			case session.YMODEMFinished:
				ymodemMode = false
				state = inputNormal
				bar.update("", state)
				progress.finish(f.cfg.Local, event)
				chopped.resetLine()
				requestRead()
			}
		case result := <-input:
			if result.err != nil {
				if errors.Is(result.err, cancelreader.ErrCanceled) || ctx.Err() != nil {
					return nil
				}
				endpoint.Quit()
				if errors.Is(result.err, io.EOF) {
					return nil
				}
				return result.err
			}

			switch state {
			case inputNormal:
				if result.b == f.cfg.PrefixKey {
					state = inputAfterPrefix
					if err := bar.setMode(state); err != nil {
						return err
					}
				} else if err := endpoint.Send(ctx, []byte{result.b}); err != nil && !errors.Is(err, session.ErrDisconnected) {
					return err
				}
			case inputAfterPrefix:
				state = inputNormal
				if err := bar.setMode(state); err != nil {
					return err
				}
				if result.b == f.cfg.PrefixKey {
					if err := endpoint.Send(ctx, []byte{f.cfg.PrefixKey}); err != nil && !errors.Is(err, session.ErrDisconnected) {
						return err
					}
				} else if command, ok := findLocalCommand(result.b); ok {
					if command.action != actionSearch || !bar.isActive() {
						// Local commands writing to the scroll region finish on a fresh display line.
						chopped.resetLine()
					}
					switch command.action {
					case actionSearch:
						search.reset()
						state = inputSearch
						if err := syncSearchBar(); err != nil {
							return err
						}
						if !bar.isActive() {
							fmt.Fprint(f.cfg.Local, "\r\n")
							renderLocalSearchPrompt()
						}
					case actionClear:
						highlightFlushTimer.Stop()
						highlighter.ResetDisplay()
						cleared, err := bar.clear()
						if err != nil {
							return fmt.Errorf("clear screen: %w", err)
						}
						if !cleared {
							if _, err := io.WriteString(f.cfg.Local, "\x1b[0m\x1b[2J\x1b[3J\x1b[H"); err != nil {
								return fmt.Errorf("clear screen: %w", err)
							}
						}
						if f.cfg.OnClear != nil {
							f.cfg.OnClear()
						}
					case actionInfo:
						cfg := f.cfg.Connection
						printLocalLine(f.cfg.Local, "")
						printLocalLine(f.cfg.Local, fmt.Sprintf("Port: %s  Baud: %d  Data bits: %d  Parity: %s  Stop bits: %s", cfg.PortName, cfg.BaudRate, cfg.DataBits, cfg.Parity, cfg.StopBits))
					case actionHelp:
						printHelp(f.cfg.Local)
					case actionYMODEMUpload:
						ymodemMode = true
						path = pathPrompt{line: []rune(lastUploadPath), cursor: len([]rune(lastUploadPath)), allSelected: lastUploadPath != ""}
						if file, ok := f.cfg.Input.(*os.File); ok {
							path.width, path.height, _ = term.GetSize(int(file.Fd()))
						}
						if bar != nil && bar.width > 0 && bar.height > 0 {
							path.width, path.height = bar.width, bar.height
						}
						state = inputYMODEMUploadPath
						bar.update("", state)
						fmt.Fprint(f.cfg.Local, "\r\n\x1b[?2004h")
						path.render(f.cfg.Local)
					case actionYMODEMDownload:
						progress = transferProgress{started: time.Now()}
						ymodemMode = true
						printLocalLine(f.cfg.Local, "")
						if err := endpoint.StartYMODEMDownload(ctx, "."); err != nil {
							ymodemMode = false
							printLocalLine(f.cfg.Local, localColor(fmt.Sprintf("YMODEM download failed: %v", err), localErrorColor))
						} else {
							state = inputYMODEMTransfer
							bar.update("", state)
							printLocalLine(f.cfg.Local, localColor("Waiting for sender (Esc to cancel)", localMutedColor))
						}
					case actionQuit:
						printLocalLine(f.cfg.Local, "")
						endpoint.Quit()
						return nil
					}
				} else {
					if err := endpoint.Send(ctx, []byte{f.cfg.PrefixKey, result.b}); err != nil && !errors.Is(err, session.ErrDisconnected) {
						return err
					}
				}
			case inputSearch:
				if search.hasPendingBareEsc() && result.b != '[' && result.b != 'O' {
					if err := cancelSearch(); err != nil {
						return err
					}
					if result.b == f.cfg.PrefixKey {
						state = inputAfterPrefix
						if err := bar.setMode(state); err != nil {
							return err
						}
					} else if err := endpoint.Send(ctx, []byte{result.b}); err != nil && !errors.Is(err, session.ErrDisconnected) {
						return err
					}
					requestRead()
					continue
				}
				res := search.feed(result.b)
				escapeTimer.Stop()
				if res.pendingEsc {
					escapeTimer.Reset(100 * time.Millisecond)
				}
				switch {
				case res.cancel:
					if err := cancelSearch(); err != nil {
						return err
					}
				case res.submit:
					activeSearchQuery = search.text()
					if err := applySearchQuery(activeSearchQuery); err != nil {
						return err
					}
					state = inputNormal
					if err := syncSearchBar(); err != nil {
						return err
					}
					if !bar.isActive() {
						fmt.Fprint(f.cfg.Local, "\r\n")
						if activeSearchQuery == "" {
							printLocalLine(f.cfg.Local, localColor("Highlight cleared", localMutedColor))
						} else {
							printLocalLine(f.cfg.Local, localColor(fmt.Sprintf("Highlight: %s", activeSearchQuery), localInfoColor))
						}
					}
				case !res.pendingEsc:
					if err := syncSearchBar(); err != nil {
						return err
					}
					if !bar.isActive() && res.changed {
						renderLocalSearchPrompt()
					}
				}
			case inputYMODEMUploadPath:
				// A bare Esc followed by ordinary input cancels selection, then lets that
				// next byte resume normal serial input. CSI/SS3 sequences stay local.
				if len(path.pending) == 1 && path.pending[0] == 0x1b && !path.paste && result.b != '[' && result.b != 'O' {
					escapeTimer.Stop()
					cancelSelection()
					if result.b == f.cfg.PrefixKey {
						state = inputAfterPrefix
						if err := bar.setMode(state); err != nil {
							return err
						}
					} else if err := endpoint.Send(ctx, []byte{result.b}); err != nil && !errors.Is(err, session.ErrDisconnected) {
						return err
					}
					requestRead()
					continue
				}
				submit, canceled := path.feed(result.b, f.cfg.Local)
				escapeTimer.Stop()
				if len(path.pending) > 0 && path.pending[0] == 0x1b {
					escapeTimer.Reset(100 * time.Millisecond)
				}
				if canceled {
					chopped.resetLine()
					cancelSelection()
				}
				if submit {
					name, err := inputPath(string(path.line))
					if err == nil && name == "" {
						cancelSelection()
						break
					}
					if err == nil {
						var info os.FileInfo
						info, err = os.Stat(name)
						if err == nil && !info.Mode().IsRegular() {
							err = fmt.Errorf("not a regular file: %s", name)
						}
					}
					if err == nil {
						progress = transferProgress{started: time.Now()}
						err = endpoint.StartYMODEMUpload(ctx, name)
					}
					printLocalLine(f.cfg.Local, "")
					if err != nil {
						printLocalLine(f.cfg.Local, localColor(fmt.Sprintf("YMODEM upload failed: %v", err), localErrorColor))
						path.render(f.cfg.Local)
					} else {
						lastUploadPath = string(path.line)
						fmt.Fprint(f.cfg.Local, "\x1b[?2004l")
						state = inputYMODEMTransfer
						bar.update("", state)
						printLocalLine(f.cfg.Local, localColor("Waiting for receiver (Esc to cancel)", localMutedColor))
					}
				}
			case inputYMODEMTransfer:
				if result.b == 0x1b {
					endpoint.CancelTransfer()
					state = inputCancellingTransfer
					bar.update("", state)
					progress.endLine(f.cfg.Local)
					printLocalLine(f.cfg.Local, localColor("\rCanceling transfer", localWarningColor))
				}
			case inputCancellingTransfer:
			}
			if state != inputCancellingTransfer {
				requestRead()
			}
		}
	}
}

func printHelp(w io.Writer) {
	printLocalLine(w, "")
	printLocalLine(w, "Commands:")
	for _, command := range localCommands {
		printLocalLine(w, fmt.Sprintf("  <C-p> %-8s %s", command.label, command.description))
	}
	printLocalLine(w, "  <C-p> <C-p>    send <C-p>")
	printLocalLine(w, "  Esc            cancel search, file selection, or transfer")
	printLocalLine(w, "  <C-c>          clear search keyword or upload path during input")
	printLocalLine(w, "  Tab / ↑↓       complete or select upload path")
}

func formatYMODEMResult(event session.YMODEMFinished) string {
	action := "Sent"
	if event.Direction == "download" {
		action = "Received"
	}
	name := filepath.Base(event.Path)
	result := fmt.Sprintf("✓ %s %s  ·  %s  ·  CRC32 %08x", action, name, transferSize(float64(event.Bytes)), event.CRC32)
	if event.RetriedFrames > 0 {
		result += fmt.Sprintf("  ·  %d retries", event.RetriedFrames)
	}
	return result
}

func findLocalCommand(key byte) (localCommand, bool) {
	for _, command := range localCommands {
		if strings.IndexByte(command.keys, key) >= 0 {
			return command, true
		}
	}
	return localCommand{}, false
}

func printLocalLine(w io.Writer, line string) { fmt.Fprintf(w, "%s\r\n", line) }

var _ session.Frontend = (*Frontend)(nil)
