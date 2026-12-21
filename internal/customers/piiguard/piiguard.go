// Package piiguard checks that what leaves the customers service in an event
// carries ids and codes only, never personal data (README: "personal data
// only here, masked in logs and events"; docs/design/customers.md, "PII
// protection").
//
// The outbox (P4.3) is not wired yet. The rule it must follow: an event
// payload names customers, records and accounts by id, and states codes,
// amounts and times; it never carries a name, date of birth, nationality,
// mobile, email, Emirates ID, IBAN or address, not even masked. A consumer
// that needs one asks the customers service, which audits the read. P4.3's
// tests run every customers event type through CheckMessage (or CheckJSON for
// a JSON payload) with test data filled in, and the build fails on the first
// field that breaks the rule.
package piiguard

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// forbiddenTokens are field-name words that mean personal data. A field
// name is split on '_' (and camel case in JSON) and refused if any word is
// one of these, so "full_name", "full_name_masked", "payee_iban" and
// "mobileNumber" are all refused while "customer_id" is not.
var forbiddenTokens = map[string]bool{
	"name": true, "names": true, "mobile": true, "phone": true, "msisdn": true, "email": true,
	"iban": true, "dob": true, "birth": true, "nationality": true, "address": true,
	"passport": true, "emirates": true, "eid": true, "pii": true,
}

// Shapes of personal data in a string value, whatever the field is called.
var valueShapes = []struct {
	what string
	re   *regexp.Regexp
}{
	{"an email address", regexp.MustCompile(`[^@\s]+@[^@\s]+\.[A-Za-z]{2,}`)},
	{"a phone number", regexp.MustCompile(`\+[1-9][0-9]{7,14}`)},
	{"an Emirates ID number", regexp.MustCompile(`784[- ]?[0-9]{4}[- ]?[0-9]{7}[- ]?[0-9]`)},
	{"an IBAN", regexp.MustCompile(`\b[A-Z]{2}[0-9]{2}[A-Z0-9]{11,30}\b`)},
}

// CheckMessage returns an error naming the first field of m, at any depth,
// whose name means personal data or whose string value has the shape of an
// email address, phone number, Emirates ID number or IBAN. Only populated
// fields are checked, so fill every field of a test event before calling it.
func CheckMessage(m proto.Message) error {
	return checkMessage(m.ProtoReflect(), string(m.ProtoReflect().Descriptor().FullName()))
}

func checkMessage(m protoreflect.Message, path string) error {
	var err error
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		p := path + "." + string(fd.Name())
		if bad := badName(string(fd.Name())); bad != "" {
			err = fmt.Errorf("piiguard: %s: field name means personal data (%q)", p, bad)
			return false
		}
		switch {
		case fd.IsList():
			l := v.List()
			for i := 0; i < l.Len() && err == nil; i++ {
				err = checkValue(fd, l.Get(i), fmt.Sprintf("%s[%d]", p, i))
			}
		case fd.IsMap():
			v.Map().Range(func(k protoreflect.MapKey, mv protoreflect.Value) bool {
				if bad := badName(k.String()); bad != "" {
					err = fmt.Errorf("piiguard: %s[%s]: key means personal data (%q)", p, k.String(), bad)
					return false
				}
				if e := checkString(k.String(), p+"{key}"); e != nil {
					err = e
					return false
				}
				err = checkValue(fd.MapValue(), mv, p+"["+k.String()+"]")
				return err == nil
			})
		default:
			err = checkValue(fd, v, p)
		}
		return err == nil
	})
	return err
}

func checkValue(fd protoreflect.FieldDescriptor, v protoreflect.Value, path string) error {
	switch fd.Kind() {
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return checkMessage(v.Message(), path)
	case protoreflect.StringKind:
		return checkString(v.String(), path)
	default:
		return nil
	}
}

func checkString(s, path string) error {
	for _, shape := range valueShapes {
		if shape.re.MatchString(s) {
			return fmt.Errorf("piiguard: %s: value has the shape of %s", path, shape.what)
		}
	}
	return nil
}

// CheckJSON is CheckMessage for a JSON payload: every object key at any
// depth and every string value.
func CheckJSON(payload []byte) error {
	var v any
	if err := json.Unmarshal(payload, &v); err != nil {
		return fmt.Errorf("piiguard: payload is not JSON: %w", err)
	}
	return checkJSON(v, "$")
}

func checkJSON(v any, path string) error {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := path + "." + k
			if bad := badName(k); bad != "" {
				return fmt.Errorf("piiguard: %s: key means personal data (%q)", p, bad)
			}
			if err := checkJSON(t[k], p); err != nil {
				return err
			}
		}
	case []any:
		for i, e := range t {
			if err := checkJSON(e, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case string:
		return checkString(t, path)
	}
	return nil
}

// badName returns the word of name that means personal data, or "".
func badName(name string) string {
	for _, w := range words(name) {
		if forbiddenTokens[w] {
			return w
		}
	}
	return ""
}

// words splits snake_case, kebab-case and camelCase into lower-case words.
func words(name string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}
	prevLower := false
	for _, r := range name {
		switch {
		case r == '_' || r == '-' || r == '.':
			flush()
			prevLower = false
			continue
		case r >= 'A' && r <= 'Z' && prevLower:
			flush()
		}
		cur.WriteRune(r)
		prevLower = r >= 'a' && r <= 'z' || r >= '0' && r <= '9'
	}
	flush()
	return out
}

// Leaks returns the values found anywhere in haystack, compared
// case-insensitively. Tests use it on logs, audit rows and payloads with
// the test customers' data.
func Leaks(haystack string, values ...string) []string {
	h := strings.ToLower(haystack)
	var found []string
	for _, v := range values {
		if v != "" && strings.Contains(h, strings.ToLower(v)) {
			found = append(found, v)
		}
	}
	return found
}
