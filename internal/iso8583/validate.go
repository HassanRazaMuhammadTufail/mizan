package iso8583

import "strings"

func isDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func validChars(k kind, v string) bool {
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch k {
		case kN:
			if c < '0' || c > '9' {
				return false
			}
		case kAN:
			if (c < '0' || c > '9') && (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') {
				return false
			}
		case kANS:
			if c < 0x20 || c > 0x7e {
				return false
			}
		}
	}
	return true
}

// luhn reports whether the digit string has a valid Luhn check digit.
func luhn(s string) bool {
	sum, double := 0, false
	for i := len(s) - 1; i >= 0; i-- {
		d := int(s[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

func atoi2(s string) int { return int(s[0]-'0')*10 + int(s[1]-'0') }

var daysInMonth = [13]int{0, 31, 29, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}

func validMMDD(s string) bool { // len 4, digits
	m, d := atoi2(s[0:2]), atoi2(s[2:4])
	return m >= 1 && m <= 12 && d >= 1 && d <= daysInMonth[m]
}

func validHHMMSS(s string) bool { // len 6, digits
	return atoi2(s[0:2]) < 24 && atoi2(s[2:4]) < 60 && atoi2(s[4:6]) < 60
}

// validateValue checks a non-empty field value: length, characters and
// per-field rules. It returns a fixed reason, or "" if the value is fine.
func validateValue(sp *spec, v string) string {
	if sp.lk == fixed {
		if len(v) > sp.max || (sp.kind != kANS && len(v) != sp.max) {
			return "wrong length"
		}
		if len(v) == 0 {
			return "wrong length"
		}
	} else if len(v) == 0 || len(v) > sp.max {
		return "wrong length"
	}
	if !validChars(sp.kind, v) {
		return "invalid characters"
	}
	if sp.kind == kANS && strings.HasSuffix(v, " ") {
		return "trailing space"
	}
	switch sp.no {
	case 2:
		if len(v) < 12 {
			return "wrong length"
		}
		if !luhn(v) {
			return "failed check digit"
		}
	case 4:
		return ""
	case 7:
		if !validMMDD(v[:4]) || !validHHMMSS(v[4:]) {
			return "invalid date or time"
		}
	case 12:
		if !validHHMMSS(v) {
			return "invalid time"
		}
	case 13:
		if !validMMDD(v) {
			return "invalid date"
		}
	case 14:
		if m := atoi2(v[2:]); m < 1 || m > 12 {
			return "invalid expiry"
		}
	case 39:
		if strings.ToUpper(v) != v {
			return "invalid response code"
		}
	case 49:
		if _, ok := currencyExponent[v]; !ok {
			return "unsupported currency"
		}
	case 90:
		if _, ok := required[v[:4]]; !ok || v[:4] == MTIAuthResponse || v[:4] == MTIFinancialResp || v[:4] == MTIReversalResp {
			return "invalid original message type"
		}
		if !validMMDD(v[10:14]) || !validHHMMSS(v[14:20]) {
			return "invalid original date or time"
		}
	}
	return ""
}

// Validate checks the MTI, required fields per MTI, and every present value.
// It returns a *FieldError for the first problem, in field order.
func (m *Message) Validate() error {
	req, ok := required[m.MTI]
	if !ok {
		return fieldErr(0, "MTI", "unsupported message type")
	}
	need := make(map[int]bool, len(req))
	for _, n := range req {
		need[n] = true
	}
	for i := range fields {
		sp := &fields[i]
		v := sp.get(m)
		if v == "" {
			if need[sp.no] {
				return fieldErr(sp.no, sp.name, "required")
			}
			continue
		}
		if r := validateValue(sp, v); r != "" {
			return fieldErr(sp.no, sp.name, r)
		}
	}
	return nil
}

// NewOriginalData builds field 90 from the message being referenced: its MTI,
// STAN, transmission time and acquirer id, with a zero forwarding id.
func NewOriginalData(orig *Message) string {
	acq := orig.AcquirerID
	for len(acq) < 11 {
		acq = "0" + acq
	}
	return orig.MTI + orig.STAN + orig.TransmissionDateTime + acq + strings.Repeat("0", 11)
}
