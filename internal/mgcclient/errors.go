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

// ErrNotFound is matched (errors.Is) by every error caused by an HTTP 404 on
// a get, delete or init-logs call (REQ-005, REQ-008, FACT-A3).
var ErrNotFound = errors.New("magalu: resource not found")

// ErrEmptyResponse is returned when the API answers 204 No Content to a read
// or a create, which need a body (REL-001). Without this guard SDK v1.21.1
// either dereferences a nil result (Create, PublicIPs().List, Keys().List) or
// decodes an empty instance list, which would be a partial listing (D-044).
// For a create it means the request is ambiguous and counts as not accepted
// (D-028).
var ErrEmptyResponse = errors.New("magalu: empty response body")

// ErrIncompleteListing is returned when a paged listing cannot be read to its
// end: a short page while the reported total says more items exist, or no
// progress. A partial list is never returned (D-044, REQ-006).
var ErrIncompleteListing = errors.New("magalu: incomplete listing")

// maxRawMessage bounds how much of a non-JSON error body is kept.
const maxRawMessage = 256

// redactedText replaces every secret found in error text and SDK logs.
const redactedText = "[REDACTED]"

// APIError is a non-2xx answer from the Magalu API.
//
// Slug is the top-level "slug" of the ExceptionModel body of a synchronous
// error (D-032, FACT-A6). It never carries request headers, the API key
// (SEC-001, AC-008) or the user data of a create (SEC-002).
type APIError struct {
	StatusCode int
	Slug       string
	Message    string
}

// Error implements error.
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

// Is makes errors.Is(err, ErrNotFound) true for a 404.
func (e *APIError) Is(target error) bool {
	return target == ErrNotFound && e.StatusCode == 404
}

// exceptionModel is the synchronous error body of the API (FACT-A6).
type exceptionModel struct {
	Slug    string `json:"slug"`
	Message string `json:"message"`
}

// redaction says what must never leave translateError.
type redaction struct {
	// secrets are replaced by redactedText wherever they appear (SEC-001,
	// SEC-002).
	secrets []string
	// strict is set for create errors, whose body may echo the user data in
	// encodings that exact matching cannot catch (trimmed, ensure_ascii,
	// escaped slashes, partial). A raw, non-ExceptionModel body is then never
	// kept, and an ExceptionModel message is dropped when it contains any
	// of fragments or shares a run of fragmentWindow bytes with any of
	// sources (SEC-002).
	strict    bool
	fragments []string
	sources   []string
}

// Limits of the strict check: a message sharing fragmentWindow consecutive
// bytes with the user data is dropped, and so is any message longer than
// maxStrictMessage, which keeps the check cheap.
const (
	fragmentWindow   = 10
	maxStrictMessage = 1024
)

// redactedSlug replaces an ExceptionModel slug that echoes user data in strict
// mode (SEC-002). The status code is kept.
const redactedSlug = "redacted_slug"

// echoesUserData reports whether s contains a user data fragment or shares a
// run of fragmentWindow bytes with the user data (strict mode, SEC-002).
func (r redaction) echoesUserData(s string) bool {
	return containsAny(s, r.fragments) || sharesRun(s, r.sources)
}

// translateError turns an SDK error into one that is safe to log. The SDK's
// HTTPError keeps the *http.Response, whose Request still holds the X-API-Key
// header, so neither it nor the SDK RetryError is ever part of the returned
// chain. Every secret (the API key, and the user data on create) is redacted
// from the remaining text (SEC-001, SEC-002).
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

// newAPIError decodes the ExceptionModel body, or keeps a bounded excerpt of
// any other body. Secrets are redacted before trimming and truncation, so a
// secret at the edge of the body or straddling the cut point cannot leave a
// fragment behind. In strict mode (create) only the status code and a clean
// ExceptionModel slug and message are kept.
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

// sanitizedError carries the redacted text of a transport error while still
// letting errors.Is find context cancellation and deadlines.
type sanitizedError struct {
	msg   string
	cause error
}

func (e *sanitizedError) Error() string { return e.msg }

func (e *sanitizedError) Unwrap() error { return e.cause }

// unwrapSafe keeps only causes that carry no request data.
func unwrapSafe(err error) error {
	for _, sentinel := range []error{context.Canceled, context.DeadlineExceeded, ErrEmptyResponse} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	return nil
}

// redact replaces every secret, and its JSON-escaped forms as they appear in
// a raw error body, with redactedText.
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

// sharesRun reports whether msg has a run of fragmentWindow bytes found in
// any source, or is too long to check cheaply.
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

// containsAny reports whether s contains any of the fragments.
func containsAny(s string, fragments []string) bool {
	for _, f := range fragments {
		if f != "" && strings.Contains(s, f) {
			return true
		}
	}
	return false
}

// secretForms returns the secret, its TrimSpace'd form and how JSON encoders
// would escape each, longest first so that a form is not partially replaced
// by a shorter one.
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
	// Longest first.
	for i := len(forms) - 1; i > 0 && len(forms[i]) > len(forms[i-1]); i-- {
		forms[i], forms[i-1] = forms[i-1], forms[i]
	}
	return forms
}
