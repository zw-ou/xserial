package terminal

import (
	"errors"
	"os"
	"sync"

	"golang.org/x/term"
)

// Terminal abstracts raw terminal mode entry and restoration.
type Terminal interface {
	MakeRaw() error
	Restore() error
}

// OSTerminal manages raw mode state for an underlying OS file descriptor.
type OSTerminal struct {
	file     *os.File
	oldState *term.State
	mu       sync.Mutex
}

// NewOSTerminal constructs an OSTerminal for file.
func NewOSTerminal(file *os.File) *OSTerminal {
	return &OSTerminal{file: file}
}

func (t *OSTerminal) MakeRaw() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.file == nil {
		return errors.New("terminal file is nil")
	}
	oldState, err := term.MakeRaw(int(t.file.Fd()))
	if err != nil {
		return err
	}
	t.oldState = oldState
	return nil
}

func (t *OSTerminal) Restore() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.oldState == nil {
		return nil
	}
	if t.file == nil {
		t.oldState = nil
		return errors.New("terminal file is nil")
	}
	err := term.Restore(int(t.file.Fd()), t.oldState)
	t.oldState = nil
	return err
}
