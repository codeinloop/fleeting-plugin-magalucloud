package mgcclient

import (
	"fmt"
	"io"
)

// secret holds the API key behind a closure. fmt cannot dereference a func,
// so a struct holding a secret, printed with any verb and even where fmt
// cannot call methods (unexported fields), shows a func address at most;
// printed directly, every verb and JSON render it redacted (SEC-001, D-037).
type secret struct{ get func() string }

func newSecret(v string) *secret { return &secret{get: func() string { return v }} }

// value returns the secret itself, for the SDK client only.
func (s secret) value() string {
	if s.get == nil {
		return ""
	}
	return s.get()
}

// redact removes the secret from text.
func (s secret) redact(text string) string {
	return redact(text, []string{s.value()})
}

// Format implements fmt.Formatter for every verb.
func (s secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redactedText) }

// String implements fmt.Stringer.
func (s secret) String() string { return redactedText }

// GoString implements fmt.GoStringer.
func (s secret) GoString() string { return redactedText }

// MarshalJSON keeps the secret out of JSON logs.
func (s secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redactedText + `"`), nil }
