package mgcclient

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkclient "github.com/MagaluCloud/mgc-sdk-go/client"
	"github.com/hashicorp/go-hclog"
	"golang.org/x/time/rate"
)

// testAPIKey is a made-up value used to check that the key never leaks
// (SEC-001, AC-008). It is not a real credential.
const testAPIKey = "test-api-key-not-real-7f3a9c"

// countingLimiter records how often a read waited on the limiter.
type countingLimiter struct{ n atomic.Int64 }

func (l *countingLimiter) Wait(ctx context.Context) error {
	l.n.Add(1)
	return ctx.Err()
}

// recorder keeps what a test server received.
type recorder struct {
	mu       sync.Mutex
	requests []*http.Request
	bodies   [][]byte
}

func (r *recorder) add(req *http.Request) []byte {
	body, _ := io.ReadAll(req.Body)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.requests = append(r.requests, req.Clone(req.Context()))
	r.bodies = append(r.bodies, body)
	return body
}

func (r *recorder) count(method, pathPrefix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, req := range r.requests {
		if req.Method == method && strings.HasPrefix(req.URL.Path, pathPrefix) {
			n++
		}
	}
	return n
}

func (r *recorder) all() []*http.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*http.Request(nil), r.requests...)
}

func (r *recorder) lastBody() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bodies[len(r.bodies)-1]
}

type testEnv struct {
	client *Client
	// rec records the regional endpoint, globalRec the global one (SSH keys).
	rec       *recorder
	globalRec *recorder
	logs      *bytes.Buffer
	limiter   *countingLimiter
}

func recordingServer(t *testing.T, rec *recorder, mux http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := rec.add(r)
		r.Body = io.NopCloser(bytes.NewReader(body))
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newTestEnv starts two recording httptest servers sharing mux, one as the
// regional base URL and one as the global URL, and a client pointed at them.
// The logger captures everything down to trace level.
func newTestEnv(t *testing.T, mux http.Handler, tweak ...func(*options)) *testEnv {
	t.Helper()

	rec, globalRec := &recorder{}, &recorder{}
	base := recordingServer(t, rec, mux)
	global := recordingServer(t, globalRec, mux)

	logs := &bytes.Buffer{}
	logger := hclog.New(&hclog.LoggerOptions{Output: &syncWriter{w: logs}, Level: hclog.Trace})
	limiter := &countingLimiter{}

	opts := options{
		baseURL:      sdkclient.MgcUrl(base.URL),
		globalURL:    sdkclient.MgcUrl(global.URL),
		limiter:      limiter,
		httpTimeout:  2 * time.Second,
		retryInitial: time.Millisecond,
		retryMax:     2 * time.Millisecond,
	}
	for _, f := range tweak {
		f(&opts)
	}

	c, err := newClient(Config{APIKey: testAPIKey, Logger: logger, UserAgent: "unit-agent"}, opts)
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	return &testEnv{client: c, rec: rec, globalRec: globalRec, logs: logs, limiter: limiter}
}

// assertNoSecret fails if the API key appears in the logs or in errs.
func (e *testEnv) assertNoSecret(t *testing.T, errs ...error) {
	t.Helper()
	if strings.Contains(e.logs.String(), testAPIKey) {
		t.Fatalf("API key found in log output")
	}
	for _, err := range errs {
		if err != nil && strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), testAPIKey) {
			t.Fatalf("API key found in error %q", err)
		}
	}
}

// assertNoSDKError fails if an SDK error type is reachable in the chain: the
// SDK HTTPError holds the request headers, X-API-Key included (M09).
func assertNoSDKError(t *testing.T, err error) {
	t.Helper()
	var httpErr *sdkclient.HTTPError
	var retryErr *sdkclient.RetryError
	if errors.As(err, &httpErr) || errors.As(err, &retryErr) {
		t.Fatalf("SDK error reachable in chain of %q", err)
	}
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *syncWriter) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.w.Write(p)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func exception(slug, message string) map[string]any {
	return map[string]any{"slug": slug, "message": message, "details": map[string]any{}}
}

func instancesPage(total int, items ...any) map[string]any {
	if items == nil {
		items = []any{}
	}
	return map[string]any{
		"meta":      map[string]any{"page": map[string]any{"offset": 0, "limit": len(items), "count": len(items), "total": total}},
		"instances": items,
	}
}

// instanceJSON builds an instance body shaped like the API's with
// expand=labels,network (Discovery D, D-real-reads (a)). Values are examples
// (SEC-007).
func instanceJSON(n int) map[string]any {
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", n)
	return map[string]any{
		"id":                id,
		"name":              fmt.Sprintf("ci-%08x", n),
		"state":             "running",
		"status":            "completed",
		"created_at":        "2026-01-02T03:04:05Z",
		"updated_at":        "2026-01-02T03:14:05Z",
		"ssh_key_name":      "runner-key",
		"availability_zone": "br-se1-a",
		"image":             map[string]any{"id": "00000000-0000-4000-b000-000000000001"},
		"machine_type":      map[string]any{"id": "00000000-0000-4000-c000-000000000001"},
		"labels":            []string{"fleeting-group-ci"},
		"network": map[string]any{
			"vpc": map[string]any{"id": "00000000-0000-4000-d000-000000000001", "name": "vpc"},
			"interfaces": []any{
				map[string]any{
					"id": fmt.Sprintf("00000000-0000-4000-9000-%012d", n), "name": "secondary", "primary": false,
					"security_groups": []string{}, "mac_address": "00:00:5e:00:53:02",
					"ip_addresses": map[string]any{"private_ipv4": "192.0.2.200"},
				},
				map[string]any{
					"id": fmt.Sprintf("00000000-0000-4000-9100-%012d", n), "name": "primary", "primary": true,
					"security_groups": []string{}, "mac_address": "00:00:5e:00:53:01",
					"associated_public_ipv4": fmt.Sprintf("198.51.100.%d", n),
					"ip_addresses":           map[string]any{"private_ipv4": fmt.Sprintf("192.0.2.%d", n), "public_ipv6": "2001:db8::1"},
				},
			},
		},
	}
}

func TestNewValidatesConfig(t *testing.T) {
	if _, err := New(Config{Region: RegionBrSe1}); err == nil {
		t.Fatal("empty api key accepted")
	}
	if _, err := New(Config{APIKey: testAPIKey, Region: "us-east-1"}); err == nil {
		t.Fatal("unsupported region accepted")
	}
	for _, region := range []string{"", RegionBrSe1, RegionBrNe1} {
		if _, err := New(Config{APIKey: testAPIKey, Region: region}); err != nil {
			t.Fatalf("region %q: %v", region, err)
		}
	}
	url, _ := regionURL(RegionBrNe1)
	if url != sdkclient.BrNe1 {
		t.Fatalf("br-ne1 mapped to %q", url)
	}
}

func TestClientNeverRendersAPIKey(t *testing.T) {
	c, err := New(Config{APIKey: testAPIKey})
	if err != nil {
		t.Fatal(err)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		for _, v := range []any{c, *c, c.key, *c.key} {
			if got := fmt.Sprintf(verb, v); strings.Contains(got, testAPIKey) {
				t.Errorf("%s of %T renders the key: %s", verb, v, got)
			}
		}
	}
	for _, v := range []any{c, c.key} {
		b, err := json.Marshal(v)
		if err != nil || strings.Contains(string(b), testAPIKey) {
			t.Errorf("json of %T: %s %v", v, b, err)
		}
	}
	for _, format := range []bool{false, true} {
		var buf bytes.Buffer
		hclog.New(&hclog.LoggerOptions{Output: &buf, JSONFormat: format}).Info("client", "client", c, "value", *c)
		if strings.Contains(buf.String(), testAPIKey) {
			t.Errorf("hclog (json=%v) renders the key: %s", format, buf.String())
		}
	}
	if c.String() != c.GoString() || !strings.Contains(c.String(), redactedText) {
		t.Fatalf("String %q", c.String())
	}
	if c.key.String() != redactedText || c.key.GoString() != redactedText || (secret{}).value() != "" {
		t.Fatal("secret render")
	}
}

func TestListInstancesPaginatesWithExpand(t *testing.T) {
	const total = 5
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("_offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("_limit"))
		var items []any
		for i := offset; i < min(offset+limit, total); i++ {
			items = append(items, instanceJSON(i+1))
		}
		writeJSON(w, http.StatusOK, instancesPage(total, items...))
	})
	env := newTestEnv(t, mux, func(o *options) { o.instancePage = 2 })

	got, err := env.client.ListInstances(context.Background())
	if err != nil {
		t.Fatalf("ListInstances: %v", err)
	}
	if len(got) != total {
		t.Fatalf("got %d instances, want %d", len(got), total)
	}

	reqs := env.rec.all()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want 3 pages", len(reqs))
	}
	for i, r := range reqs {
		q := r.URL.Query()
		if q.Get("_offset") != strconv.Itoa(2*i) || q.Get("_limit") != "2" {
			t.Errorf("page %d: offset=%s limit=%s", i, q.Get("_offset"), q.Get("_limit"))
		}
		if !strings.Contains(q.Get("expand"), "labels") || !strings.Contains(q.Get("expand"), "network") {
			t.Errorf("page %d: expand=%q lacks labels or network", i, q.Get("expand"))
		}
		if q.Has("name") {
			t.Errorf("page %d: name filter sent (D-025)", i)
		}
		if r.Header.Get("X-API-Key") != testAPIKey {
			t.Errorf("page %d: x-api-key header missing", i)
		}
		if r.Header.Get("x-api-version") != "1.1" {
			t.Errorf("page %d: x-api-version=%q", i, r.Header.Get("x-api-version"))
		}
	}

	first := got[0]
	want := Instance{
		ID: "00000000-0000-4000-8000-000000000001", Name: "ci-00000001", State: "running", Status: "completed",
		Labels: []string{"fleeting-group-ci"}, CreatedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		AvailabilityZone: "br-se1-a", PrimaryInterfaceID: "00000000-0000-4000-9100-000000000001",
		PrivateIPv4: "192.0.2.1", PublicIPv4: "198.51.100.1",
	}
	if fmt.Sprint(first) != fmt.Sprint(want) || !first.CreatedAt.Equal(want.CreatedAt) {
		t.Fatalf("instance mismatch:\n got %+v\nwant %+v", first, want)
	}
	env.assertNoSecret(t)
}

func TestListInstancesDefaultPageSize(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, instancesPage(1, instanceJSON(1)))
	})
	env := newTestEnv(t, mux)
	if _, err := env.client.ListInstances(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := env.rec.all()[0].URL.Query().Get("_limit"); got != "1000" {
		t.Fatalf("_limit=%q, want 1000 (D-044)", got)
	}
}

// pagedServer serves total instances in pages, but lets a test override the
// reported total and cut a page short.
func pagedServer(total, reportedTotal, shortAt int) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("_offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("_limit"))
		end := min(offset+limit, total)
		if shortAt >= 0 && offset == shortAt {
			end = offset + 1
		}
		var items []any
		for i := offset; i < end; i++ {
			items = append(items, instanceJSON(i+1))
		}
		writeJSON(w, http.StatusOK, instancesPage(reportedTotal, items...))
	})
	return mux
}

func TestListInstancesPaginationRules(t *testing.T) {
	cases := []struct {
		name          string
		total         int
		reportedTotal int
		shortAt       int
		wantErr       bool
		wantPages     int
	}{
		{"last page exactly full with total", 4, 4, -1, false, 2},
		{"short page while total says more", 6, 6, 2, true, 2},
		{"empty page while total says more", 2, 5, -1, true, 2},
		{"full pages with total 0", 4, 0, -1, true, 1},
		{"empty list", 0, 0, -1, false, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := newTestEnv(t, pagedServer(c.total, c.reportedTotal, c.shortAt), func(o *options) { o.instancePage = 2 })
			got, err := env.client.ListInstances(context.Background())
			if c.wantErr {
				if !errors.Is(err, ErrIncompleteListing) || got != nil {
					t.Fatalf("got %d instances, err %v; want ErrIncompleteListing and no partial list (D-044)", len(got), err)
				}
			} else if err != nil || len(got) != c.total {
				t.Fatalf("got %d instances, err %v", len(got), err)
			}
			if n := len(env.rec.all()); n != c.wantPages {
				t.Fatalf("%d requests, want %d", n, c.wantPages)
			}
		})
	}
}

func TestListInstancesShiftAndDuplicates(t *testing.T) {
	cases := []struct {
		name  string
		pages func(offset int) map[string]any
	}{
		{"total shrinks mid-listing", func(offset int) map[string]any {
			if offset == 0 {
				return instancesPage(4, instanceJSON(1), instanceJSON(2))
			}
			// VM 1 was deleted: everything shifted left and VM 3 is skipped.
			return instancesPage(3, instanceJSON(4))
		}},
		{"offset ignored with total set", func(int) map[string]any {
			return instancesPage(4, instanceJSON(1), instanceJSON(2))
		}},
		{"duplicate id across pages", func(offset int) map[string]any {
			if offset == 0 {
				return instancesPage(4, instanceJSON(1), instanceJSON(2))
			}
			return instancesPage(4, instanceJSON(2), instanceJSON(3))
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
				offset, _ := strconv.Atoi(r.URL.Query().Get("_offset"))
				writeJSON(w, http.StatusOK, c.pages(offset))
			})
			env := newTestEnv(t, mux, func(o *options) { o.instancePage = 2 })
			got, err := env.client.ListInstances(context.Background())
			if !errors.Is(err, ErrIncompleteListing) || got != nil {
				t.Fatalf("got %d instances, err %v; want ErrIncompleteListing (D-044)", len(got), err)
			}
		})
	}
}

func TestPaginate(t *testing.T) {
	fixed := func(pages ...page) func(int) (page, error) {
		n := 0
		return func(int) (page, error) {
			p := pages[min(n, len(pages)-1)]
			n++
			return p, nil
		}
	}
	cases := []struct {
		name         string
		requireTotal bool
		fetch        func(int) (page, error)
		wantErr      bool
	}{
		{"exact last page", true, fixed(page{count: 2, total: 4, ids: []string{"a", "b"}}, page{count: 2, total: 4, ids: []string{"c", "d"}}), false},
		{"total changes", true, fixed(page{count: 2, total: 4, ids: []string{"a", "b"}}, page{count: 1, total: 3, ids: []string{"c"}}), true},
		{"duplicate id", true, fixed(page{count: 2, total: 4, ids: []string{"a", "b"}}, page{count: 2, total: 4, ids: []string{"b", "c"}}), true},
		{"duplicate id with unique count equal to total", true, fixed(page{count: 2, total: 3, ids: []string{"1", "2"}}, page{count: 2, total: 3, ids: []string{"2", "3"}}), true},
		{"more unique ids than total", true, fixed(page{count: 2, total: 3, ids: []string{"a", "b"}}, page{count: 2, total: 3, ids: []string{"c", "d"}}), true},
		{"total grows forever", true, func(offset int) (page, error) { return page{count: 2, total: offset + 3}, nil }, true},
		{"no total, endless full pages", false, fixed(page{count: 2}), true},
		{"no total, empty page ends", false, fixed(page{count: 2}, page{count: 0}), false},
		{"no total, short page ends", false, fixed(page{count: 1}), false},
		{"short page with total", false, fixed(page{count: 1, total: 5}), true},
		{"stop", true, fixed(page{count: 2, total: 10, stop: true}), false},
		{"fetch error", true, func(int) (page, error) { return page{}, io.ErrUnexpectedEOF }, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			done := make(chan error, 1)
			go func() { done <- paginate(2, c.requireTotal, c.fetch) }()
			select {
			case err := <-done:
				if (err != nil) != c.wantErr {
					t.Fatalf("err %v, wantErr %v", err, c.wantErr)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("paginate did not terminate")
			}
		})
	}
}

func TestListInstancesMalformedUpdatedAt(t *testing.T) {
	// The SDK decodes updated_at into *time.Time: one malformed value fails
	// the whole page, and so the whole listing (pinned behaviour, not worked
	// around; D-044 makes a failed listing safe).
	bad := instanceJSON(2)
	bad["updated_at"] = "not-a-timestamp"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, instancesPage(2, instanceJSON(1), bad))
	})
	env := newTestEnv(t, mux)
	got, err := env.client.ListInstances(context.Background())
	if err == nil || got != nil {
		t.Fatalf("got %d instances, err %v; want the listing to fail", len(got), err)
	}
	if !strings.Contains(err.Error(), "listing instances") {
		t.Fatalf("err %q", err)
	}
	assertNoSDKError(t, err)
	env.assertNoSecret(t, err)
}

func TestListInstancesWithoutLabelsOrNetwork(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		// Keys whose value is null are omitted by the API (Discovery D).
		writeJSON(w, http.StatusOK, instancesPage(1, map[string]any{
			"id": "00000000-0000-4000-8000-000000000009", "name": "other", "state": "error",
			"status": "creating_error_quota_vcpu", "created_at": "2026-01-02T03:04:05Z",
			"updated_at": "2026-01-02T03:04:05Z", "ssh_key_name": "runner-key",
			"error":   map[string]any{"slug": "create_error_quota_vcpu", "message": "quota"},
			"network": map[string]any{"interfaces": []any{map[string]any{"id": "00000000-0000-4000-9000-000000000009"}}},
		}))
	})
	env := newTestEnv(t, mux)

	got, err := env.client.ListInstances(context.Background())
	if err != nil {
		t.Fatalf("ListInstances: %v", err)
	}
	if len(got) != 1 || got[0].Labels != nil || got[0].PublicIPv4 != "" || got[0].PrivateIPv4 != "" {
		t.Fatalf("unexpected %+v", got)
	}
	if got[0].ErrorSlug != "create_error_quota_vcpu" || got[0].ErrorMessage != "quota" {
		t.Fatalf("error not decoded: %+v", got[0])
	}
	if got[0].PrimaryInterfaceID != "00000000-0000-4000-9000-000000000009" {
		t.Fatalf("primary interface %q", got[0].PrimaryInterfaceID)
	}
}

func TestPrimaryInterface(t *testing.T) {
	yes, no := true, false
	iface := func(id string, primary *bool) map[string]any {
		m := map[string]any{"id": id, "ip_addresses": map[string]any{"private_ipv4": "192.0.2." + id}}
		if primary != nil {
			m["primary"] = *primary
		}
		return m
	}
	cases := []struct {
		name   string
		ifaces []any
		want   string
	}{
		{"absent key before explicit true", []any{iface("1", nil), iface("2", &yes)}, "2"},
		{"false before absent key", []any{iface("1", &no), iface("2", nil)}, "2"},
		{"all false", []any{iface("1", &no), iface("2", &no)}, "1"},
		{"no interfaces", []any{}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /compute/v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
				inst := instanceJSON(1)
				inst["network"] = map[string]any{"interfaces": c.ifaces}
				writeJSON(w, http.StatusOK, inst)
			})
			env := newTestEnv(t, mux)
			got, err := env.client.GetInstance(context.Background(), "00000000-0000-4000-8000-000000000001")
			if err != nil {
				t.Fatal(err)
			}
			if got.PrimaryInterfaceID != c.want {
				t.Fatalf("primary %q, want %q", got.PrimaryInterfaceID, c.want)
			}
			if c.want != "" && got.PrivateIPv4 != "192.0.2."+c.want {
				t.Fatalf("private ip %q", got.PrivateIPv4)
			}
		})
	}
}

func TestReadRetriesWaitOnLimiter(t *testing.T) {
	var calls atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			writeJSON(w, http.StatusServiceUnavailable, exception("unavailable", "try again"))
			return
		}
		writeJSON(w, http.StatusOK, instancesPage(0))
	})
	env := newTestEnv(t, mux)

	if _, err := env.client.ListInstances(context.Background()); err != nil {
		t.Fatalf("ListInstances: %v", err)
	}
	if n := env.rec.count(http.MethodGet, "/compute/v1/instances"); n != 2 {
		t.Fatalf("list attempted %d times, want 2 (REL-001)", n)
	}
	if n := env.limiter.n.Load(); n != 2 {
		t.Fatalf("limiter waits %d, want 2: the retry must be limited too (M10)", n)
	}
}

func TestReadRetryHonoursContext(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusInternalServerError, exception("boom", "boom"))
	})
	env := newTestEnv(t, mux, func(o *options) { o.retryInitial, o.retryMax = time.Hour, time.Hour })

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := env.client.ListInstances(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("got %v, want deadline exceeded", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("retry backoff ignored the context")
	}
}

func TestReadRetriesExhausted(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /network/v0/public_ips", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusTooManyRequests, exception("rate_limited", "slow down"))
	})
	env := newTestEnv(t, mux)

	_, err := env.client.ListPublicIPs(context.Background())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTooManyRequests || apiErr.Slug != "rate_limited" {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(err.Error(), "after 3 attempts") {
		t.Fatalf("error %q does not mention attempts", err)
	}
	if n := env.rec.count(http.MethodGet, "/network/v0/public_ips"); n != retryMaxAttempts {
		t.Fatalf("attempted %d times", n)
	}
	assertNoSDKError(t, err)
}

func TestGetInstance(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "00000000-0000-4000-8000-000000000003" {
			writeJSON(w, http.StatusOK, instanceJSON(3))
			return
		}
		writeJSON(w, http.StatusNotFound, exception("instance_not_found", "Instance not found"))
	})
	env := newTestEnv(t, mux)

	inst, err := env.client.GetInstance(context.Background(), "00000000-0000-4000-8000-000000000003")
	if err != nil {
		t.Fatalf("GetInstance: %v", err)
	}
	if inst.PublicIPv4 != "198.51.100.3" || inst.PrivateIPv4 != "192.0.2.3" || len(inst.Labels) != 1 {
		t.Fatalf("unexpected %+v", inst)
	}
	if q := env.rec.all()[0].URL.Query().Get("expand"); !strings.Contains(q, "labels") || !strings.Contains(q, "network") {
		t.Fatalf("expand=%q", q)
	}

	_, err = env.client.GetInstance(context.Background(), "00000000-0000-4000-8000-000000000404")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Slug != "instance_not_found" || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("got %#v", err)
	}
	if n := env.rec.count(http.MethodGet, "/compute/v1/instances/00000000-0000-4000-8000-000000000404"); n != 1 {
		t.Fatalf("404 retried: %d attempts", n)
	}
	assertNoSDKError(t, err)
	env.assertNoSecret(t, err)
}

func TestNoContentIsAnError(t *testing.T) {
	mux := http.NewServeMux()
	noContent := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }
	for _, p := range []string{
		"GET /compute/v1/instances", "GET /compute/v1/instances/{id}", "POST /compute/v1/instances",
		"GET /compute/v1/instances/{id}/init-logs", "GET /network/v0/public_ips", "GET /profile/v0/ssh-keys",
	} {
		mux.HandleFunc(p, noContent)
	}
	env := newTestEnv(t, mux)
	ctx := context.Background()
	id := "00000000-0000-4000-8000-000000000001"

	_, e1 := env.client.GetInstance(ctx, id)
	_, e2 := env.client.CreateInstance(ctx, validCreateRequest())
	_, e3 := env.client.InitLogs(ctx, id, 1)
	_, e4 := env.client.ListPublicIPs(ctx)
	_, e5 := env.client.SSHKeyExists(ctx, "runner-key")
	list, e6 := env.client.ListInstances(ctx)
	for i, err := range []error{e1, e2, e3, e4, e5, e6} {
		if !errors.Is(err, ErrEmptyResponse) {
			t.Errorf("call %d: got %v, want ErrEmptyResponse", i+1, err)
		}
		assertNoSDKError(t, err)
	}
	if list != nil {
		t.Fatal("204 on list read as an empty listing (D-044)")
	}
	if n := env.rec.count(http.MethodPost, "/compute/v1/instances"); n != 1 {
		t.Fatalf("create attempted %d times", n)
	}
}

func TestRedirectsAreRefused(t *testing.T) {
	other := &recorder{}
	elsewhere := recordingServer(t, other, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, instanceJSON(1))
	}))
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	})
	env := newTestEnv(t, mux)
	ctx := context.Background()

	_, e1 := env.client.GetInstance(ctx, "00000000-0000-4000-8000-000000000001")
	_, e2 := env.client.CreateInstance(ctx, validCreateRequest())
	e3 := env.client.DeleteInstance(ctx, "00000000-0000-4000-8000-000000000001", true)
	for _, err := range []error{e1, e2, e3} {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusTemporaryRedirect {
			t.Errorf("got %v, want a 307 APIError", err)
		}
	}
	if n := len(other.all()); n != 0 {
		t.Fatalf("redirect followed %d times: X-API-Key sent to another host (SEC-001)", n)
	}
}

func validCreateRequest() CreateRequest {
	return CreateRequest{
		Name: "ci-0a1b2c3d", MachineType: "BV1-1-10", Image: "cloud-ubuntu-24.04 LTS",
		SSHKeyName: "runner-key", Labels: []string{"fleeting-group-ci", "team-a"},
		UserDataBase64: base64.StdEncoding.EncodeToString([]byte("#cloud-config\n")),
	}
}

func TestCreateInstanceBody(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]string{"id": "00000000-0000-4000-8000-000000000042"})
	})
	env := newTestEnv(t, mux)

	t.Run("minimal, public ip false", func(t *testing.T) {
		id, err := env.client.CreateInstance(context.Background(), validCreateRequest())
		if err != nil || id != "00000000-0000-4000-8000-000000000042" {
			t.Fatalf("CreateInstance: %q %v", id, err)
		}
		var body map[string]any
		if err := json.Unmarshal(env.rec.lastBody(), &body); err != nil {
			t.Fatal(err)
		}
		netw, ok := body["network"].(map[string]any)
		if !ok {
			t.Fatalf("network missing: %s", env.rec.lastBody())
		}
		if v, ok := netw["associate_public_ip"]; !ok || v != false {
			t.Fatalf("associate_public_ip must be explicitly false, got %v (present=%v)", v, ok)
		}
		if _, ok := netw["vpc"]; ok {
			t.Fatal("vpc sent although empty")
		}
		if _, ok := body["network_profile"]; ok {
			t.Fatal("network_profile sent (D-030)")
		}
		if _, ok := body["availability_zone"]; ok {
			t.Fatal("availability_zone sent although empty")
		}
		labels, _ := body["labels"].([]any)
		if len(labels) != 2 || labels[0] != "fleeting-group-ci" || labels[1] != "team-a" {
			t.Fatalf("labels %v (D-037 order)", body["labels"])
		}
		if body["name"] != "ci-0a1b2c3d" || body["ssh_key_name"] != "runner-key" ||
			body["user_data"] != validCreateRequest().UserDataBase64 {
			t.Fatalf("body %s", env.rec.lastBody())
		}
		if mt := body["machine_type"].(map[string]any); mt["name"] != "BV1-1-10" {
			t.Fatalf("machine_type %v", mt)
		}
		if img := body["image"].(map[string]any); img["name"] != "cloud-ubuntu-24.04 LTS" {
			t.Fatalf("image %v", img)
		}
	})

	t.Run("full network", func(t *testing.T) {
		req := validCreateRequest()
		req.AssociatePublicIP = true
		req.AvailabilityZone = "br-se1-a"
		req.VPCID = "00000000-0000-4000-d000-000000000001"
		req.SubnetID = "00000000-0000-4000-e000-000000000001"
		req.SecurityGroupIDs = []string{"00000000-0000-4000-f000-000000000001", "00000000-0000-4000-f000-000000000002"}
		req.UserDataBase64 = ""
		if _, err := env.client.CreateInstance(context.Background(), req); err != nil {
			t.Fatal(err)
		}
		var body struct {
			AZ       string  `json:"availability_zone"`
			UserData *string `json:"user_data"`
			Network  struct {
				Associate *bool `json:"associate_public_ip"`
				VPC       struct {
					ID string `json:"id"`
				} `json:"vpc"`
				Interface struct {
					Subnets []struct {
						ID string `json:"id"`
					} `json:"subnets"`
					SecurityGroups []struct {
						ID string `json:"id"`
					} `json:"security_groups"`
				} `json:"interface"`
			} `json:"network"`
		}
		if err := json.Unmarshal(env.rec.lastBody(), &body); err != nil {
			t.Fatal(err)
		}
		n := body.Network
		if n.Associate == nil || !*n.Associate || n.VPC.ID != req.VPCID || len(n.Interface.Subnets) != 1 ||
			n.Interface.Subnets[0].ID != req.SubnetID || len(n.Interface.SecurityGroups) != 2 ||
			body.AZ != "br-se1-a" || body.UserData != nil {
			t.Fatalf("body %s", env.rec.lastBody())
		}
	})
	if env.limiter.n.Load() != 0 {
		t.Fatalf("create went through the read limiter (D-009)")
	}
}

func TestCreateInstanceEmptyID(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]string{})
	})
	env := newTestEnv(t, mux)
	if _, err := env.client.CreateInstance(context.Background(), validCreateRequest()); !errors.Is(err, ErrEmptyResponse) {
		t.Fatalf("got %v", err)
	}
}

func TestCreateInstanceValidation(t *testing.T) {
	env := newTestEnv(t, http.NewServeMux())
	cases := map[string]func(*CreateRequest){
		"no name":         func(r *CreateRequest) { r.Name = "" },
		"no machine type": func(r *CreateRequest) { r.MachineType = "" },
		"no image":        func(r *CreateRequest) { r.Image = "" },
		"not base64":      func(r *CreateRequest) { r.UserDataBase64 = "secret-token-%%%" },
		"too long":        func(r *CreateRequest) { r.UserDataBase64 = strings.Repeat("A", MaxUserDataLength+4) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := validCreateRequest()
			mutate(&req)
			_, err := env.client.CreateInstance(context.Background(), req)
			if err == nil {
				t.Fatal("accepted")
			}
			if strings.Contains(err.Error(), "secret-token") {
				t.Fatal("user data leaked into the error (SEC-002)")
			}
		})
	}
	if len(env.rec.all()) != 0 {
		t.Fatal("invalid request reached the API")
	}
}

func TestCreateInstanceAttemptedOnce(t *testing.T) {
	t.Run("500", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusInternalServerError, exception("internal_error", "oops"))
		})
		env := newTestEnv(t, mux)
		_, err := env.client.CreateInstance(context.Background(), validCreateRequest())
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusInternalServerError {
			t.Fatalf("got %v", err)
		}
		if n := env.rec.count(http.MethodPost, "/compute/v1/instances"); n != 1 {
			t.Fatalf("create attempted %d times, want 1 (REL-002, D-028)", n)
		}
		assertNoSDKError(t, err)
	})

	t.Run("429", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusTooManyRequests, exception("too_many", "slow down"))
		})
		env := newTestEnv(t, mux)
		if _, err := env.client.CreateInstance(context.Background(), validCreateRequest()); err == nil {
			t.Fatal("no error")
		}
		if n := env.rec.count(http.MethodPost, "/compute/v1/instances"); n != 1 {
			t.Fatalf("create attempted %d times, want 1", n)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
		})
		env := newTestEnv(t, mux, func(o *options) { o.httpTimeout = 50 * time.Millisecond })
		_, err := env.client.CreateInstance(context.Background(), validCreateRequest())
		if err == nil {
			t.Fatal("no error")
		}
		if n := env.rec.count(http.MethodPost, "/compute/v1/instances"); n != 1 {
			t.Fatalf("create attempted %d times, want 1", n)
		}
		env.assertNoSecret(t, err)
	})
}

func TestCreateInstanceQuotaSlug(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusConflict, exception("create_error_quota_vcpu", "vCPU quota exceeded"))
	})
	env := newTestEnv(t, mux)
	_, err := env.client.CreateInstance(context.Background(), validCreateRequest())
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Slug != "create_error_quota_vcpu" || apiErr.Message != "vCPU quota exceeded" {
		t.Fatalf("got %#v", err)
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatal("409 matched ErrNotFound")
	}
	if !strings.Contains(err.Error(), `slug "create_error_quota_vcpu"`) {
		t.Fatalf("slug not in message: %q (REQ-010)", err)
	}
}

// userDataWithEdgeCases ends with a newline (as cloud-init files do), and
// carries non-ASCII characters and slashes, which encoders escape.
const userDataWithEdgeCases = "#cloud-config\nruncmd:\n- echo 'configuração runner-token-<example>' > /etc/token\n"

// pythonEscape renders s as Python's json.dumps does by default
// (ensure_ascii), plus the "\/" escaping some encoders apply.
func pythonEscape(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	out := string(b[1 : len(b)-1])
	for _, r := range [][2]string{{"ç", `ç`}, {"ã", `ã`}, {"/", `\/`}, {`<`, "<"}, {`>`, ">"}} {
		out = strings.ReplaceAll(out, r[0], r[1])
	}
	return out
}

func leaksUserData(s, encoded string) bool {
	for _, frag := range []string{"runner-token", "configura", "etc/token", `etc\/token`, "cloud-config"} {
		if strings.Contains(s, frag) {
			return true
		}
	}
	for i := 0; i+12 <= len(encoded); i++ {
		if strings.Contains(s, encoded[i:i+12]) {
			return true
		}
	}
	return false
}

func TestCreateErrorNeverEchoesUserData(t *testing.T) {
	raw := userDataWithEdgeCases
	encoded := base64.StdEncoding.EncodeToString([]byte(raw))
	partialLine := "echo 'configuração runner-token-<example>' > /etc/token"
	exceptionBody := func(message string) string {
		return `{"slug":"invalid_user_data","message":"` + message + `","details":{}}`
	}
	cases := []struct {
		name     string
		body     string
		wantSlug string
	}{
		{"pydantic encoded", `{"detail":[{"type":"string_too_long","loc":["body","user_data"],"input":"` + encoded + `"}]}`, ""},
		{"pydantic decoded", `{"detail":[{"loc":["body","user_data"],"input":"` + pythonEscape(raw) + `"}]}`, ""},
		{"plain text, trailing newline trimmed", "invalid user data:\n" + raw, ""},
		{"plain text, ensure_ascii and slash-escaped", "bad input " + pythonEscape(raw), ""},
		{"plain text, partial line", "bad line: " + partialLine + "\n", ""},
		{"exception model, encoded", exceptionBody("bad " + encoded), "invalid_user_data"},
		{"exception model, ensure_ascii and slash-escaped", exceptionBody("bad " + pythonEscape(raw)), "invalid_user_data"},
		{"exception model, trimmed decoded", exceptionBody("bad " + pythonEscape(strings.TrimSpace(raw))), "invalid_user_data"},
		{"exception model, partial line", exceptionBody("bad line: " + pythonEscape(partialLine)), "invalid_user_data"},
		{"exception model, partial base64", exceptionBody("near " + encoded[5:50]), "invalid_user_data"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, c.body)
			})
			env := newTestEnv(t, mux)
			req := validCreateRequest()
			req.UserDataBase64 = encoded
			_, err := env.client.CreateInstance(context.Background(), req)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity || apiErr.Slug != c.wantSlug {
				t.Fatalf("got %#v", err)
			}
			msg := fmt.Sprintf("%v %+v %#v", err, err, err)
			if leaksUserData(msg, encoded) {
				t.Fatalf("user data leaked (SEC-002): %s", msg)
			}
			if c.wantSlug == "" && apiErr.Message != "" {
				t.Fatalf("raw create body kept: %q", apiErr.Message)
			}
			if leaksUserData(env.logs.String(), encoded) {
				t.Fatal("user data logged (SEC-002)")
			}
		})
	}
}

func TestCreateErrorRedactsEchoingSlug(t *testing.T) {
	raw := userDataWithEdgeCases
	encoded := base64.StdEncoding.EncodeToString([]byte(raw))
	cases := []struct {
		name     string
		slug     string
		wantSlug string
	}{
		{"base64 prefix", "bad_" + encoded[:60], redactedSlug},
		{"decoded line", "bad_runcmd:\n- echo 'configuração runner-token-<example>' > /etc/token", redactedSlug},
		{"fragment only", "bad_cloud-config", redactedSlug},
		{"clean quota slug", "create_error_quota_vcpu", "create_error_quota_vcpu"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, http.StatusConflict, exception(c.slug, "vCPU quota exceeded"))
			})
			env := newTestEnv(t, mux)
			req := validCreateRequest()
			req.UserDataBase64 = encoded
			_, err := env.client.CreateInstance(context.Background(), req)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict || apiErr.Slug != c.wantSlug {
				t.Fatalf("got %#v", err)
			}
			msg := fmt.Sprintf("%v %+v %#v %s %q", err, err, err, err, err)
			if leaksUserData(msg, encoded) {
				t.Fatalf("user data leaked through the slug (SEC-002): %s", msg)
			}
			if leaksUserData(env.logs.String(), encoded) {
				t.Fatal("user data logged (SEC-002)")
			}
		})
	}
}

func TestCreateErrorKeepsCleanMessage(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusBadRequest, exception("create_error_quota_vcpu", "vCPU quota exceeded"))
	})
	env := newTestEnv(t, mux)
	req := validCreateRequest()
	req.UserDataBase64 = base64.StdEncoding.EncodeToString([]byte(userDataWithEdgeCases))
	_, err := env.client.CreateInstance(context.Background(), req)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Message != "vCPU quota exceeded" {
		t.Fatalf("clean message dropped: %#v", err)
	}

	r := env.client.createRedaction("%%%")
	if len(r.secrets) != 2 || len(r.sources) != 1 || len(r.fragments) != 0 || !r.strict {
		t.Fatalf("invalid base64 redaction %+v", r)
	}
	if r := env.client.createRedaction(""); len(r.secrets) != 1 || !r.strict {
		t.Fatalf("empty user data redaction %+v", r)
	}
}

func TestRedactBeforeTrim(t *testing.T) {
	secret := "line-secret-value\n"
	r := redaction{secrets: []string{secret}}
	for _, body := range []string{"echo: " + secret, "echo: line-secret-value tail", "  " + secret + "  "} {
		apiErr := newAPIError(http.StatusBadRequest, []byte(body), r)
		if strings.Contains(apiErr.Message, "line-secret") || !strings.Contains(apiErr.Message, redactedText) {
			t.Fatalf("body %q gave %q", body, apiErr.Message)
		}
	}
	if !containsAny("abc", []string{"", "b"}) || containsAny("abc", []string{""}) {
		t.Fatal("containsAny")
	}
	if sharesRun("anything", nil) || !sharesRun(strings.Repeat("z", maxStrictMessage+1), []string{"q"}) ||
		sharesRun("0123456789", []string{"012345678"}) || !sharesRun("x0123456789", []string{"0123456789"}) {
		t.Fatal("sharesRun")
	}
}

func TestDeleteInstance(t *testing.T) {
	var deletes atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /compute/v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("id") {
		case "00000000-0000-4000-8000-000000000404":
			writeJSON(w, http.StatusNotFound, exception("instance_not_found", "gone"))
		case "00000000-0000-4000-8000-000000000503":
			if deletes.Add(1) == 1 {
				writeJSON(w, http.StatusServiceUnavailable, exception("unavailable", "later"))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	env := newTestEnv(t, mux)
	ctx := context.Background()

	for _, deleteIP := range []bool{true, false} {
		if err := env.client.DeleteInstance(ctx, "00000000-0000-4000-8000-000000000001", deleteIP); err != nil {
			t.Fatal(err)
		}
		got := env.rec.all()[len(env.rec.all())-1].URL.Query().Get("delete_public_ip")
		if got != strconv.FormatBool(deleteIP) {
			t.Fatalf("delete_public_ip=%q, want %v (REQ-005)", got, deleteIP)
		}
	}

	err := env.client.DeleteInstance(ctx, "00000000-0000-4000-8000-000000000404", true)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
	assertNoSDKError(t, err)

	if err := env.client.DeleteInstance(ctx, "00000000-0000-4000-8000-000000000503", true); err != nil {
		t.Fatalf("delete not retried: %v", err)
	}
	if deletes.Load() != 2 {
		t.Fatalf("delete attempted %d times, want 2 (REL-001)", deletes.Load())
	}
	if env.limiter.n.Load() != 0 {
		t.Fatal("delete went through the read limiter (D-009)")
	}
}

func TestInitLogs(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances/{id}/init-logs", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "00000000-0000-4000-8000-000000000404" {
			writeJSON(w, http.StatusNotFound, exception("instance_not_found", "gone"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"logs": []string{"line one", "line two"}})
	})
	env := newTestEnv(t, mux)
	ctx := context.Background()

	lines, err := env.client.InitLogs(ctx, "00000000-0000-4000-8000-000000000001", 0)
	if err != nil || len(lines) != 2 || lines[1] != "line two" {
		t.Fatalf("InitLogs: %v %v", lines, err)
	}
	if got := env.rec.all()[0].URL.Query().Get("max-lines-count"); got != "50" {
		t.Fatalf("max-lines-count=%q, want default 50", got)
	}
	if _, err := env.client.InitLogs(ctx, "00000000-0000-4000-8000-000000000001", 20); err != nil {
		t.Fatal(err)
	}
	if got := env.rec.all()[1].URL.Query().Get("max-lines-count"); got != "20" {
		t.Fatalf("max-lines-count=%q", got)
	}
	if _, err := env.client.InitLogs(ctx, "00000000-0000-4000-8000-000000000404", 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

func TestPublicIPs(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /network/v0/public_ips", func(w http.ResponseWriter, r *http.Request) {
		// Both timestamp formats seen on the API (Discovery D).
		writeJSON(w, http.StatusOK, map[string]any{"public_ips": []any{
			map[string]any{
				"id": "00000000-0000-4000-a000-000000000001", "external_id": nil,
				"vpc_id": "00000000-0000-4000-d000-000000000001", "tenant_id": "00000000-0000-4000-0000-00000000aaaa",
				"project_type": "example", "description": nil, "public_ip": "198.51.100.7",
				"port_id": "00000000-0000-4000-9100-000000000007", "created_at": "2026-01-02T03:04:05.123456",
				"updated": "2026-01-02T03:04:05.123456", "status": "attached", "error": nil,
			},
			map[string]any{
				"id": "00000000-0000-4000-a000-000000000002", "public_ip": "198.51.100.8",
				"created_at": "2026-01-02T03:04:05Z", "status": "created",
			},
		}})
	})
	mux.HandleFunc("DELETE /network/v0/public_ips/{id}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "00000000-0000-4000-a000-000000000404" {
			writeJSON(w, http.StatusNotFound, exception("not_found", "gone"))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	env := newTestEnv(t, mux)
	ctx := context.Background()

	ips, err := env.client.ListPublicIPs(ctx)
	if err != nil {
		t.Fatalf("ListPublicIPs: %v", err)
	}
	if len(ips) != 2 {
		t.Fatalf("got %d ips", len(ips))
	}
	if ips[0].PortID != "00000000-0000-4000-9100-000000000007" || ips[0].Address != "198.51.100.7" ||
		ips[0].Status != "attached" || ips[0].VPCID == "" || ips[0].Description != "" {
		t.Fatalf("ip 0: %+v", ips[0])
	}
	if want := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC); !ips[0].CreatedAt.Equal(want) {
		t.Fatalf("created_at %v", ips[0].CreatedAt)
	}
	if want := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC); !ips[1].CreatedAt.Equal(want) || ips[1].PortID != "" {
		t.Fatalf("ip 1: %+v", ips[1])
	}
	if strings.Contains(fmt.Sprintf("%+v", ips), "aaaa") {
		t.Fatal("tenant_id kept in the domain type")
	}

	if err := env.client.DeletePublicIP(ctx, "00000000-0000-4000-a000-000000000001"); err != nil {
		t.Fatal(err)
	}
	if err := env.client.DeletePublicIP(ctx, "00000000-0000-4000-a000-000000000404"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
	if env.limiter.n.Load() != 1 {
		t.Fatalf("limiter waits %d, want 1 (list only)", env.limiter.n.Load())
	}
}

func lookupMux(t *testing.T) *http.ServeMux {
	t.Helper()
	page := func(w http.ResponseWriter, r *http.Request, key string, names []string) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("_offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("_limit"))
		items := []any{}
		for i := offset; i < min(offset+limit, len(names)); i++ {
			items = append(items, map[string]any{"id": fmt.Sprintf("00000000-0000-4000-c000-%012d", i), "name": names[i]})
		}
		if key == "results" {
			writeJSON(w, http.StatusOK, map[string]any{key: items})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{key: items, "meta": map[string]any{"page": map[string]any{"total": len(names)}}})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, instancesPage(0))
	})
	mux.HandleFunc("GET /compute/v1/instance-types", func(w http.ResponseWriter, r *http.Request) {
		page(w, r, "instance_types", []string{"BV1-1-10", "BV2-2-10", "BV4-8-100"})
	})
	mux.HandleFunc("GET /compute/v1/images", func(w http.ResponseWriter, r *http.Request) {
		page(w, r, "images", []string{"cloud-debian-12 LTS", "cloud-ubuntu-24.04 LTS"})
	})
	mux.HandleFunc("GET /compute/v1/images/custom", func(w http.ResponseWriter, r *http.Request) {
		page(w, r, "images", []string{"runner-golden"})
	})
	mux.HandleFunc("GET /profile/v0/ssh-keys", func(w http.ResponseWriter, r *http.Request) {
		page(w, r, "results", []string{"a", "b", "runner-key", "c"})
	})
	return mux
}

func TestValidationReads(t *testing.T) {
	env := newTestEnv(t, lookupMux(t), func(o *options) { o.lookupPage = 2 })
	ctx := context.Background()

	if err := env.client.CheckCredentials(ctx); err != nil {
		t.Fatalf("CheckCredentials: %v", err)
	}
	if got := env.rec.all()[0].URL.Query().Get("_limit"); got != "1" {
		t.Fatalf("credentials check _limit=%q", got)
	}

	checks := []struct {
		name string
		fn   func(context.Context, string) (bool, error)
		arg  string
		want bool
	}{
		{"machine type on page 2", env.client.MachineTypeExists, "BV4-8-100", true},
		{"machine type missing", env.client.MachineTypeExists, "BV1-1", false},
		{"public image", env.client.ImageExists, "cloud-ubuntu-24.04 LTS", true},
		{"custom image", env.client.ImageExists, "runner-golden", true},
		{"image missing", env.client.ImageExists, "cloud-ubuntu", false},
		{"ssh key on page 2", env.client.SSHKeyExists, "runner-key", true},
		{"ssh key missing, keys a multiple of the page", env.client.SSHKeyExists, "runner", false},
	}
	for _, c := range checks {
		got, err := c.fn(ctx, c.arg)
		if err != nil || got != c.want {
			t.Errorf("%s: got %v, %v; want %v", c.name, got, err, c.want)
		}
	}

	all := append(env.rec.all(), env.globalRec.all()...)
	for _, r := range all {
		if r.URL.Query().Has("name") {
			t.Errorf("%s sent a name filter", r.URL.Path)
		}
	}
	if got, want := env.limiter.n.Load(), int64(len(all)); got != want {
		t.Fatalf("limiter waits %d, requests %d: every validation read must be limited", got, want)
	}
}

func TestSSHKeysUseGlobalEndpoint(t *testing.T) {
	env := newTestEnv(t, lookupMux(t))
	ctx := context.Background()

	if _, err := env.client.SSHKeyExists(ctx, "runner-key"); err != nil {
		t.Fatal(err)
	}
	if err := env.client.CheckCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := env.client.ListInstances(ctx); err != nil {
		t.Fatal(err)
	}
	if env.globalRec.count(http.MethodGet, "/profile/v0/ssh-keys") != 1 || env.rec.count(http.MethodGet, "/profile") != 0 {
		t.Fatal("ssh keys not read from the global endpoint (D-043)")
	}
	if env.rec.count(http.MethodGet, "/compute") != 2 || env.globalRec.count(http.MethodGet, "/compute") != 0 {
		t.Fatal("regional reads moved to the global endpoint: the SSH key client must have its own core client (M12)")
	}
}

func TestValidationReadErrors(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			mux := http.NewServeMux()
			for _, p := range []string{"/compute/v1/instances", "/compute/v1/instance-types", "/compute/v1/images", "/compute/v1/images/custom", "/profile/v0/ssh-keys"} {
				mux.HandleFunc("GET "+p, func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, status, exception(http.StatusText(status), http.StatusText(status)))
				})
			}
			env := newTestEnv(t, mux)
			ctx := context.Background()

			errs := make([]error, 0, 4)
			errs = append(errs, env.client.CheckCredentials(ctx))
			for _, fn := range []func(context.Context, string) (bool, error){
				env.client.MachineTypeExists, env.client.ImageExists, env.client.SSHKeyExists,
			} {
				ok, err := fn(ctx, "x")
				if ok {
					t.Fatal("found on error")
				}
				errs = append(errs, err)
			}
			for i, err := range errs {
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != status {
					t.Errorf("call %d: got %v, want *APIError %d (D-043)", i, err, status)
				}
				assertNoSDKError(t, err)
			}
			env.assertNoSecret(t, errs...)
		})
	}
}

func TestLookupIncompleteListing(t *testing.T) {
	mux := http.NewServeMux()
	short := func(key string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, http.StatusOK, map[string]any{key: []any{map[string]any{"name": "other"}}, "meta": map[string]any{"page": map[string]any{"total": 9}}})
		}
	}
	mux.HandleFunc("GET /compute/v1/instance-types", short("instance_types"))
	mux.HandleFunc("GET /compute/v1/images", short("images"))
	env := newTestEnv(t, mux, func(o *options) { o.lookupPage = 2 })
	ctx := context.Background()
	if _, err := env.client.MachineTypeExists(ctx, "x"); !errors.Is(err, ErrIncompleteListing) {
		t.Fatalf("machine types: %v", err)
	}
	if _, err := env.client.ImageExists(ctx, "x"); !errors.Is(err, ErrIncompleteListing) {
		t.Fatalf("images: %v", err)
	}
}

func TestLimiterAppliesToReadsOnly(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, instancesPage(0))
	})
	mux.HandleFunc("GET /compute/v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, instanceJSON(1))
	})
	mux.HandleFunc("GET /compute/v1/instances/{id}/init-logs", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"logs": []string{}})
	})
	mux.HandleFunc("GET /network/v0/public_ips", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"public_ips": []any{}})
	})
	mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]string{"id": "00000000-0000-4000-8000-000000000001"})
	})
	mux.HandleFunc("DELETE /", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	env := newTestEnv(t, mux)
	ctx := context.Background()
	id := "00000000-0000-4000-8000-000000000001"

	if _, err := env.client.CreateInstance(ctx, validCreateRequest()); err != nil {
		t.Fatal(err)
	}
	if err := env.client.DeleteInstance(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	if err := env.client.DeletePublicIP(ctx, id); err != nil {
		t.Fatal(err)
	}
	if n := env.limiter.n.Load(); n != 0 {
		t.Fatalf("writes waited on the limiter %d times (D-009)", n)
	}

	if _, err := env.client.ListInstances(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := env.client.GetInstance(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := env.client.InitLogs(ctx, id, 5); err != nil {
		t.Fatal(err)
	}
	if _, err := env.client.ListPublicIPs(ctx); err != nil {
		t.Fatal(err)
	}
	if n := env.limiter.n.Load(); n != 4 {
		t.Fatalf("reads waited on the limiter %d times, want 4 (D-021)", n)
	}
}

func TestDefaultLimiterRate(t *testing.T) {
	l, ok := newReadLimiter().(*rate.Limiter)
	if !ok {
		t.Fatalf("unexpected limiter %T", newReadLimiter())
	}
	if l.Limit() != rate.Limit(5) || l.Burst() != 10 {
		t.Fatalf("limit %v burst %d, want 5/s burst 10 (D-026, M11)", l.Limit(), l.Burst())
	}
}

func TestAPIKeyNeverLogged(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		// A server that echoes the key back must not leak it either.
		writeJSON(w, http.StatusBadRequest, exception("bad_request", "invalid key "+r.Header.Get("X-API-Key")))
	})
	mux.HandleFunc("GET /network/v0/public_ips", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, "<html>proxy saw "+r.Header.Get("X-API-Key")+"</html>")
	})
	mux.HandleFunc("POST /compute/v1/instances", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"detail": []any{map[string]any{"msg": "bad"}}})
	})
	env := newTestEnv(t, mux)
	ctx := context.Background()

	_, err1 := env.client.GetInstance(ctx, "00000000-0000-4000-8000-000000000001")
	_, err2 := env.client.ListPublicIPs(ctx)
	_, err3 := env.client.CreateInstance(ctx, validCreateRequest())
	for _, err := range []error{err1, err2, err3} {
		if err == nil {
			t.Fatal("expected an error")
		}
		assertNoSDKError(t, err)
	}
	if !strings.Contains(err1.Error(), redactedText) {
		t.Fatalf("echoed key not redacted: %q", err1)
	}
	var apiErr *APIError
	if !errors.As(err3, &apiErr) || apiErr.StatusCode != http.StatusUnprocessableEntity || apiErr.Message != "" {
		t.Fatalf("raw create body must be dropped (SEC-002): %#v", err3)
	}
	env.assertNoSecret(t, err1, err2, err3)

	logs := env.logs.String()
	if !strings.Contains(logs, "making request") {
		t.Fatalf("SDK logs not bridged to hclog:\n%s", logs)
	}
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if !strings.Contains(line, "[DEBUG]") {
			t.Fatalf("SDK log above debug level (FACT-B2): %s", line)
		}
	}
	if strings.Contains(logs, validCreateRequest().UserDataBase64) {
		t.Fatal("user data logged (SEC-002)")
	}
}

// keyFragments returns every substring of the key of at least 6 characters
// that is long enough to be a meaningful leak.
func leaksKeyFragment(s string) bool {
	for n := 6; n <= len(testAPIKey); n++ {
		for i := 0; i+n <= len(testAPIKey); i++ {
			if strings.Contains(s, testAPIKey[i:i+n]) {
				return true
			}
		}
	}
	return false
}

func TestRedactBeforeTruncate(t *testing.T) {
	for pad := maxRawMessage - len(testAPIKey) - 2; pad <= maxRawMessage+2; pad++ {
		body := strings.Repeat("x", pad) + testAPIKey + strings.Repeat("y", 40)
		apiErr := newAPIError(http.StatusBadGateway, []byte(body), redaction{secrets: []string{testAPIKey}})
		if leaksKeyFragment(apiErr.Message) || leaksKeyFragment(apiErr.Error()) {
			t.Fatalf("pad %d: key fragment survived truncation: %q", pad, apiErr.Message)
		}
		if len(apiErr.Message) > maxRawMessage+3 {
			t.Fatalf("pad %d: not truncated (%d)", pad, len(apiErr.Message))
		}
	}

	// Same through the HTTP path, with the key straddling the cut point.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /compute/v1/instances/{id}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, strings.Repeat("x", maxRawMessage-10)+r.Header.Get("X-API-Key")+"tail")
	})
	env := newTestEnv(t, mux)
	_, err := env.client.GetInstance(context.Background(), "00000000-0000-4000-8000-000000000001")
	if err == nil || leaksKeyFragment(err.Error()) || leaksKeyFragment(env.logs.String()) {
		t.Fatalf("key fragment leaked: %v", err)
	}
}

func TestTranslateErrorTransport(t *testing.T) {
	secrets := redaction{secrets: []string{testAPIKey}}
	err := translateError("op", &sdkclient.RetryError{LastError: fmt.Errorf("dial https://example.invalid?k=%s: refused", testAPIKey), Retries: 3}, secrets)
	if strings.Contains(err.Error(), testAPIKey) || !strings.Contains(err.Error(), "after 3 attempts") {
		t.Fatalf("got %q", err)
	}
	assertNoSDKError(t, err)
	if err := translateError("op", &sdkclient.RetryError{Retries: 2}, secrets); err == nil || !strings.Contains(err.Error(), "2 attempts") {
		t.Fatalf("got %v", err)
	}
	if translateError("op", nil, secrets) != nil {
		t.Fatal("nil error translated")
	}
	httpErr := &sdkclient.HTTPError{StatusCode: 500, Body: []byte(`{"slug":"x","message":"y"}`), Response: &http.Response{
		Request: &http.Request{Header: http.Header{"X-Api-Key": {testAPIKey}}},
	}}
	err = translateError("op", fmt.Errorf("wrapped: %w", httpErr), secrets)
	assertNoSDKError(t, err)
	if strings.Contains(fmt.Sprintf("%#v", err), testAPIKey) {
		t.Fatal("request headers reachable")
	}
	if redact("abc", nil) != "abc" || redact("abc", []string{""}) != "abc" {
		t.Fatal("empty secret redacted")
	}
	if got := redact(`a\"b <c>`, []string{`a"b <c>`}); got != redactedText {
		t.Fatalf("escaped form not redacted: %q", got)
	}
	if !errors.Is(&APIError{StatusCode: 404}, ErrNotFound) || errors.Is(&APIError{StatusCode: 410}, ErrNotFound) {
		t.Fatal("APIError.Is")
	}
	if got := (&APIError{StatusCode: 500}).Error(); got != "magalu api: status 500" {
		t.Fatalf("got %q", got)
	}
}
