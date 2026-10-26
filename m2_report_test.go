//go:build integration

package magalucloud

import (
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"

	"github.com/hashicorp/go-hclog"
)

var m2UUIDRE = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)

var m2SanitizeRules = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]+-----.*?-----END [A-Z0-9 ]+-----`), "<private-key>"},
	{regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`), "<email>"},
	{m2UUIDRE, "<uuid>"},
	{regexp.MustCompile(`(?i)\b(?:[0-9a-f]{2}[:-]){5}[0-9a-f]{2}\b`), "<mac>"},
	{regexp.MustCompile(`(?i)\b(?:[0-9a-f]{1,4}:){7}[0-9a-f]{1,4}\b`), "<ipv6>"},
	{regexp.MustCompile(`(?i)(?:\b[0-9a-f]{1,4}(?::[0-9a-f]{1,4})*)?::(?:[0-9a-f]{1,4}(?::[0-9a-f]{1,4})*\b)?`), "<ipv6>"},
	{regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`), "<ipv4>"},
}

var m2TokenRE = regexp.MustCompile(`[A-Za-z0-9+/_=]{32,}`)

func m2Sanitize(s string) string {
	return m2SanitizeWith(m2RedactHome(s), os.Getenv(APIKeyEnv))
}

func m2RedactHome(s string) string {
	home, err := os.UserHomeDir()
	if err != nil || len(home) < 2 {
		return s
	}
	for _, form := range []string{home, filepath.ToSlash(home)} {
		s = strings.ReplaceAll(s, form, "~")
	}
	return s
}

func m2SanitizeWith(s string, secrets ...string) string {
	for _, sec := range secrets {
		if strings.TrimSpace(sec) != "" {
			s = strings.ReplaceAll(s, sec, "<redacted>")
		}
	}
	for _, r := range m2SanitizeRules {
		s = r.re.ReplaceAllString(s, r.repl)
	}
	return m2TokenRE.ReplaceAllStringFunc(s, func(tok string) string {
		if strings.ContainsFunc(tok, unicode.IsDigit) && strings.ContainsFunc(tok, unicode.IsLetter) {
			return "<token>"
		}
		return tok
	})
}

func m2Logf(t testing.TB, format string, args ...any) {
	t.Helper()
	t.Log(m2Sanitize(fmt.Sprintf(format, args...)))
}

func m2Errorf(t testing.TB, format string, args ...any) {
	t.Helper()
	t.Error(m2Sanitize(fmt.Sprintf(format, args...)))
}

func m2Fatalf(t testing.TB, format string, args ...any) {
	t.Helper()
	t.Fatal(m2Sanitize(fmt.Sprintf(format, args...)))
}

func m2Stderrf(format string, args ...any) {
	_, _ = fmt.Fprintln(os.Stderr, "m2: "+m2Sanitize(fmt.Sprintf(format, args...)))
}

type m2RawWriter struct {
	mu     sync.Mutex
	w      io.Writer
	secret func() string
}

func (r *m2RawWriter) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := p
	if sec := r.secret(); strings.TrimSpace(sec) != "" && strings.Contains(string(p), sec) {
		out = []byte(strings.ReplaceAll(string(p), sec, "[REDACTED]"))
	}
	if _, err := r.w.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

type m2RawLog struct {
	Logger hclog.Logger

	Slog *slog.Logger

	Name string

	Writer io.Writer
}

func m2OpenRawLog(t *testing.T, cfg m2Config) *m2RawLog {
	t.Helper()
	if err := os.MkdirAll(cfg.LogDir(), 0o700); err != nil {
		m2Fatalf(t, "creating the log directory: %v", err)
	}
	name := strings.Map(func(r rune) rune {
		if r == '-' || r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return '_'
	}, t.Name()) + ".log"
	f, err := os.OpenFile(filepath.Join(cfg.LogDir(), name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		m2Fatalf(t, "opening the raw log: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })

	w := &m2RawWriter{w: f, secret: func() string { return os.Getenv(APIKeyEnv) }}
	return &m2RawLog{
		Logger: hclog.New(&hclog.LoggerOptions{Name: "m2", Output: w, Level: hclog.Trace}),
		Slog:   slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug})),
		Name:   name,
		Writer: w,
	}
}

type m2Summary struct {
	mu    sync.Mutex
	lines []string
}

func (s *m2Summary) Addf(format string, args ...any) {
	line := m2Sanitize(fmt.Sprintf(format, args...))
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, line)
}

func (s *m2Summary) Lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lines)
}

type m2HTTPStats struct {
	mu       sync.Mutex
	statuses map[string]map[int]int
	slowest  map[string]time.Duration
	failures map[string]int
	headers  map[string]struct{}

	serverDate time.Time
}

func (s *m2HTTPStats) noteServerDate(d time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.serverDate = d
}

func (s *m2HTTPStats) ServerDate() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.serverDate
}

func newM2HTTPStats() *m2HTTPStats {
	return &m2HTTPStats{
		statuses: map[string]map[int]int{},
		slowest:  map[string]time.Duration{},
		failures: map[string]int{},
		headers:  map[string]struct{}{},
	}
}

func (s *m2HTTPStats) record(key string, status int, elapsed time.Duration, headerNames []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.statuses[key] == nil {
		s.statuses[key] = map[int]int{}
	}
	s.statuses[key][status]++
	s.slowest[key] = max(s.slowest[key], elapsed)
	for _, h := range headerNames {
		s.headers[h] = struct{}{}
	}
}

func (s *m2HTTPStats) transportFailure(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[key]++
}

func (s *m2HTTPStats) Lines() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := slices.Sorted(maps.Keys(s.statuses))
	for k := range s.failures {
		if _, ok := s.statuses[k]; !ok {
			keys = append(keys, k)
		}
	}
	lines := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		var parts []string
		for _, code := range slices.Sorted(maps.Keys(s.statuses[k])) {
			parts = append(parts, fmt.Sprintf("%d x%d", code, s.statuses[k][code]))
		}
		if n := s.failures[k]; n > 0 {
			parts = append(parts, fmt.Sprintf("no answer x%d", n))
		}
		lines = append(lines, fmt.Sprintf("http %s: %s (slowest %s)", k, strings.Join(parts, ", "),
			s.slowest[k].Round(time.Millisecond)))
	}
	if len(s.headers) > 0 {
		lines = append(lines, "response header names: "+strings.Join(slices.Sorted(maps.Keys(s.headers)), ", "))
	}
	return lines
}

const m2BV1PricePerHour = 0.047932

type m2VMUsage struct {
	VMs int

	Open int

	Unknown int

	Seconds float64
}

func m2VMUsageOf(idx *m2LedgerIndex, now time.Time) m2VMUsage {
	return m2UsageOf(idx, m2TypeVM, now)
}

func m2UsageOf(idx *m2LedgerIndex, typ string, now time.Time) m2VMUsage {
	var u m2VMUsage
	for _, r := range idx.Records(typ) {
		if r.CreatedAt.IsZero() {
			u.Unknown++
			continue
		}
		end := r.DeletedAt
		if !r.Deleted || end.IsZero() {
			end = now
			u.Open++
		}
		u.VMs++
		u.Seconds += max(end.Sub(r.CreatedAt).Seconds(), 0)
	}
	return u
}

func (u m2VMUsage) Cost() float64 {
	return u.Seconds / 3600 * m2BV1PricePerHour
}

func m2SessionLedger(env *m2Env) (*m2LedgerIndex, error) {
	idx, err := m2ReadLedgerFiles(env.cfg.LedgerPath())
	if err != nil {
		return nil, err
	}
	idx.Add(env.ledger.Unrecorded()...)
	return idx, nil
}

func m2SummarizeUsage(env *m2Env, idx *m2LedgerIndex, now time.Time) m2VMUsage {
	u := m2VMUsageOf(idx, now)
	env.sum.Addf("usage: %d VMs, %.0f VM-seconds (%.1f VM-minutes), %d without a confirmed deletion (counted until now), %d without a creation time",
		u.VMs, u.Seconds, u.Seconds/60, u.Open, u.Unknown)
	env.sum.Addf("usage: estimated cost R$ %.4f, VMs only, at R$ %.6f/h per VM (BV1-1-10 price; machine type %s)",
		u.Cost(), m2BV1PricePerHour, env.cfg.MachineType)
	for _, typ := range []string{m2TypePublicIP, m2TypeSnapshot, m2TypeSecurityGroup} {
		o := m2UsageOf(idx, typ, now)
		env.sum.Addf("usage: %s: %d, %.0f seconds in all, %d without a confirmed deletion, %d without a creation time; not priced in the public table",
			typ, o.VMs, o.Seconds, o.Open, o.Unknown)
	}
	return u
}

func m2WorstVMCost(vms int, life time.Duration) float64 {
	return float64(vms) * life.Hours() * m2BV1PricePerHour
}

func m2LongestVMLife(idx *m2LedgerIndex, now time.Time) time.Duration {
	var longest time.Duration
	for _, r := range idx.Records(m2TypeVM) {
		if r.CreatedAt.IsZero() {
			continue
		}
		end := r.DeletedAt
		if !r.Deleted || end.IsZero() {
			end = now
		}
		longest = max(longest, end.Sub(r.CreatedAt))
	}
	return longest
}

func m2PathTemplate(path string) string {
	segs := strings.Split(path, "/")
	for i, seg := range segs {
		if m2UUIDRE.MatchString(seg) {
			segs[i] = "{id}"
		}
	}
	return strings.Join(segs, "/")
}

func m2PrintSummary(t *testing.T, raw *m2RawLog, sum *m2Summary, stats *m2HTTPStats) {
	t.Helper()
	t.Log("M2 summary (sanitized; details in ~/.m2t/logs/<session>/" + raw.Name + "):")
	for _, line := range sum.Lines() {
		t.Log("  " + m2Sanitize(line))
	}
	for _, line := range stats.Lines() {
		t.Log("  " + m2Sanitize(line))
	}
}
