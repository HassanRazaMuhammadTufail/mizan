package cardnet

import (
	"encoding/binary"
	"errors"
	"io"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/iso8583"
)

// ErrBadFrame means a frame header is empty or longer than an ISO 8583
// message can be.
var ErrBadFrame = errors.New("cardnet: bad frame length")

// WriteFrame writes one message preceded by its 2-byte big-endian length.
func WriteFrame(w io.Writer, msg []byte) error {
	if len(msg) == 0 || len(msg) > iso8583.MaxMessageSize {
		return ErrBadFrame
	}
	buf := make([]byte, 2+len(msg))
	binary.BigEndian.PutUint16(buf, uint16(len(msg))) //nolint:gosec // bounded by MaxMessageSize above
	copy(buf[2:], msg)
	_, err := w.Write(buf) // one write, so a frame is never split across records by this side
	return err
}

// ReadFrame reads one length-prefixed message. A length of zero or over
// iso8583.MaxMessageSize is refused before any body is read.
func ReadFrame(r io.Reader) ([]byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(hdr[:]))
	if n == 0 || n > iso8583.MaxMessageSize {
		return nil, ErrBadFrame
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}
