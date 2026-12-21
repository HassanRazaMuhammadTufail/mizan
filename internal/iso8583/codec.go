package iso8583

import (
	"strconv"
	"strings"
)

const hexDigits = "0123456789ABCDEF"

// Encode validates m and returns its wire form.
func Encode(m *Message) ([]byte, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	var bm [16]byte // bits 1..128 -> bm[(n-1)/8] bit 7-((n-1)%8)
	var body strings.Builder
	for i := range fields {
		sp := &fields[i]
		v := sp.get(m)
		if v == "" {
			continue
		}
		bm[(sp.no-1)/8] |= 0x80 >> uint((sp.no-1)%8)
		if sp.lk == llvar {
			body.WriteString(strconv.Itoa(len(v)/10) + strconv.Itoa(len(v)%10))
		}
		body.WriteString(v)
		if sp.lk == fixed && len(v) < sp.max {
			body.WriteString(strings.Repeat(" ", sp.max-len(v)))
		}
	}
	secondary := false
	for _, b := range bm[8:] {
		if b != 0 {
			secondary = true
		}
	}
	n := 8
	if secondary {
		bm[0] |= 0x80
		n = 16
	}
	out := make([]byte, 0, 4+32+body.Len())
	out = append(out, m.MTI...)
	for _, b := range bm[:n] {
		out = append(out, hexDigits[b>>4], hexDigits[b&15])
	}
	out = append(out, body.String()...)
	return out, nil
}

// Decode parses one complete message. It never panics; malformed input gives
// a *FieldError, ErrTooLarge or ErrTrailingData, never containing input data.
// A message that decodes re-encodes to the same bytes.
func Decode(b []byte) (*Message, error) {
	if len(b) > MaxMessageSize {
		return nil, ErrTooLarge
	}
	if len(b) < 4 || !isDigits(string(b[:4])) {
		return nil, fieldErr(0, "MTI", "invalid")
	}
	m := &Message{MTI: string(b[:4])}
	if _, ok := required[m.MTI]; !ok {
		return nil, fieldErr(0, "MTI", "unsupported message type")
	}
	pos := 4
	var bm [16]byte
	readBitmap := func(dst []byte) error {
		if len(b)-pos < 16 {
			return fieldErr(1, "bitmap", "truncated")
		}
		for i := 0; i < 8; i++ {
			hi, lo := hexVal(b[pos+2*i]), hexVal(b[pos+2*i+1])
			if hi < 0 || lo < 0 {
				return fieldErr(1, "bitmap", "invalid")
			}
			dst[i] = byte(hi<<4 | lo) //nolint:gosec // hi, lo are 0..15
		}
		pos += 16
		return nil
	}
	if err := readBitmap(bm[:8]); err != nil {
		return nil, err
	}
	hasSecondary := bm[0]&0x80 != 0
	if hasSecondary {
		if err := readBitmap(bm[8:]); err != nil {
			return nil, err
		}
		var anyBit byte
		for _, x := range bm[8:] {
			anyBit |= x
		}
		if anyBit == 0 {
			return nil, fieldErr(1, "bitmap", "secondary bitmap is empty")
		}
	}
	for no := 2; no <= 128; no++ {
		if bm[(no-1)/8]&(0x80>>uint((no-1)%8)) == 0 {
			continue
		}
		sp := fieldByNo[no]
		if sp == nil {
			return nil, fieldErr(no, "unsupported field", "not supported")
		}
		n := sp.max
		if sp.lk == llvar {
			if len(b)-pos < 2 || !isDigits(string(b[pos:pos+2])) {
				return nil, fieldErr(no, sp.name, "invalid length")
			}
			n = atoi2(string(b[pos : pos+2]))
			pos += 2
			if n == 0 || n > sp.max {
				return nil, fieldErr(no, sp.name, "wrong length")
			}
		}
		if len(b)-pos < n {
			return nil, fieldErr(no, sp.name, "truncated")
		}
		v := string(b[pos : pos+n])
		pos += n
		if sp.lk == fixed && sp.kind == kANS {
			v = strings.TrimRight(v, " ")
			if v == "" {
				return nil, fieldErr(no, sp.name, "empty")
			}
		}
		if r := validateValue(sp, v); r != "" {
			return nil, fieldErr(no, sp.name, r)
		}
		sp.set(m, v)
	}
	if pos != len(b) {
		return nil, ErrTrailingData
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return m, nil
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1 // lower case is rejected so encoding is canonical
}
