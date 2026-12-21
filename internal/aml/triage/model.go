// Package triage is the AML agent worker (P5.4, docs/design/aml-triage.md).
//
// It drafts an advisory triage of each alert for the analyst: a risk level,
// a few rationale points citing the alert's evidence, a recommended action
// from a fixed list and a confidence. A human decides; the worker never
// changes an alert.
//
// The pieces:
//
//   - Model: the language model behind an interface. DeepSeek (its
//     OpenAI-compatible chat completions API) is one adapter; Fake is the
//     deterministic stand-in for tests and local runs. Switching provider is
//     configuration only.
//   - BuildPrompt: an allow-listed, typed view of the alert. Every id is
//     replaced by an opaque reference local to the prompt (E1, C1, X1, P1);
//     only rule codes, amounts, times, counts and those references go out.
//     CheckPrompt proves it on the rendered text before any call.
//   - Validate: the model's answer is parsed strictly. Unknown or duplicate
//     fields, references not in the evidence, values outside the enums,
//     incoherent pairs and personal-data patterns are refused; a refused
//     answer is recorded as a refused draft and never applied.
//   - Worker: picks alerts whose current version has no draft, calls the
//     model with a timeout, retries with backoff, a circuit breaker and a
//     daily budget, and stores one draft per (alert, version).
package triage

import (
	"context"
	"errors"
)

// Request is one chat completion: the fixed system instructions and the
// user message carrying the delimited alert data.
type Request struct {
	System    string
	User      string
	MaxTokens int
}

// Response is the model's answer and what it cost.
type Response struct {
	Content          string
	FinishReason     string // "stop" when complete; "length" when cut off
	Model            string // the model that answered, as the provider names it
	PromptTokens     int
	CompletionTokens int
}

// Model is a language model provider.
type Model interface {
	// Name identifies the provider and model, for the draft's record
	// (for example "deepseek/deepseek-flash" or "fake").
	Name() string
	// Complete runs one request. A provider error that is worth retrying
	// (timeouts, rate limits, overload, 5xx) wraps ErrTransient; anything
	// else is permanent for this prompt.
	Complete(ctx context.Context, r Request) (Response, error)
}

// ErrTransient marks a model error worth retrying.
var ErrTransient = errors.New("triage: transient model error")

// Transient wraps err as ErrTransient.
func Transient(err error) error { return transientError{err} }

type transientError struct{ err error }

func (e transientError) Error() string { return e.err.Error() }
func (e transientError) Unwrap() []error {
	return []error{ErrTransient, e.err}
}
