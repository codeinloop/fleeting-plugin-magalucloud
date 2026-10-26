package mgcclient

import (
	"fmt"
	"io"
)

type secret struct{ get func() string }

func newSecret(v string) *secret { return &secret{get: func() string { return v }} }

func (s secret) value() string {
	if s.get == nil {
		return ""
	}
	return s.get()
}

func (s secret) redact(text string) string {
	return redact(text, []string{s.value()})
}

func (s secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redactedText) }

func (s secret) String() string { return redactedText }

func (s secret) GoString() string { return redactedText }

func (s secret) MarshalJSON() ([]byte, error) { return []byte(`"` + redactedText + `"`), nil }
