package protocol

import (
	"errors"
	"fmt"
	"io"

	"github.com/Deln0r/ygo/internal/lib0"
)

// ErrTooLarge is returned by ReadRecord for a record longer than its limit.
var ErrTooLarge = errors.New("protocol: record too large")

// WriteRecord writes msg to a byte stream as one record: its length as a
// varuint, then msg. A stream (TCP, a pipe, stdio) has no message
// boundaries of its own; ReadRecord reads the record back whole.
func WriteRecord(w io.Writer, msg []byte) error {
	buf := lib0.WriteVarUint(make([]byte, 0, len(msg)+10), uint64(len(msg)))
	_, err := w.Write(append(buf, msg...))
	return err
}

// RecordReader is what ReadRecord reads from; a *bufio.Reader is one.
type RecordReader interface {
	io.Reader
	io.ByteReader
}

// ReadRecord reads one record written by WriteRecord. A record longer than
// limit bytes is refused with ErrTooLarge before any of it is read. At the
// end of the stream between records it returns io.EOF; inside a record,
// io.ErrUnexpectedEOF.
func ReadRecord(r RecordReader, limit int) ([]byte, error) {
	var size uint64
	for i, shift := 0, uint(0); ; i, shift = i+1, shift+7 {
		b, err := r.ReadByte()
		if err != nil {
			if err == io.EOF && i > 0 {
				err = io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if i == 9 && b > 1 {
			return nil, fmt.Errorf("%w: record length overflows", ErrMalformed)
		}
		size |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			break
		}
	}
	if limit < 0 || size > uint64(limit) {
		return nil, fmt.Errorf("%w: %d bytes, limit %d", ErrTooLarge, size, limit)
	}
	msg := make([]byte, size)
	if _, err := io.ReadFull(r, msg); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	return msg, nil
}
