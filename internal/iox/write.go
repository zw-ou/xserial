package iox

import "io"

// WriteFull writes the entire data slice to dst, looping over short writes
// until all bytes are written or an error occurs.
func WriteFull(dst io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := dst.Write(data)
		if n > 0 {
			data = data[n:]
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}
