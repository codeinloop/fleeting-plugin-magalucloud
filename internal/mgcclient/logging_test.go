package mgcclient

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/hashicorp/go-hclog"
)

func TestSDKLoggerBridge(t *testing.T) {
	var buf bytes.Buffer
	logger := hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Debug})
	l := newSDKLogger(logger, newSecret(testAPIKey))

	l.With("base", "x").WithGroup("req").WithGroup("").LogAttrs(context.Background(), slog.LevelInfo, "making request",
		slog.String("url", "https://example.invalid/v1"), slog.String("header", testAPIKey),
		slog.Group("inner", slog.String("k", "v")), slog.Attr{})

	out := buf.String()
	for _, want := range []string{"[DEBUG]", "making request", "base=x", "req.url=", "req.inner.k=v", "[REDACTED]"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if strings.Contains(out, testAPIKey) || strings.Contains(out, "[INFO]") {
		t.Fatalf("bad output %q", out)
	}

	buf.Reset()
	quiet := newSDKLogger(hclog.New(&hclog.LoggerOptions{Output: &buf, Level: hclog.Info}), newSecret(testAPIKey))
	quiet.Error("dropped")
	if buf.Len() != 0 {
		t.Fatalf("debug-level SDK output written at info: %q", buf.String())
	}

	if joinKey("", "") != "" || joinKey("g", "") != "g" {
		t.Fatal("joinKey")
	}
}
