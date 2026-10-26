package mgcclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	sdkclient "github.com/MagaluCloud/mgc-sdk-go/client"
)

var ErrNotFound = errors.New("magalu: resource not found")

var ErrEmptyResponse = errors.New("magalu: empty response body")

var ErrIncompleteListing = errors.New("magalu: incomplete listing")

const maxRawMessage = 256

const redactedText = "[REDACTED]"

type APIError struct {
	StatusCode int
	Slug       string
	Message    string
}

func (e *APIError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "magalu api: status %d", e.StatusCode)
	if e.Slug != "" {
		fmt.Fprintf(&b, ", slug %q", e.Slug)
	}
	if e.Message != "" {
		fmt.Fprintf(&b, ": %s", e.Message)
	}
	return b.String()
}

func (e *APIError) Is(target error) bool {
	return target == ErrNotFound && e.StatusCode == 404
}

type exceptionModel struct {
	Slug    string `json:"slug"`
	Message string `json:"message"`
}

type redaction struct {
	secrets []string

	strict    bool
	fragments []string
	sources   []string
}

const (
	fragmentWindow   = 10
	maxStrictMessage = 1024
)

const redactedSlug = "redacted_slug"

func (r redaction) echoesUserData(s string) bool {
	return containsAny(s, r.fragments) || sharesRun(s, r.sources)
}

func translateError(op string, err error, r redaction) error {
	if err == nil {
		return nil
	}

	attempts := 0
	var retryErr *sdkclient.RetryError
	if errors.As(err, &retryErr) {
		attempts = retryErr.Retries
		err = retryErr.LastError
		if err == nil {
			return fmt.Errorf("%s: failed after %d attempts", op, attempts)
		}
	}

	var out error
	var httpErr *sdkclient.HTTPError
	if errors.As(err, &httpErr) {
		out = newAPIError(httpErr.StatusCode, httpErr.Body, r)
	} else {
		out = &sanitizedError{msg: redact(err.Error(), r.secrets), cause: unwrapSafe(err)}
	}

	if attempts > 1 {
		return fmt.Errorf("%s (after %d attempts): %w", op, attempts, out)
	}
	return fmt.Errorf("%s: %w", op, out)
}

func newAPIError(status int, body []byte, r redaction) *APIError {
	apiErr := &APIError{StatusCode: status}

	var em exceptionModel
	if json.Unmarshal(body, &em) == nil && (em.Slug != "" || em.Message != "") {
		apiErr.Slug = redact(em.Slug, r.secrets)
		apiErr.Message = redact(em.Message, r.secrets)
		if r.strict {
			if r.echoesUserData(apiErr.Message) {
				apiErr.Message = ""
			}
			if r.echoesUserData(apiErr.Slug) {
				apiErr.Slug = redactedSlug
			}
		}
		return apiErr
	}
	if r.strict {
		return apiErr
	}

	raw := strings.TrimSpace(redact(string(body), r.secrets))
	if len(raw) > maxRawMessage {
		raw = raw[:maxRawMessage] + "..."
	}
	apiErr.Message = raw
	return apiErr
}

type sanitizedError struct {
	msg   string
	cause error
}

func (e *sanitizedError) Error() string { return e.msg }

func (e *sanitizedError) Unwrap() error { return e.cause }

func unwrapSafe(err error) error {
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded, ErrEmptyResponse} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	return nil
}

func redact(s string, secrets []string) string {
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		for _, form := range secretForms(secret) {
			s = strings.ReplaceAll(s, form, redactedText)
		}
	}
	return s
}

func sharesRun(msg string, sources []string) bool {
	if len(sources) == 0 {
		return false
	}
	if len(msg) > maxStrictMessage {
		return true
	}
	for i := 0; i+fragmentWindow <= len(msg); i++ {
		if containsIn(sources, msg[i:i+fragmentWindow]) {
			return true
		}
	}
	return false
}

func containsIn(sources []string, s string) bool {
	for _, src := range sources {
		if strings.Contains(src, s) {
			return true
		}
	}
	return false
}

func containsAny(s string, fragments []string) bool {
	for _, f := range fragments {
		if f != "" && strings.Contains(s, f) {
			return true
		}
	}
	return false
}

func secretForms(secret string) []string {
	forms := escapedForms(nil, secret)
	if trimmed := strings.TrimSpace(secret); trimmed != "" && trimmed != secret {
		forms = escapedForms(forms, trimmed)
	}
	return forms
}

func escapedForms(forms []string, secret string) []string {
	forms = appendForm(forms, secret)
	if escaped, err := json.Marshal(secret); err == nil {
		forms = appendForm(forms, string(escaped[1:len(escaped)-1]))
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(secret); err == nil {
		s := strings.TrimSpace(buf.String())
		forms = appendForm(forms, s[1:len(s)-1])
	}
	return forms
}

func appendForm(forms []string, form string) []string {
	for _, f := range forms {
		if f == form {
			return forms
		}
	}
	forms = append(forms, form)

	for i := len(forms) - 1; i > 0 && len(forms[i]) > len(forms[i-1]); i-- {
		forms[i], forms[i-1] = forms[i-1], forms[i]
	}
	return forms
}
