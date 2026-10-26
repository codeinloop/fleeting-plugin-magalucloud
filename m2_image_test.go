//go:build integration

package magalucloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

const m2T09ImageURL = "https://cloud-images.ubuntu.com/noble/current/noble-server-cloudimg-amd64.img"

const (
	m2T09SetupWait = 3 * time.Minute

	m2T09ImportBound = m2HTTPTimeout + 10*time.Second
	m2T09ImportWait  = 20 * time.Minute

	m2T09InitWait    = 3 * time.Minute
	m2T09CreateBound = m2HTTPTimeout + 10*time.Second

	m2T09RunningWait  = 10 * time.Minute
	m2T09DecreaseWait = 3 * time.Minute
	m2T09GoneWait     = 5 * time.Minute

	m2T09ImageGoneWait = 5 * time.Minute
	m2T09Margin        = 15 * time.Minute
)

const m2T09VMLifetime = m2T09CreateBound + m2T09RunningWait + m2T09DecreaseWait + m2T09GoneWait

const m2T09WorstCase = m2T09SetupWait + m2T09ImportBound + m2T09ImportWait + m2T09InitWait + m2T09VMLifetime + m2T09ImageGoneWait

const m2T09ImageLifetime = m2T09WorstCase - m2T09SetupWait

var (
	m2T09Need         = m2T09WorstCase + m2T09Margin
	m2T09ImagePoll    = m2SlowPoll
	m2T09Poll         = m2StatePoll
	m2T09ImportFor    = m2T09ImportWait
	m2T09RunningFor   = m2T09RunningWait
	m2T09GoneFor      = m2T09GoneWait
	m2T09ImageGoneFor = m2T09ImageGoneWait
)

func TestM2_T09_CustomImage(t *testing.T) {
	m2RunT09(t, m2Setup(t))
}

type m2T09 struct {
	env   *m2Env
	plog  *m2LogBuffer
	group string

	image, imageID string

	refused string

	importTrans []m2Transition
	importTook  time.Duration
	active      bool
	sizes       string

	initOK, customListed bool

	vmID, vmName string
	vmCreates    int
	vmTrans      []m2Transition
	ran          bool
	ranAfter     time.Duration

	vmImage   string
	vmGone    bool
	imageGone bool
}

func m2RunT09(t *testing.T, env *m2Env) {
	deadline, hasDeadline := t.Deadline()
	if err := m2CheckDeadline(time.Now(), deadline, hasDeadline, m2T09Need, "T09"); err != nil {
		t.Fatal(err)
	}
	if env.cfg.MachineType != m2DefaultMachineType {
		t.Fatalf("T09 runs only with M2_MACHINE_TYPE %s, which its cost is priced for", m2DefaultMachineType)
	}
	if env.cfg.SSHKeyName == "" {
		t.Fatal("M2_SSH_KEY_NAME is empty: set it to the name of the SSH key registered in the console")
	}
	p := &m2T09{env: env, plog: &m2LogBuffer{}, group: env.cfg.GroupName(), image: m2Prefix + "img-" + env.cfg.Session}
	ctx, cancel := context.WithTimeout(t.Context(), m2T09SetupWait)
	err := m2ClaimSession(ctx, env)
	cancel()
	if err != nil {
		m2Fatalf(t, "claiming the session, nothing armed or created: %v", err)
	}

	t.Cleanup(func() { p.reportUsage(t) })
	m2ArmCleanup(t, env)
	env.sum.Addf("T09 worst case: 1 custom image living at most %s, not priced; 1 VM without a public IP living at most %s: R$ %.4f at the BV1-1-10 price",
		m2T09ImageLifetime, m2T09VMLifetime, m2WorstVMCost(1, m2T09VMLifetime))

	t.Run("Import", p.importImage)
	if p.active {
		t.Run("VM", p.vm)
	}
	if p.imageID != "" {
		t.Run("DeleteImage", p.deleteImage)
	}
	p.report(t)
}

func (p *m2T09) readImage(ctx context.Context) (string, error) {
	img, err := p.env.client.GetCustomImage(ctx, p.imageID)
	if m2IsNotFound(err) {
		return m2Gone, nil
	}
	if err != nil {
		return "", err
	}
	return string(img.Status), nil
}

func m2ImageSettled(st string) bool {
	switch st {
	case "active", m2Gone, "deleted", "deleting", "deleting_error", "importing_error", "invalid_image", "error":
		return true
	}
	return false
}

func (p *m2T09) importImage(t *testing.T) {
	env := p.env
	ctx, cancel := context.WithTimeout(t.Context(), m2T09ImportBound)
	start := time.Now()
	id, err := m2CreateCustomImage(ctx, env, p.image, m2T09ImageURL)
	cancel()
	if errors.Is(err, errM2Halted) {
		m2Errorf(t, "T09 the import was not sent: %v", err)
		return
	}
	if id == "" {
		status := m2Status(err)
		var apiErr *m2APIError
		slug := ""
		if errors.As(err, &apiErr) {
			slug = apiErr.Slug
		}
		if status >= http.StatusBadRequest && status < http.StatusInternalServerError {
			p.refused = fmt.Sprintf("HTTP %d, slug %q", status, slug)
			m2Errorf(t, "T09 finding: the API refused the import, %s; no other source is tried", p.refused)
			return
		}
		m2Errorf(t, "T09 the import failed: %v", err)
		return
	}
	if err != nil {
		m2Errorf(t, "T09 import: %v", err)
	}
	p.imageID = id
	p.importTrans, _ = m2Watch(t.Context(), m2T09ImagePoll, m2T09ImportFor, p.readImage, m2ImageSettled)
	p.importTook = time.Since(start)
	if len(p.importTrans) > 0 && p.importTrans[len(p.importTrans)-1].State == "active" {
		p.active = true
		p.sizes = p.readSizes(t.Context())
		return
	}
	m2Errorf(t, "T09 the image is not active after %s: %s", m2T09ImportFor, m2Transitions(p.importTrans))
}

func (p *m2T09) vm(t *testing.T) {
	env := p.env
	pc := m2PluginConfig(env.cfg, p.group, 1, false)
	pc["image"] = p.image
	pc["creation_timeout"] = m2T09RunningWait.String()
	ctx, cancel := context.WithTimeout(t.Context(), m2T09InitWait)
	g, wire, err := m2InitPlugin(ctx, env, pc, m2PluginJSONLogger(env, p.plog))
	cancel()
	if err != nil {
		m2Errorf(t, "T09 plugin Init with the custom image: %s", m2PluginError(err))
		return
	}
	p.initOK = true
	p.customListed = slices.ContainsFunc(wire.Requests(), func(r m2WireRequest) bool {
		return r.Method == http.MethodGet && strings.HasSuffix(r.Path, "/compute/v1/images/custom")
	})
	if !p.customListed {
		m2Errorf(t, "T09 the plugin's Init did not read the custom image list")
	}
	if env.halt.Raised() {
		m2Errorf(t, "T09 the watchdog fired: no VM is created")
		return
	}
	if err := env.ledger.PluginCreate(p.group, 1); err != nil {
		m2Errorf(t, "T09 recording the plugin create, nothing created: %v", err)
		return
	}

	mark := p.plog.Len()
	cctx, ccancel := context.WithTimeout(t.Context(), m2T09CreateBound)
	ictx, unbind := env.halt.Bind(cctx)
	accepted, err := g.Increase(ictx, 1)
	unbind()
	ccancel()
	p.vmCreates = wire.Creates()
	created := m2JSONCreated(p.plog.Since(mark))
	for _, c := range created {
		if lerr := env.ledger.CreatedAt(m2TypeVM, c[1], c[0], 0, time.Now()); lerr != nil {
			m2Errorf(t, "recording a plugin VM: %v", lerr)
		}
	}
	if accepted != 1 || len(created) != 1 {
		m2Errorf(t, "T09 Increase(1) returned %d accepted and %d VMs logged as created, error %s",
			accepted, len(created), m2ErrString(err))
		return
	}
	p.vmID, p.vmName = created[0][0], created[0][1]

	read := func(ctx context.Context) (string, error) {
		inst, err := env.client.GetInstance(ctx, p.vmID)
		if m2IsNotFound(err) {
			return m2Gone, nil
		}
		if err != nil {
			return "", err
		}
		p.vmImage = "unknown"
		if inst.Image != nil && inst.Image.ID != "" {
			p.vmImage = fmt.Sprint(inst.Image.ID == p.imageID)
		}
		return inst.State + "/" + inst.Status, nil
	}
	p.vmTrans, _ = m2Watch(t.Context(), m2T09Poll, m2T09RunningFor, read, m2CreateDone)
	if n := len(p.vmTrans); n > 0 && m2Running(p.vmTrans[n-1].State) {
		p.ran, p.ranAfter = true, p.vmTrans[n-1].At
	}
	if !p.ran {
		m2Errorf(t, "T09 the VM did not reach running within %s of its create: %s", m2T09RunningFor, m2Transitions(p.vmTrans))
	} else {
		states := map[string]provider.State{}
		if err := g.Update(t.Context(), func(id string, st provider.State) { states[id] = st }); err != nil {
			m2Errorf(t, "plugin Update: %s", m2PluginError(err))
		}
		if states[p.vmID] != provider.StateRunning {
			m2Errorf(t, "T09 the plugin reports the running VM as %q", states[p.vmID])
		}
	}

	dctx, dcancel := context.WithTimeout(t.Context(), m2T09DecreaseWait)
	done, err := g.Decrease(dctx, []string{p.vmID})
	dcancel()
	if len(done) != 1 {
		m2Errorf(t, "T09 Decrease of the VM: %s", m2ErrString(err))
	}
	_, p.vmGone = m2Watch(t.Context(), m2T09Poll, m2T09GoneFor, read, m2IsGone)
	if !p.vmGone {
		m2Errorf(t, "T09 the VM still exists %s after its delete: the session cleanup takes over", m2T09GoneFor)
		return
	}
	if err := env.ledger.Deleted(m2TypeVM, p.vmName, p.vmID); err != nil {
		m2Errorf(t, "recording a deletion: %v", err)
	}
}

func (p *m2T09) deleteImage(t *testing.T) {
	env := p.env
	ctx, cancel := context.WithTimeout(t.Context(), m2T09ImageGoneFor)
	defer cancel()
	if err := env.client.DeleteCustomImage(ctx, p.imageID); err != nil && !m2IsNotFound(err) {
		m2Errorf(t, "T09 deleting the custom image: %v", err)
	}
	_, p.imageGone = m2Watch(ctx, m2T09ImagePoll, m2T09ImageGoneFor, p.readImage, func(st string) bool {
		return st == m2Gone || st == "deleted"
	})
	if !p.imageGone {
		m2Errorf(t, "T09 the custom image still exists %s after its delete: the session cleanup takes over", m2T09ImageGoneFor)
		return
	}
	if err := env.ledger.Deleted(m2TypeImage, p.image, p.imageID); err != nil {
		m2Errorf(t, "recording a deletion: %v", err)
	}
}

func (p *m2T09) readSizes(ctx context.Context) string {
	bctx, body := m2WithBody(ctx)
	if _, err := p.env.client.GetCustomImage(bctx, p.imageID); err != nil {
		return "not read: " + m2ErrString(err)
	}
	return m2ImageSizes(body.Bytes())
}

func m2SizeField(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasPrefix(lower, "requirements.") || strings.Contains(lower, "size") || strings.Contains(lower, "bytes")
}

func m2ImageSizes(raw []byte) string {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return "the answer is not a JSON object"
	}
	var sizes []string
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for _, k := range slices.Sorted(maps.Keys(x)) {
				walk(strings.TrimPrefix(path+"."+k, "."), x[k])
			}
		case json.Number:
			if m2SizeField(path) {
				sizes = append(sizes, path+"="+x.String())
			}
		case string:
			if m2SizeField(path) {
				sizes = append(sizes, fmt.Sprintf("%s=%q", path, x))
			}
		}
	}
	walk("", doc)
	out := "none"
	if len(sizes) > 0 {
		out = strings.Join(sizes, ", ")
	}
	out += "; answer keys " + strings.Join(slices.Sorted(maps.Keys(doc)), ", ")
	if md, ok := doc["metadata"].(map[string]any); ok {
		out += "; metadata keys " + strings.Join(slices.Sorted(maps.Keys(md)), ", ")
	}
	return out
}

func (p *m2T09) report(t *testing.T) {
	sum := p.env.sum
	switch {
	case p.refused != "":
		sum.Addf("T09 finding: the API refused the import of the Ubuntu 24.04 cloud image, %s; no other source was tried", p.refused)
	case p.imageID == "":
		sum.Addf("T09 import: no image was created")
	default:
		outcome := "not active"
		if p.active {
			outcome = "active"
		}
		sum.Addf("T09 import: accepted, %s %s after the request; statuses %s", outcome, p.importTook.Round(time.Second), m2Transitions(p.importTrans))
	}
	if p.active {
		sum.Addf("T09 image size fields: %s", p.sizes)
		sum.Addf("T09 plugin Init with image set to the custom image's name: ok %v, custom image list read %v", p.initOK, p.customListed)
	}
	if p.vmCreates > 0 {
		sum.Addf("T09 VM: %d create on the wire; states %s; the VM's image is the custom image: %s; reached running %v, %s after its create; gone (404) after Decrease %v",
			p.vmCreates, m2Transitions(p.vmTrans), p.vmImage, p.ran, p.ranAfter.Round(time.Second), p.vmGone)
	}
	if p.imageID != "" {
		sum.Addf("T09 custom image deleted and gone (404): %v", p.imageGone)
	}
	if p.active && p.initOK && p.customListed && p.ran && p.vmGone && p.imageGone {
		sum.Addf("T09 result: the plugin created a VM from a custom image named in its config")
		return
	}
	sum.Addf("T09 result: not confirmed")
	m2Errorf(t, "T09 is not confirmed")
}

func (p *m2T09) reportUsage(t *testing.T) {
	idx, err := m2SessionLedger(p.env)
	if err != nil {
		p.env.sum.Addf("usage: reading the ledger: %v", err)
		return
	}
	now := time.Now()
	u := m2SummarizeUsage(p.env, idx, now)
	img := m2UsageOf(idx, m2TypeImage, now)
	longest := m2LongestVMLife(idx, now)
	p.env.sum.Addf("usage: T09 %d VMs, %.0f VM-seconds, estimated R$ %.4f; longest VM lifetime %s (bound %s); custom images %d, %.0f seconds, %d without a confirmed deletion",
		u.VMs, u.Seconds, u.Cost(), longest.Round(time.Second), m2T09VMLifetime, img.VMs, img.Seconds, img.Open)
	if longest > m2T09VMLifetime {
		m2Errorf(t, "the VM of T09 lived %s, past the %s bound", longest.Round(time.Second), m2T09VMLifetime)
	}
}

func m2FakeT09(t *testing.T, tenant *m2Fake) (*m2Fake, *m2Env, bool) {
	t.Helper()
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	passed := t.Run("T09", func(t *testing.T) { m2RunT09(t, env) })
	m2FakeAudit(t, f, env)
	return f, env, passed
}

func TestM2_FakeT09CustomImage(t *testing.T) {
	f, env, passed := m2FakeT09(t, m2FakeTenant())
	if !passed {
		t.Error("T09 failed against a tenant that imports the image")
	}
	m2WantLines(t, env,
		"T09 worst case: 1 custom image living at most 48m20s, not priced; 1 VM without a public IP living at most 19m10s: R$ 0.0153",
		"T09 import: accepted, active 0s after the request; statuses [pending@0s importing@0s active@0s]",
		"T09 image size fields: metadata.size=618659840, metadata.virtual_size=3758096384, requirements.disk=10, requirements.ram=1, requirements.vcpu=1; "+
			"answer keys id, license, metadata, name, platform, requirements, status; metadata keys format, size, virtual_size",
		"T09 plugin Init with image set to the custom image's name: ok true, custom image list read true",
		"T09 VM: 1 create on the wire; states [running/completed@0s]; the VM's image is the custom image: true; reached running true, 0s after its create; gone (404) after Decrease true",
		"T09 custom image deleted and gone (404): true",
		"T09 result: the plugin created a VM from a custom image named in its config",
		"usage: T09 1 VMs",
	)
	writes := m2FakeWrites(f.Requests())
	for w, n := range map[string]int{
		"POST /compute/v1/images/custom (helper)":        1,
		"POST /compute/v1/instances (plugin)":            1,
		"DELETE /compute/v1/instances/{id} (plugin)":     1,
		"DELETE /compute/v1/images/custom/{id} (helper)": 1,
		"POST /compute/v1/instances (helper)":            0,
		"DELETE /compute/v1/instances/{id} (helper)":     0,
	} {
		if got := m2CountWrites(writes, w); got != n {
			t.Errorf("%d x %s, want %d", got, w, n)
		}
	}
}

func m2ChildT09(tenant func() *m2Fake) func(*testing.T) m2ChildReport {
	return func(t *testing.T) m2ChildReport {
		f := m2InstallFake(t, tenant())
		env := m2FakeEnv(t, f, m2FakeSession)
		return m2ChildReport{Runs: []m2ChildRun{m2ChildSession(t, f, env, "T09", m2RunT09)}}
	}
}

func m2FakeT09Tenant(set func(*m2Fake)) func() *m2Fake {
	return func() *m2Fake {
		tenant := m2FakeTenant()
		set(tenant)
		return tenant
	}
}

func childT09(t *testing.T, scenario, want string, writes map[string]int) {
	t.Helper()
	run := m2RunChild(t, scenario, 5*time.Minute).Run(t, "T09")
	if run.Passed {
		t.Errorf("T09 passed in scenario %s", scenario)
	}
	for w, n := range writes {
		if got := m2CountWrites(run.Writes, w); got != n {
			t.Errorf("%d x %s, want %d", got, w, n)
		}
	}
	if !slices.ContainsFunc(run.Summary, func(l string) bool { return strings.Contains(l, want) }) {
		t.Errorf("the summary lacks %q: %q", want, run.Summary)
	}
	if !slices.Contains(run.Summary, "T09 result: not confirmed") {
		t.Errorf("the summary does not say T09 is not confirmed: %q", run.Summary)
	}
	for _, p := range run.Problems {
		t.Error(p)
	}
}

func TestM2_FakeT09ImportRefused(t *testing.T) {
	childT09(t, "t09-import-refused",
		`T09 finding: the API refused the import of the Ubuntu 24.04 cloud image, HTTP 403, slug "fake_image_refused"; no other source was tried`,
		map[string]int{"POST /compute/v1/images/custom (helper)": 1, "POST /compute/v1/instances (plugin)": 0})
}

func TestM2_FakeT09ImportFails(t *testing.T) {
	childT09(t, "t09-import-fails", "T09 import: accepted, not active 0s after the request; statuses [pending@0s importing@0s importing_error@0s]",
		map[string]int{"POST /compute/v1/instances (plugin)": 0, "DELETE /compute/v1/images/custom/{id} (helper)": 1})
}

func TestM2_FakeT09ImageLeftToTheCleanup(t *testing.T) {
	childT09(t, "t09-image-delete-refused",
		"cleanup: image: selected 0, deleted 1, failed 0, deleting 0, left 0, m2t- named but not selectable 1; ledger records read by ID 1, gone 0, not confirmed deleted 0",
		map[string]int{"POST /compute/v1/instances (plugin)": 1, "DELETE /compute/v1/images/custom/{id} (helper)": 2})
}

func TestM2_FakeLedgerSweepImages(t *testing.T) {
	f := m2InstallFake(t, m2FakeTenant())
	env := m2FakeEnv(t, f, m2FakeSession)
	importing := &m2FakeImage{ID: "00000000-0000-4000-c000-000000000901", Name: "m2t-img-" + m2FakeSession, Status: "importing"}
	renamed := &m2FakeImage{ID: "00000000-0000-4000-c000-000000000902", Name: "golden-copy", Status: "importing"}
	f.mu.Lock()
	f.images = append(f.images, importing, renamed)
	f.mu.Unlock()
	if err := errors.Join(
		env.ledger.Created(m2TypeImage, importing.Name, importing.ID, http.StatusAccepted),
		env.ledger.Created(m2TypeImage, "m2t-img-"+m2FakeSession+"b", renamed.ID, http.StatusAccepted),
	); err != nil {
		t.Fatal(err)
	}

	dry := m2FakeSweepCleanup(t.Context(), env, false)
	for _, r := range f.Requests() {
		if r.Method != http.MethodGet {
			t.Errorf("a dry run sent %s %s", r.Method, r.Path)
		}
	}
	notTouched := "image m2t-img-" + m2FakeSession + "b: name without the m2t- prefix, not touched"
	if got, want := dry.UnconfirmedNames, []string{"image m2t-img-" + m2FakeSession + ": dry run", notTouched}; !slices.Equal(got, want) {
		t.Errorf("dry run unconfirmed = %q, want %q", got, want)
	}

	rep := m2FakeSweepCleanup(t.Context(), env, true)
	if c := rep.count(m2TypeImage); c.Checked != 2 || c.Deleted != 1 || c.Unconfirmed != 1 || rep.Left() != 1 {
		t.Errorf("image counts %+v, left %d; want 2 read by ID, 1 deleted, 1 not confirmed and left", *c, rep.Left())
	}
	if !slices.Equal(rep.UnconfirmedNames, []string{notTouched}) {
		t.Errorf("unconfirmed = %q", rep.UnconfirmedNames)
	}
	for _, r := range f.Requests() {
		if r.Method == http.MethodDelete && strings.Contains(r.Path, renamed.ID) {
			t.Errorf("the cleanup sent %s %s", r.Method, r.Path)
		}
	}
	f.mu.Lock()
	gone, renamedGone := importing.Gone, renamed.Gone
	renamed.Gone = true
	f.mu.Unlock()
	if !gone || renamedGone {
		t.Errorf("importing image deleted %v, renamed image deleted %v; want true, false", gone, renamedGone)
	}
	m2FakeAudit(t, f, env)
}

func TestM2_T09Helpers(t *testing.T) {
	for raw, want := range map[string]string{
		`{"id":"i","requirements":{"disk":10,"ram":1,"vcpu":1},"metadata":null}`:       "requirements.disk=10, requirements.ram=1, requirements.vcpu=1; answer keys id, metadata, requirements",
		`{"id":"i","metadata":{"image_size":"2 GB","format":"qcow2"},"size_bytes":42}`: `metadata.image_size="2 GB", size_bytes=42; answer keys id, metadata, size_bytes; metadata keys format, image_size`,
		`{"id":"i"}`: "none; answer keys id",
		`[]`:         "the answer is not a JSON object",
		``:           "the answer is not a JSON object",
	} {
		if got := m2ImageSizes([]byte(raw)); got != want {
			t.Errorf("m2ImageSizes(%s) = %q, want %q", raw, got, want)
		}
	}
	if m2T09VMLifetime != 19*time.Minute+10*time.Second || m2T09WorstCase != 51*time.Minute+20*time.Second ||
		m2SuggestTimeout(m2T09WorstCase+m2T09Margin) != 70 {
		t.Errorf("T09 VM lifetime %s, worst case %s, suggested -timeout %dm; want 19m10s, 51m20s and 70m",
			m2T09VMLifetime, m2T09WorstCase, m2SuggestTimeout(m2T09WorstCase+m2T09Margin))
	}
	for st, settled := range map[string]bool{"pending": false, "importing": false, "creating": false, "active": true,
		"importing_error": true, "invalid_image": true, "error": true, m2Gone: true, "deleting": true} {
		if m2ImageSettled(st) != settled {
			t.Errorf("m2ImageSettled(%q) = %v", st, !settled)
		}
	}
}

func TestM2_FakeLedgerSweepImageNotGone(t *testing.T) {
	tenant := m2FakeTenant()
	tenant.imageStuckDeleting = true
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	img := &m2FakeImage{ID: "00000000-0000-4000-c000-000000000903", Name: "m2t-img-" + m2FakeSession, Status: "importing"}
	f.mu.Lock()
	f.images = append(f.images, img)
	f.mu.Unlock()
	if err := env.ledger.Created(m2TypeImage, img.Name, img.ID, http.StatusAccepted); err != nil {
		t.Fatal(err)
	}
	rep := m2FakeSweepCleanup(t.Context(), env, true)
	want := "image " + img.Name + ": still exists 200ms after its delete"
	if c := rep.count(m2TypeImage); c.Deleted != 0 || c.Unconfirmed != 1 || rep.Left() != 1 || !slices.Contains(rep.UnconfirmedNames, want) {
		t.Errorf("image counts %+v, left %d, unconfirmed %q; want the image still deleting not confirmed and left", *c, rep.Left(), rep.UnconfirmedNames)
	}
	idx, err := m2ReadLedgerFiles(env.cfg.LedgerPath())
	if err != nil {
		t.Fatal(err)
	}
	if rec, _ := idx.Lookup(m2TypeImage, img.ID); rec.Deleted {
		t.Error("the ledger records the deletion of an image still there")
	}
	f.mu.Lock()
	img.Gone = true
	f.mu.Unlock()
	m2FakeAudit(t, f, env)
}

func TestM2_FakeClaimSeesTheSessionImage(t *testing.T) {
	const id = "00000000-0000-4000-d000-000000000063"
	tenant := m2FakeTenant()
	tenant.images = append(tenant.images, &m2FakeImage{ID: id, Name: "m2t-img-" + m2FakeSession, Status: "active"})
	f := m2InstallFake(t, tenant)
	env := m2FakeEnv(t, f, m2FakeSession)
	if err := m2ClaimSession(t.Context(), env); err == nil || !strings.Contains(err.Error(), "already has 1 resources") {
		t.Errorf("m2ClaimSession() = %v, want the session's image to block the claim", err)
	}
	m2FakeAudit(t, f, env, id)
}
