package iox

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

func TestWriteFullHandlesShortWrites(t *testing.T) {
	writer := &shortWriter{limit: 2}
	if err := WriteFull(writer, []byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	if writer.String() != "abcdef" {
		t.Fatalf("output = %q", writer.String())
	}
}

func TestWriteFullReturnsErrShortWriteOnZeroProgress(t *testing.T) {
	err := WriteFull(zeroWriter{}, []byte("abc"))
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("err = %v, want %v", err, io.ErrShortWrite)
	}
}

func TestWriteFullPropagatesWriteError(t *testing.T) {
	want := errors.New("write failed")
	err := WriteFull(&errWriter{err: want}, []byte("abc"))
	if !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

type shortWriter struct {
	bytes.Buffer
	limit int
}

func (w *shortWriter) Write(data []byte) (int, error) {
	if len(data) > w.limit {
		data = data[:w.limit]
	}
	return w.Buffer.Write(data)
}

type zeroWriter struct{}

func (zeroWriter) Write([]byte) (int, error) { return 0, nil }

type errWriter struct{ err error }

func (w *errWriter) Write([]byte) (int, error) { return 0, w.err }
