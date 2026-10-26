//go:build integration

package magalucloud

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	m2TypeVM            = "vm"
	m2TypePublicIP      = "public_ip"
	m2TypeSnapshot      = "snapshot"
	m2TypeImage         = "image"
	m2TypeSecurityGroup = "security_group"
)

var m2Types = []string{m2TypeVM, m2TypePublicIP, m2TypeSnapshot, m2TypeImage, m2TypeSecurityGroup}

const (
	m2EventIntent       = "intent"
	m2EventCreated      = "created"
	m2EventCreateFailed = "create_failed"
	m2EventAddress      = "address"
	m2EventDeleted      = "deleted"

	m2EventPluginCreate = "plugin_create"
)

var errM2Halted = errors.New("the watchdog stopped new creates before the test deadline")

type m2LedgerEntry struct {
	Event   string `json:"event"`
	Type    string `json:"type"`
	Name    string `json:"name,omitempty"`
	ID      string `json:"id,omitempty"`
	Region  string `json:"region,omitempty"`
	Address string `json:"address,omitempty"`

	HTTPStatus int `json:"http_status,omitempty"`

	Ambiguous bool `json:"ambiguous,omitempty"`

	Resolved bool `json:"resolved,omitempty"`

	Requested int        `json:"requested,omitempty"`
	Session   string     `json:"session"`
	At        time.Time  `json:"at"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
}

type m2Ledger struct {
	mu      sync.Mutex
	path    string
	session string
	region  string
	now     func() time.Time

	halt *m2Halt

	unrecorded []m2LedgerEntry
}

func (l *m2Ledger) Halted() bool {
	return l != nil && l.halt.Raised()
}

func (l *m2Ledger) Unrecorded() []m2LedgerEntry {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.unrecorded)
}

func (l *m2Ledger) appendOrKeep(e m2LedgerEntry) error {
	err := l.append(e)
	if err != nil {
		l.mu.Lock()
		e.Session, e.At = l.session, l.now().UTC()
		l.unrecorded = append(l.unrecorded, e)
		l.mu.Unlock()
	}
	return err
}

func m2OpenLedger(dir, session, region string) (*m2Ledger, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating ledger directory: %w", err)
	}
	return &m2Ledger{
		path:    filepath.Join(dir, "ledger-"+session+".jsonl"),
		session: session,
		region:  region,
		now:     time.Now,
	}, nil
}

func (l *m2Ledger) append(e m2LedgerEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	e.Session = l.session
	e.At = l.now().UTC()
	if e.Region == "" {
		e.Region = l.region
	}
	line, err := json.Marshal(e)
	if err != nil {
		return fmt.Errorf("encoding ledger line: %w", err)
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("opening ledger: %w", err)
	}
	_, err = f.Write(append(line, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("writing ledger: %w", err)
	}
	return nil
}

func (l *m2Ledger) Intent(typ, name string) error {
	if l.Halted() {
		return errM2Halted
	}
	return l.append(m2LedgerEntry{Event: m2EventIntent, Type: typ, Name: name})
}

func (l *m2Ledger) PluginCreate(group string, n int) error {
	if l.Halted() {
		return errM2Halted
	}
	return l.append(m2LedgerEntry{Event: m2EventPluginCreate, Type: m2TypeVM, Name: group, Requested: n})
}

func (l *m2Ledger) Created(typ, name, id string, status int) error {
	return l.CreatedAt(typ, name, id, status, l.now())
}

func (l *m2Ledger) CreatedAt(typ, name, id string, status int, at time.Time) error {
	if id == "" {
		return errors.New("ledger: created without an ID")
	}
	at = at.UTC()
	return l.appendOrKeep(m2LedgerEntry{Event: m2EventCreated, Type: typ, Name: name, ID: id, HTTPStatus: status, CreatedAt: &at})
}

func (l *m2Ledger) Resolved(typ, name, id string, status int) error {
	if id == "" {
		return errors.New("ledger: resolved without an ID")
	}
	at := l.now().UTC()
	return l.appendOrKeep(m2LedgerEntry{Event: m2EventCreated, Type: typ, Name: name, ID: id, HTTPStatus: status,
		Resolved: true, CreatedAt: &at})
}

func (l *m2Ledger) CreateFailed(typ, name string, status int, ambiguous bool) error {
	return l.append(m2LedgerEntry{Event: m2EventCreateFailed, Type: typ, Name: name, HTTPStatus: status, Ambiguous: ambiguous})
}

func (l *m2Ledger) Address(owner, id, address string) error {
	return l.AddressAt(owner, id, address, time.Time{})
}

func (l *m2Ledger) AddressAt(owner, id, address string, createdAt time.Time) error {
	if id == "" {
		return errors.New("ledger: address without an ID")
	}
	e := m2LedgerEntry{Event: m2EventAddress, Type: m2TypePublicIP, Name: owner, ID: id, Address: address}
	if !createdAt.IsZero() {
		at := createdAt.UTC()
		e.CreatedAt = &at
	}
	return l.appendOrKeep(e)
}

func (l *m2Ledger) Deleted(typ, name, id string) error {
	at := l.now().UTC()
	return l.append(m2LedgerEntry{Event: m2EventDeleted, Type: typ, Name: name, ID: id, DeletedAt: &at})
}

type m2LedgerRecord struct {
	Type    string
	Name    string
	ID      string
	Region  string
	Address string
	Deleted bool

	CreatedAt time.Time
	DeletedAt time.Time
}

type m2LedgerIndex struct {
	byID map[string]*m2LedgerRecord

	open map[string]int

	BadLines int

	Files int

	PluginCreates int
}

func m2NewLedgerIndex() *m2LedgerIndex {
	return &m2LedgerIndex{byID: map[string]*m2LedgerRecord{}, open: map[string]int{}}
}

func (x *m2LedgerIndex) Add(entries ...m2LedgerEntry) {
	for _, e := range entries {
		x.apply(e)
	}
}

func (x *m2LedgerIndex) OpenIntentList() []string {
	var out []string
	for k, n := range x.open {
		typ, name, _ := strings.Cut(k, "\x00")
		for range n {
			out = append(out, typ+" "+name)
		}
	}
	slices.Sort(out)
	return out
}

func m2Key(typ, s string) string { return typ + "\x00" + s }

func (x *m2LedgerIndex) Lookup(typ, id string) (m2LedgerRecord, bool) {
	if x == nil || id == "" {
		return m2LedgerRecord{}, false
	}
	r, ok := x.byID[m2Key(typ, id)]
	if !ok {
		return m2LedgerRecord{}, false
	}
	return *r, true
}

func (x *m2LedgerIndex) Records(typ string) []m2LedgerRecord {
	var out []m2LedgerRecord
	for _, r := range x.byID {
		if r.Type == typ {
			out = append(out, *r)
		}
	}
	return out
}

func (x *m2LedgerIndex) OpenIntents() int {
	n := 0
	for _, v := range x.open {
		n += v
	}
	return n
}

func (x *m2LedgerIndex) apply(e m2LedgerEntry) {
	nameKey := m2Key(e.Type, e.Name)
	record := func() *m2LedgerRecord {
		k := m2Key(e.Type, e.ID)
		r, ok := x.byID[k]
		if !ok {
			r = &m2LedgerRecord{Type: e.Type, ID: e.ID}
			x.byID[k] = r
		}
		if e.Name != "" {
			r.Name = e.Name
		}
		if e.Region != "" {
			r.Region = e.Region
		}
		return r
	}

	switch e.Event {
	case m2EventIntent:
		x.open[nameKey]++
	case m2EventCreated:
		if x.open[nameKey] > 0 {
			x.open[nameKey]--
		}
		if e.ID != "" {
			r := record()
			if e.CreatedAt != nil && (r.CreatedAt.IsZero() || e.CreatedAt.Before(r.CreatedAt)) {
				r.CreatedAt = *e.CreatedAt
			}
		}
	case m2EventCreateFailed:
		if !e.Ambiguous && x.open[nameKey] > 0 {
			x.open[nameKey]--
		}
	case m2EventAddress:
		if e.ID != "" {
			r := record()
			r.Address = e.Address
			if e.CreatedAt != nil && (r.CreatedAt.IsZero() || e.CreatedAt.Before(r.CreatedAt)) {
				r.CreatedAt = *e.CreatedAt
			}
		}
	case m2EventPluginCreate:
		x.PluginCreates += e.Requested
	case m2EventDeleted:
		if e.ID != "" {
			r := record()
			r.Deleted = true
			if e.DeletedAt != nil && e.DeletedAt.After(r.DeletedAt) {
				r.DeletedAt = *e.DeletedAt
			}
		}
	default:
		x.BadLines++
	}
}

func m2ReadLedgers(dir string) (*m2LedgerIndex, error) {
	files, err := filepath.Glob(filepath.Join(dir, "ledger-*.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("listing ledgers: %w", err)
	}
	return m2ReadLedgerFiles(files...)
}

func m2ReadLedgerFiles(files ...string) (*m2LedgerIndex, error) {
	x := m2NewLedgerIndex()
	for _, name := range files {
		err := x.readFile(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		x.Files++
	}
	return x, nil
}

func (x *m2LedgerIndex) readFile(name string) error {
	f, err := os.Open(name)
	if err != nil {
		return fmt.Errorf("opening ledger: %w", err)
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var e m2LedgerEntry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil || e.Type == "" {
			x.BadLines++
			continue
		}
		x.apply(e)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("reading ledger: %w", err)
	}
	return nil
}
