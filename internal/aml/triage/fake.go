package triage

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// Fake is a deterministic Model for tests and for running the stack
// without a provider (TRIAGE_MODEL=fake). With no Respond it answers from
// the prompt's own data: a draft that cites the first evidence events and
// scales the risk with the evidence count. It never touches the network.
type Fake struct {
	// Respond, when set, replaces the default answer.
	Respond func(r Request) (Response, error)

	mu    sync.Mutex
	calls []Request
}

// Name implements Model.
func (f *Fake) Name() string { return "fake" }

// Calls returns every request received, in order.
func (f *Fake) Calls() []Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Request(nil), f.calls...)
}

// Complete implements Model.
func (f *Fake) Complete(ctx context.Context, r Request) (Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, r)
	f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	if f.Respond != nil {
		return f.Respond(r)
	}
	return DefaultFakeAnswer(r)
}

// DefaultFakeAnswer is the Fake's answer built from the request's data
// block.
func DefaultFakeAnswer(r Request) (Response, error) {
	block, err := dataBlock(r.User)
	if err != nil {
		return Response{}, fmt.Errorf("%w: fake: %w", ErrRejected, err)
	}
	var d PromptData
	if err := json.Unmarshal(block, &d); err != nil {
		return Response{}, fmt.Errorf("%w: fake: %w", ErrRejected, err)
	}
	var cites []string
	for _, e := range d.Evidence {
		if len(cites) == 5 {
			break
		}
		cites = append(cites, e.Ref)
	}
	risk, action, conf := "low", "close_low_risk", 0.55
	switch n := d.Alert.EvidenceTotal; {
	case n >= 10:
		risk, action, conf = "high", "escalate", 0.8
	case n >= 4:
		risk, action, conf = "medium", "needs_review", 0.65
	}
	out := map[string]any{"risk_level": risk, "recommended_action": action, "confidence": conf,
		"rationale": []map[string]any{{
			"point": fmt.Sprintf("Rule %s matched %d events: %d in, %d out, over %d seconds; cited: %s.",
				d.Alert.Rule, d.Alert.EvidenceTotal, d.Summary.InCount, d.Summary.OutCount, d.Summary.SpanSeconds,
				strings.Join(cites, ", ")),
			"evidence": cites}}}
	b, err := json.Marshal(out)
	if err != nil {
		return Response{}, err
	}
	return Response{Content: string(b), FinishReason: "stop", Model: "fake",
		PromptTokens: len(r.System+r.User) / 4, CompletionTokens: len(b) / 4}, nil
}

// FakeAnswer returns a Respond func that always answers content.
func FakeAnswer(content string) func(Request) (Response, error) {
	return func(Request) (Response, error) {
		return Response{Content: content, FinishReason: "stop", Model: "fake", PromptTokens: 100, CompletionTokens: 50}, nil
	}
}
