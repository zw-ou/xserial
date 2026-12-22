package linetime

import (
	"bytes"
	"fmt"
	"io"
	"time"

	"github.com/ZhiWei-Ou/xserial/internal/iox"
)

type Writer struct {
	dst       io.Writer
	format    string
	now       func() time.Time
	lineStart bool
}

func NewWriter(dst io.Writer, format string) *Writer {
	return &Writer{
		dst:       dst,
		format:    format,
		now:       time.Now,
		lineStart: true,
	}
}

func (w *Writer) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		if w.lineStart {
			prefix := fmt.Sprintf("[%s] ", w.now().Format(w.format))
			if err := iox.WriteFull(w.dst, []byte(prefix)); err != nil {
				return written, err
			}
			w.lineStart = false
		}

		lineEnd := bytes.IndexByte(data, '\n')
		if lineEnd < 0 {
			if err := iox.WriteFull(w.dst, data); err != nil {
				return written, err
			}
			return written + len(data), nil
		}

		lineEnd++
		if err := iox.WriteFull(w.dst, data[:lineEnd]); err != nil {
			return written, err
		}
		written += lineEnd
		data = data[lineEnd:]
		w.lineStart = true
	}
	return written, nil
}
