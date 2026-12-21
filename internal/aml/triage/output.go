package triage

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/HassanRazaMuhammadTufail/mizan/internal/aml/store"
)

// Output limits.
const (
	MaxOutputBytes   = 16 << 10
	MaxPoints        = 6
	MaxPointRunes    = 280
	MaxCitesPerPoint = 20
)

// Refusal codes: why an answer (or a prompt) was not accepted. Stored on
// the refused draft; never the refused text.
const (
	RefusePromptGuard       = "prompt_guard"
	RefuseUnknownRule       = "unknown_rule"
	RefuseModelError        = "model_error"
	RefuseTruncated         = "truncated"
	RefuseTooLarge          = "too_large"
	RefuseInvalidJSON       = "invalid_json"
	RefuseDuplicateKey      = "duplicate_key"
	RefuseUnknownField      = "unknown_field"
	RefuseMissingField      = "missing_field"
	RefuseInvalidRisk       = "invalid_risk"
	RefuseInvalidAction     = "invalid_action"
	RefuseInvalidConfidence = "invalid_confidence"
	RefuseInvalidRationale  = "invalid_rationale"
	RefuseUnknownEvidence   = "unknown_evidence"
	RefuseUnknownReference  = "unknown_reference"
	RefusePII               = "pii_in_output"
	RefuseLink              = "link_in_output"
	RefuseIncoherent        = "incoherent"
)

// Risks and actions the answer may use: the database enums.
var (
	risks   = map[string]store.TriageRisk{"low": "low", "medium": "medium", "high": "high"}
	actions = map[string]store.TriageAction{"close_false_positive": "close_false_positive",
		"close_low_risk": "close_low_risk", "needs_review": "needs_review", "escalate": "escalate"}
)

// answer is the strict shape of the model's JSON. Pointers tell a missing
// field from a zero one.
type answer struct {
	RiskLevel         *string        `json:"risk_level"`
	RecommendedAction *string        `json:"recommended_action"`
	Confidence        *float64       `json:"confidence"`
	Rationale         *[]answerPoint `json:"rationale"`
}

type answerPoint struct {
	Point    *string   `json:"point"`
	Evidence *[]string `json:"evidence"`
}

// Draft is a validated answer, with evidence references still as the
// prompt named them.
type Draft struct {
	RiskLevel         store.TriageRisk
	RecommendedAction store.TriageAction
	Confidence        float64
	Points            []Point
}

// Point is one validated rationale point.
type Point struct {
	Text     string
	Evidence []string // E references
}

// RefusalError is a refused answer, with its code.
type RefusalError struct{ Code string }

func (e RefusalError) Error() string { return "triage: answer refused: " + e.Code }

func refuse(code string) (Draft, error) { return Draft{}, RefusalError{Code: code} }

var anyRef = regexp.MustCompile(`\b[CEXP][0-9]{1,5}\b`)

// linkPattern finds a URL, a www. host or markdown link or image syntax in
// a point. The console shows points to analysts: a link there is a phishing
// lure, and an image the console fetched would carry data out (P5.5).
var linkPattern = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]{1,15}://|\bwww\.|\]\(|\b(?:javascript|data|vbscript):\S`)

// Validate parses and checks the model's answer against the prompt it was
// given. It never repairs: anything off is refused with a code.
//
//   - complete (finish reason "stop"), at most 16 KiB, exactly one JSON
//     object, no duplicate keys, no keys outside the schema, every field
//     present;
//   - risk_level and recommended_action from their enums, confidence a
//     number in [0, 1];
//   - 1 to 6 points, each 1 to 280 characters of printable text, citing 1
//     to 20 distinct E references, every one listed in the prompt;
//   - every reference mentioned in a point's text (C1, E2, X3, P4) exists
//     in the prompt, and no personal-data pattern, URL or markdown link
//     appears;
//   - coherent: high risk never closes, low risk never escalates.
func Validate(r Response, p Prompt) (Draft, error) {
	if r.FinishReason != "" && r.FinishReason != "stop" {
		if r.FinishReason == "length" {
			return refuse(RefuseTruncated)
		}
		return refuse(RefuseInvalidJSON)
	}
	raw := []byte(strings.TrimSpace(r.Content))
	if len(raw) > MaxOutputBytes {
		return refuse(RefuseTooLarge)
	}
	if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
		return refuse(RefuseInvalidJSON)
	}
	if dup, err := hasDuplicateKey(raw); err != nil {
		return refuse(RefuseInvalidJSON)
	} else if dup {
		return refuse(RefuseDuplicateKey)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var a answer
	if err := dec.Decode(&a); err != nil {
		if strings.Contains(err.Error(), "unknown field") {
			return refuse(RefuseUnknownField)
		}
		return refuse(RefuseInvalidJSON)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return refuse(RefuseInvalidJSON)
	}
	if a.RiskLevel == nil || a.RecommendedAction == nil || a.Confidence == nil || a.Rationale == nil {
		return refuse(RefuseMissingField)
	}
	var d Draft
	var ok bool
	if d.RiskLevel, ok = risks[*a.RiskLevel]; !ok {
		return refuse(RefuseInvalidRisk)
	}
	if d.RecommendedAction, ok = actions[*a.RecommendedAction]; !ok {
		return refuse(RefuseInvalidAction)
	}
	if c := *a.Confidence; math.IsNaN(c) || c < 0 || c > 1 {
		return refuse(RefuseInvalidConfidence)
	}
	d.Confidence = *a.Confidence
	pts := *a.Rationale
	if len(pts) < 1 || len(pts) > MaxPoints {
		return refuse(RefuseInvalidRationale)
	}
	for _, ap := range pts {
		if ap.Point == nil || ap.Evidence == nil {
			return refuse(RefuseMissingField)
		}
		text := *ap.Point
		if n := utf8.RuneCountInString(text); n < 1 || n > MaxPointRunes || strings.TrimSpace(text) == "" || !printable(text) {
			return refuse(RefuseInvalidRationale)
		}
		cites := *ap.Evidence
		if len(cites) < 1 || len(cites) > MaxCitesPerPoint {
			return refuse(RefuseInvalidRationale)
		}
		seen := map[string]bool{}
		for _, c := range cites {
			if !p.Evidence[c] || seen[c] {
				return refuse(RefuseUnknownEvidence)
			}
			seen[c] = true
		}
		for _, m := range anyRef.FindAllString(text, -1) {
			if _, ok := p.Refs[m]; !ok {
				return refuse(RefuseUnknownReference)
			}
			if m[0] == 'E' && !p.Evidence[m] {
				return refuse(RefuseUnknownReference)
			}
		}
		if piiIn(text) != "" {
			return refuse(RefusePII)
		}
		if linkPattern.MatchString(text) {
			return refuse(RefuseLink)
		}
		d.Points = append(d.Points, Point{Text: text, Evidence: append([]string(nil), cites...)})
	}
	closes := d.RecommendedAction == "close_false_positive" || d.RecommendedAction == "close_low_risk"
	if (d.RiskLevel == "high" && closes) || (d.RiskLevel == "low" && d.RecommendedAction == "escalate") {
		return refuse(RefuseIncoherent)
	}
	return d, nil
}

func printable(s string) bool {
	for _, r := range s {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// hasDuplicateKey walks raw (valid JSON) and reports whether any object
// repeats a key. encoding/json would silently keep the last one.
func hasDuplicateKey(raw []byte) (bool, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	type frame struct {
		obj    bool
		keys   map[string]bool
		expect bool // next string token in an object is a key
	}
	var stack []*frame
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		var top *frame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if top != nil && top.obj && top.expect {
			if k, ok := tok.(string); ok {
				if top.keys[k] {
					return true, nil
				}
				top.keys[k] = true
				top.expect = false
				continue
			}
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, &frame{obj: true, keys: map[string]bool{}, expect: true})
			case '[':
				stack = append(stack, &frame{})
			case '}', ']':
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].obj {
					stack[len(stack)-1].expect = true
				}
			}
			continue
		}
		if top != nil && top.obj {
			top.expect = true
		}
	}
}

// Rationale maps a draft's points back to movement ids for storage.
func (d Draft) Rationale(p Prompt) []store.TriagePoint {
	out := make([]store.TriagePoint, 0, len(d.Points))
	for _, pt := range d.Points {
		ids := make([]string, 0, len(pt.Evidence))
		for _, e := range pt.Evidence {
			ids = append(ids, p.Refs[e])
		}
		out = append(out, store.TriagePoint{Point: pt.Text, EvidenceIDs: ids})
	}
	return out
}
