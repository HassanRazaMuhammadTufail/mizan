package triage

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// The PII guard. Nothing personal may leave the bank in a prompt: the
// prompt is built from a typed struct (PromptData), and CheckPrompt proves
// the rendered text holds nothing else before any model is called. It
// fails closed: a prompt it cannot prove clean is not sent.

// ErrPromptGuard is returned by CheckPrompt.
var ErrPromptGuard = errors.New("triage: prompt failed the PII guard")

// Patterns of personal data that must never appear in a prompt or a
// stored rationale point.
var piiPatterns = map[string]*regexp.Regexp{
	"email":       regexp.MustCompile(`(?i)[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}`),
	"iban":        regexp.MustCompile(`\b[A-Z]{2}[0-9]{2}[A-Z0-9]{11,30}\b`),
	"emirates_id": regexp.MustCompile(`\b784[- ]?[0-9]{4}[- ]?[0-9]{7}[- ]?[0-9]\b`),
	"phone":       regexp.MustCompile(`\+[0-9][0-9 -]{7,}[0-9]`),
}

var digitRun = regexp.MustCompile(`[0-9][0-9 -]{11,22}[0-9]`)

// piiIn names the first personal-data pattern found in s, or "".
func piiIn(s string) string {
	for _, name := range []string{"email", "iban", "emirates_id", "phone"} {
		if piiPatterns[name].MatchString(s) {
			return name
		}
	}
	for _, run := range digitRun.FindAllString(s, -1) {
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, run)
		if len(digits) >= 13 && len(digits) <= 19 && luhn(digits) {
			return "card_number"
		}
	}
	return ""
}

func luhn(digits string) bool {
	sum, double := 0, false
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if double {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

// value kinds of the allow-list.
type kind int

const (
	kInt kind = iota
	kBool
	kTime
	kRule
	kRuleDesc
	kDirection
	kChannel
	kCurrency
	kRefC
	kRefE
	kRefX
	kRefP
	kRefCList
	kCurrencyList
	kObject
	kEvidenceList
)

// The allow-list: every key the data block may carry, per object, and the
// shape of its value. A key not listed, or a value of another shape, fails.
var (
	topKeys   = map[string]kind{"alert": kObject, "summary": kObject, "evidence": kEvidenceList}
	alertKeys = map[string]kind{"rule": kRule, "rule_description": kRuleDesc, "version": kInt,
		"window_start": kTime, "window_end": kTime, "lead_customer": kRefC, "customers": kRefCList,
		"evidence_total": kInt, "evidence_listed": kInt, "evidence_missing": kInt, "evidence_truncated": kBool}
	summaryKeys = map[string]kind{"in_count": kInt, "in_total_minor": kInt, "out_count": kInt,
		"out_total_minor": kInt, "min_amount_minor": kInt, "max_amount_minor": kInt, "currencies": kCurrencyList,
		"span_seconds": kInt, "distinct_counterparties": kInt, "distinct_payees": kInt}
	evidenceKeys = map[string]kind{"ref": kRefE, "customer": kRefC, "direction": kDirection, "channel": kChannel,
		"amount_minor": kInt, "currency": kCurrency, "occurred_at": kTime, "counterparty": kRefX, "payee": kRefP,
		"payee_age_seconds": kInt}
)

var (
	refPattern = map[kind]*regexp.Regexp{
		kRefC: regexp.MustCompile(`^C[1-9][0-9]{0,4}$`),
		kRefE: regexp.MustCompile(`^E[1-9][0-9]{0,4}$`),
		kRefX: regexp.MustCompile(`^X[1-9][0-9]{0,4}$`),
		kRefP: regexp.MustCompile(`^P[1-9][0-9]{0,4}$`),
	}
	intPattern      = regexp.MustCompile(`^-?[0-9]{1,19}$`)
	currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)
)

// minRawLen is the shortest raw identifier the substring check looks for:
// shorter ones collide with references and enum values. The allow-list is
// what keeps every raw id out; this check, over the data's string values
// (the fixed frame and keys are ours), is the second line.
const minRawLen = 8

// CheckPrompt proves p carries only allow-listed data: the system message
// is the fixed text, the user message is the fixed frame around one JSON
// block whose every key and value matches the allow-list, no raw
// identifier of the alert appears anywhere, and no personal-data pattern
// matches. The error names the rule broken, never the data.
func CheckPrompt(p Prompt) error {
	fail := func(format string, a ...any) error {
		return fmt.Errorf("%w: %s", ErrPromptGuard, fmt.Sprintf(format, a...))
	}
	if p.Request.System != SystemPrompt {
		return fail("system message is not the fixed instructions")
	}
	block, err := dataBlock(p.Request.User)
	if err != nil {
		return fail("%v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(block))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return fail("data block is not one JSON value")
	}
	top, ok := v.(map[string]any)
	if !ok {
		return fail("data block is not an object")
	}
	if err := checkObject(top, topKeys, "", ""); err != nil {
		return fail("%v", err)
	}
	var values []string
	stringValues(top, &values)
	for _, raw := range p.Raw {
		if len(raw) < minRawLen {
			continue
		}
		for _, v := range values {
			if strings.Contains(v, raw) {
				return fail("a raw identifier of the alert appears in the data")
			}
		}
	}
	if name := piiIn(p.Request.User); name != "" {
		return fail("pattern %s matched", name)
	}
	return nil
}

func checkObject(obj map[string]any, keys map[string]kind, path, rule string) error {
	if r, ok := obj["rule"].(string); ok {
		rule = r
	}
	for k, val := range obj {
		kd, ok := keys[k]
		if !ok {
			return fmt.Errorf("key %s%s is not allowed", path, k)
		}
		if err := checkValue(val, kd, path+k, rule); err != nil {
			return err
		}
	}
	return nil
}

func checkValue(val any, kd kind, path, rule string) error {
	bad := func() error { return fmt.Errorf("value of %s has the wrong shape", path) }
	switch kd {
	case kObject:
		o, ok := val.(map[string]any)
		if !ok {
			return bad()
		}
		keys := map[string]map[string]kind{"alert": alertKeys, "summary": summaryKeys}[path]
		if keys == nil {
			return bad()
		}
		return checkObject(o, keys, path+".", rule)
	case kEvidenceList:
		arr, ok := val.([]any)
		if !ok && val != nil {
			return bad()
		}
		for i, item := range arr {
			o, ok := item.(map[string]any)
			if !ok {
				return bad()
			}
			if err := checkObject(o, evidenceKeys, fmt.Sprintf("%s[%d].", path, i), rule); err != nil {
				return err
			}
		}
		return nil
	case kRefCList, kCurrencyList:
		arr, ok := val.([]any)
		if !ok && val != nil {
			return bad()
		}
		inner := kRefC
		if kd == kCurrencyList {
			inner = kCurrency
		}
		for _, item := range arr {
			if err := checkValue(item, inner, path+"[]", rule); err != nil {
				return err
			}
		}
		return nil
	case kInt:
		n, ok := val.(json.Number)
		if !ok || !intPattern.MatchString(n.String()) {
			return bad()
		}
		return nil
	case kBool:
		if _, ok := val.(bool); !ok {
			return bad()
		}
		return nil
	}
	s, ok := val.(string)
	if !ok {
		return bad()
	}
	switch kd {
	case kTime:
		if _, err := time.Parse(time.RFC3339Nano, s); err != nil || !strings.HasSuffix(s, "Z") {
			return bad()
		}
	case kRule:
		if _, ok := ruleDescriptions[s]; !ok {
			return bad()
		}
	case kRuleDesc:
		if d, ok := ruleDescriptions[rule]; !ok || s != d {
			return bad()
		}
	case kDirection:
		if s != "in" && s != "out" {
			return bad()
		}
	case kChannel:
		if s != "transfer" && s != "payroll" && s != "card" {
			return bad()
		}
	case kCurrency:
		if !currencyPattern.MatchString(s) {
			return bad()
		}
	case kRefC, kRefE, kRefX, kRefP:
		if !refPattern[kd].MatchString(s) {
			return bad()
		}
	default:
		return bad()
	}
	return nil
}

func stringValues(v any, out *[]string) {
	switch t := v.(type) {
	case string:
		*out = append(*out, t)
	case []any:
		for _, x := range t {
			stringValues(x, out)
		}
	case map[string]any:
		for _, x := range t {
			stringValues(x, out)
		}
	}
}
