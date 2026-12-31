package rawui

import (
	"os"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/zw-ou/xserial/internal/logging"
	"golang.org/x/term"
)

const (
	localInfoColor    = "#60A5FA"
	localMutedColor   = "#94A3B8"
	localWarningColor = "#FACC15"
)

func localTerminalEnabled() bool {
	return !strings.EqualFold(os.Getenv("TERM"), "dumb") && term.IsTerminal(int(os.Stderr.Fd()))
}

// Local UI output uses stderr, including when wrapped by the session logger.
func localColorsEnabled() bool {
	return os.Getenv("NO_COLOR") == "" && localTerminalEnabled()
}

func localColor(text, color string) string {
	if !localColorsEnabled() {
		return text
	}
	return lipgloss.NewStyle().Foreground(lipgloss.Color(color)).Render(text)
}

// localNote formats a transcript line as "xserial: <text>". GNU tools prefix
// their messages with the program name, which also sets them apart from device
// output.
func localNote(text string) string { return logging.Program + ": " + text }

// localError formats "xserial: <text>" with the program name in bold red, as
// the logger does for errors.
func localError(text string) string {
	prefix := logging.Program + ":"
	if localColorsEnabled() {
		prefix = "\x1b[1;31m" + prefix + "\x1b[0m"
	}
	return prefix + " " + text
}
