package mgcclient

import (
	"context"
	"log/slog"
	"strings"

	"github.com/hashicorp/go-hclog"
)

// newSDKLogger bridges the *slog.Logger that the SDK takes to the plugin's
// hclog logger. Every SDK record is emitted at debug level, whatever level the
// SDK chose, because the SDK logs each request URL at info (FACT-B2, D-028).
// The SDK never falls back to slog.Default. Attribute values that contain the
// API key are redacted (SEC-001, AC-008).
func newSDKLogger(logger hclog.Logger, key *secret) *slog.Logger {
	return slog.New(&hclogHandler{logger: logger, key: key})
}

// hclogHandler is a slog.Handler writing to an hclog.Logger at debug level.
type hclogHandler struct {
	logger hclog.Logger
	key    *secret
	attrs  []any
	group  string
}

// Enabled implements slog.Handler.
func (h *hclogHandler) Enabled(context.Context, slog.Level) bool {
	return h.logger.IsDebug()
}

// Handle implements slog.Handler.
func (h *hclogHandler) Handle(_ context.Context, r slog.Record) error {
	args := make([]any, 0, len(h.attrs)+2*r.NumAttrs())
	args = append(args, h.attrs...)
	r.Attrs(func(a slog.Attr) bool {
		args = h.appendAttr(args, h.group, a)
		return true
	})
	h.logger.Debug(h.key.redact(r.Message), args...)
	return nil
}

// WithAttrs implements slog.Handler.
func (h *hclogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clone := *h
	clone.attrs = append([]any(nil), h.attrs...)
	for _, a := range attrs {
		clone.attrs = h.appendAttr(clone.attrs, h.group, a)
	}
	return &clone
}

// WithGroup implements slog.Handler.
func (h *hclogHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	clone := *h
	clone.group = joinKey(h.group, name)
	return &clone
}

func (h *hclogHandler) appendAttr(args []any, group string, a slog.Attr) []any {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return args
	}
	if a.Value.Kind() == slog.KindGroup {
		prefix := joinKey(group, a.Key)
		for _, sub := range a.Value.Group() {
			args = h.appendAttr(args, prefix, sub)
		}
		return args
	}
	return append(args, joinKey(group, a.Key), h.key.redact(a.Value.String()))
}

func joinKey(group, key string) string {
	if group == "" {
		return key
	}
	if key == "" {
		return group
	}
	return strings.Join([]string{group, key}, ".")
}
