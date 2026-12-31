package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/zw-ou/xserial/internal/capture"
	"github.com/zw-ou/xserial/internal/debugsession"
	"github.com/zw-ou/xserial/internal/hexdata"
	"github.com/zw-ou/xserial/internal/linetime"
	"github.com/zw-ou/xserial/internal/logging"
	session "github.com/zw-ou/xserial/internal/middleware"
	"github.com/zw-ou/xserial/internal/rawui"
	"github.com/zw-ou/xserial/internal/serialcfg"
	"github.com/zw-ou/xserial/internal/serialport"
	"github.com/zw-ou/xserial/internal/sessionmcp"
	"github.com/zw-ou/xserial/internal/terminal"
	serialtui "github.com/zw-ou/xserial/internal/tui"
	"github.com/zw-ou/xserial/internal/workbench"
)

type connOptions struct {
	stateDir      string
	port          string
	baud          int
	dataBits      int
	parity        string
	stopBits      string
	logPath       string
	timeFormat    string
	tui           bool
	hexdump       bool
	chopLongLines bool
	workbench     bool
	favoritesPath string
	framing       hexdata.FrameConfig
	recordPath    string
	prefixKey     byte
}

type connFlags struct {
	stateDir      string
	logPath       string
	showTime      bool
	useTUI        bool
	hexdump       bool
	chopLongLines bool
	workbench     bool
	favoritesPath string
	frameRule     string
	recordPath    string
	prefix        string
}

const (
	defaultConnBaud          = serialcfg.DefaultBaudRate
	defaultReceiveTimeFormat = "15:04:05.000"
)

func bindConnFlags(cmd *cobra.Command, flags *connFlags) {
	cmd.Flags().StringVar(&flags.stateDir, "state-dir", "", "private state directory for MCP session discovery")
	cmd.Flags().Bool("help", false, "help for xserial")
	cmd.Flags().BoolVarP(&flags.hexdump, "hexdump", "h", false, "display received bytes as a hex and ASCII dump")
	cmd.Flags().BoolVarP(&flags.chopLongLines, "chop-long-lines", "S", false, "truncate RawUI received lines to terminal width (no horizontal scrolling)")
	cmd.Flags().StringVar(&flags.logPath, "log", "", "append received bytes to file")
	cmd.Flags().BoolVarP(&flags.showTime, "time", "t", false, "prepend timestamps (HH:MM:SS.mmm) to received lines")
	cmd.Flags().BoolVar(&flags.useTUI, "TUI", false, "open the full-screen interface (Beta, unstable)")
	cmd.Flags().BoolVar(&flags.workbench, "workbench", false, "open the binary serial debugging workbench")
	cmd.Flags().StringVar(&flags.favoritesPath, "commands", "", "command favorites JSON file (default: user config directory)")
	cmd.Flags().StringVar(&flags.frameRule, "frame", "chunk", "RX framing: chunk, fixed:N, delimiter:HEX, length:OFFSET:WIDTH:OVERHEAD:le|be, modbus-read")
	cmd.Flags().StringVar(&flags.recordPath, "record", "", "record original RX/TX and connection events to a new .xsr file")
	cmd.Flags().StringVar(&flags.prefix, "prefix", "C-p", "RawUI prefix key for local commands, such as C-a")
	cmd.MarkFlagsMutuallyExclusive("chop-long-lines", "TUI")
	cmd.MarkFlagsMutuallyExclusive("chop-long-lines", "workbench")
	cmd.MarkFlagsMutuallyExclusive("prefix", "TUI")
	cmd.MarkFlagsMutuallyExclusive("prefix", "workbench")
	cmd.MarkFlagsMutuallyExclusive("hexdump", "TUI")
	cmd.MarkFlagsMutuallyExclusive("workbench", "TUI")
	cmd.MarkFlagsMutuallyExclusive("workbench", "hexdump")
}

func parseConnOptions(args []string, logPath string, showTime, useTUI bool) (connOptions, error) {
	cfg := serialcfg.Config{
		PortName: args[0],
		BaudRate: defaultConnBaud,
		DataBits: serialcfg.DefaultDataBits,
		Parity:   serialcfg.DefaultParity,
		StopBits: serialcfg.DefaultStopBits,
	}
	if len(args) > 1 {
		parsed, err := serialcfg.ParseSpec(args[1])
		if err != nil {
			return connOptions{}, err
		}
		parsed.PortName = args[0]
		cfg = parsed
	}

	opts := connOptions{
		port:     cfg.PortName,
		baud:     cfg.BaudRate,
		dataBits: cfg.DataBits,
		parity:   cfg.Parity,
		stopBits: cfg.StopBits,
		logPath:  logPath,
		tui:      useTUI,
	}
	if showTime {
		opts.timeFormat = defaultReceiveTimeFormat
	}
	return opts, nil
}

func (o connOptions) connectionConfig() session.ConnectionConfig {
	return session.ConnectionConfig{
		PortName: o.port,
		BaudRate: o.baud,
		DataBits: o.dataBits,
		Parity:   o.parity,
		StopBits: o.stopBits,
	}
}

func runConn(ctx context.Context, opts connOptions) (runErr error) {
	var favorites []workbench.Favorite
	if opts.workbench {
		var err error
		opts.favoritesPath, favorites, err = loadCommandFavorites(opts.favoritesPath)
		if err != nil {
			return err
		}
	}

	meter := &session.TrafficMeter{}
	var statusBar *rawui.StatusBar
	localOutput, deviceOutput := io.Writer(os.Stderr), io.Writer(os.Stdout)
	if !opts.tui && !opts.workbench {
		statusBar = rawui.NewStatusBar(os.Stdout, os.Stderr, meter.Traffic)
		localOutput, deviceOutput = statusBar.Local, statusBar.Output
	}
	logger := logging.New(localOutput)

	connectionConfig := opts.connectionConfig()
	openConnection := buildPortOpener()
	openPort := func() (session.SerialPort, error) { return openConnection(connectionConfig) }
	port, err := openPort()
	if err != nil {
		return fmt.Errorf("%s: %w", opts.port, err)
	}

	recordFile, recorder, journal, portWrapper, err := openCaptureJournal(opts.recordPath, connectionConfig)
	if err != nil {
		_ = port.Close()
		return err
	}
	if recordFile != nil {
		defer func() { runErr = errors.Join(runErr, recordFile.Close()) }()
	}

	receiveLogFile, receiveLog, err := openFormattedReceiveLog(opts.logPath, opts.timeFormat)
	if err != nil {
		_ = port.Close()
		return err
	}
	if receiveLogFile != nil {
		defer receiveLogFile.Close()
	}

	debug := debugsession.New(debugsession.Connection{})
	onClear := func() { debug.ClearHistory() }
	frontend := buildFrontend(opts, connectionConfig, favorites, deviceOutput, logger, statusBar, recorder, onClear)

	publication, publishErr := publishTerminal(ctx, opts.stateDir, debug)
	if publishErr != nil {
		logger.Warnf("MCP unavailable: %v", publishErr)
	}
	defer func() { runErr = errors.Join(runErr, closePublication(publication)) }()

	sessionCfg := session.Config{
		Connection:        connectionConfig,
		Port:              port,
		Reconnect:         openPort,
		ReconnectInterval: time.Second,
		OpenConnection:    openConnection,
		Frontend:          frontend,
		Observers:         []session.PortObserver{meter},
		PortWrapper:       portWrapper,
		Journal:           journal,
		ReceiveLog:        receiveLog,
		Logger:            nil,
	}
	sessionmcp.Wire(&sessionCfg, debug)
	return session.New(sessionCfg).Run(ctx)
}

func buildPortOpener() func(session.ConnectionConfig) (session.SerialPort, error) {
	return func(cfg session.ConnectionConfig) (session.SerialPort, error) {
		return serialport.Open(cfg.PortName, serialport.Config{
			BaudRate: cfg.BaudRate,
			DataBits: cfg.DataBits,
			Parity:   cfg.Parity,
			StopBits: cfg.StopBits,
		})
	}
}

func openCaptureJournal(path string, cfg session.ConnectionConfig) (*os.File, *capture.Writer, session.Journal, func(session.SerialPort) session.SerialPort, error) {
	file, recorder, err := openRecording(path, cfg)
	if err != nil || recorder == nil {
		return file, recorder, nil, nil, err
	}
	portWrapper := func(port session.SerialPort) session.SerialPort {
		return &capture.Port{ReadWriteCloser: port, Recorder: recorder}
	}
	return file, recorder, captureJournal{writer: recorder}, portWrapper, nil
}

func openFormattedReceiveLog(path, timeFormat string) (io.Closer, io.Writer, error) {
	file, err := openReceiveLog(path)
	if err != nil || file == nil {
		return nil, nil, err
	}
	var dst io.Writer = file
	if timeFormat != "" {
		dst = linetime.NewWriter(dst, timeFormat)
	}
	return file, dst, nil
}

func buildFrontend(
	opts connOptions,
	cfg session.ConnectionConfig,
	favorites []workbench.Favorite,
	deviceOutput io.Writer,
	logger *logging.Logger,
	statusBar *rawui.StatusBar,
	recorder *capture.Writer,
	onClear func(),
) session.Frontend {
	if opts.workbench {
		var markRecorder workbench.MarkRecorder
		if recorder != nil {
			markRecorder = recorder
		}
		return workbench.New(workbench.Config{
			Input:         os.Stdin,
			Output:        os.Stdout,
			Connection:    cfg,
			FavoritesPath: opts.favoritesPath,
			Favorites:     favorites,
			Framing:       opts.framing,
			Recorder:      markRecorder,
			OnClear:       onClear,
		})
	}
	if opts.tui {
		return serialtui.New(serialtui.Config{
			Input:      os.Stdin,
			Output:     os.Stdout,
			TimeFormat: opts.timeFormat,
			PortName:   opts.port,
			Baud:       opts.baud,
			DataBits:   opts.dataBits,
			Parity:     opts.parity,
			StopBits:   opts.stopBits,
			ListPorts:  listTUIPorts,
		})
	}
	return rawui.New(rawui.Config{
		Connection:    cfg,
		Terminal:      terminal.NewOSTerminal(os.Stdin),
		Hexdump:       opts.hexdump,
		ChopLongLines: opts.chopLongLines,
		Input:         os.Stdin,
		Output:        deviceOutput,
		StatusBar:     statusBar,
		PrefixKey:     opts.prefixKey,
		Local:         logger,
		Logger:        logger,
		TimeFormat:    opts.timeFormat,
		OnClear:       onClear,
	})
}

func listTUIPorts() ([]serialtui.PortOption, error) {
	ports, err := serialport.List(false)
	if err != nil {
		return nil, err
	}
	options := make([]serialtui.PortOption, 0, len(ports))
	for _, port := range ports {
		detail := strings.TrimSpace(strings.TrimPrefix(serialport.FormatInfo(port), port.Name))
		options = append(options, serialtui.PortOption{Name: port.Name, Detail: detail})
	}
	return options, nil
}

type captureJournal struct {
	writer *capture.Writer
}

func (j captureJournal) RecordLifecycle(kind string, err error, note string) error {
	record := capture.Record{Kind: kind, Note: note}
	if err != nil {
		record.Error = err.Error()
	}
	_, recordErr := j.writer.Append(record)
	return recordErr
}

func (j captureJournal) RecordTXStart(source string, data []byte) (uint64, error) {
	return j.writer.Append(capture.Record{Kind: "tx_request", Data: data, Note: source})
}

func (j captureJournal) RecordTXDone(requestID uint64, err error) error {
	record := capture.Record{Kind: "tx_complete", Request: requestID}
	if err != nil {
		record.Kind = "tx_failed"
		record.Error = err.Error()
	}
	_, recordErr := j.writer.Append(record)
	return recordErr
}

func openRecording(path string, cfg session.ConnectionConfig) (*os.File, *capture.Writer, error) {
	if path == "" {
		return nil, nil, nil
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("create recording %q: %w", path, err)
	}
	recorder, err := capture.NewWriter(file, capture.Header{Port: cfg.PortName, Baud: cfg.BaudRate, DataBits: cfg.DataBits, Parity: cfg.Parity, StopBits: cfg.StopBits})
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return file, recorder, nil
}

func loadCommandFavorites(path string) (string, []workbench.Favorite, error) {
	if path == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return "", nil, fmt.Errorf("locate command favorites: %w", err)
		}
		path = filepath.Join(dir, "xserial", "commands.json")
	}
	favorites, err := workbench.LoadFavorites(path)
	return path, favorites, err
}

func openReceiveLog(path string) (io.WriteCloser, error) {
	if path == "" {
		return nil, nil
	}

	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open receive log %q: %w", path, err)
	}
	return file, nil
}
