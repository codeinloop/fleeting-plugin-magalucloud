//go:build integration

package magalucloud

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Resource types of the ledger and of the cleaner.
const (
	m2TypeVM            = "vm"
	m2TypePublicIP      = "public_ip"
	m2TypeSnapshot      = "snapshot"
	m2TypeImage         = "image"
	m2TypeSecurityGroup = "security_group"
)

// m2Types is the cleaning order: VMs first, because deleting a VM releases
// its public IP and its ports, then the resources that may still be in use
// by a VM.
var m2Types = []string{m2TypeVM, m2TypePublicIP, m2TypeSnapshot, m2TypeImage, m2TypeSecurityGroup}

// Ledger events.
const (
	m2EventIntent       = "intent"
	m2EventCreated      = "created"
	m2EventCreateFailed = "create_failed"
	m2EventAddress      = "address"
	m2EventDeleted      = "deleted"
)

// m2LedgerEntry is one line of the ledger. The ledger is append-only: a
// resource is the fold of its lines (see m2ReadLedgers).
//
// The intent line (type and name) is written before the POST and the ID
// after the API accepted it, so a create that crashed or failed ambiguously
// still leaves a trace by name.
type m2LedgerEntry struct {
	Event   string `json:"event"`
	Type    string `json:"type"`
	Name    string `json:"name,omitempty"`
	ID      string `json:"id,omitempty"`
	Region  string `json:"region,omitempty"`
	Address string `json:"address,omitempty"`
	// HTTPStatus is the status of the create, 0 when no answer arrived.
	HTTPStatus int `json:"http_status,omitempty"`
	// Ambiguous marks a failed create that may still have created the
	// resource (no answer, 5xx, empty body).
	Ambiguous bool       `json:"ambiguous,omitempty"`
	Session   string     `json:"session"`
	At        time.Time  `json:"at"`
	CreatedAt *time.Time `json:"created_at,omitempty"`
	DeletedAt *time.Time `json:"deleted_at,omitempty"`
}

// m2Ledger appends to the JSONL ledger of one session. The mutex keeps
// concurrent writers of this process from interleaving lines, and each line
// is a single O_APPEND write, so lines of another process cannot interleave
// with it either.
type m2Ledger struct {
	mu      sync.Mutex
	path    string
	session string
	region  string
	now     func() time.Time
}

// m2OpenLedger returns the ledger dir/ledger-<session>.jsonl, creating dir
// with owner-only permissions.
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

// Intent records that a create of typ named name is about to be sent.
func (l *m2Ledger) Intent(typ, name string) error {
	return l.append(m2LedgerEntry{Event: m2EventIntent, Type: typ, Name: name})
}

// Created records the ID the API returned for an intent.
func (l *m2Ledger) Created(typ, name, id string, status int) error {
	if id == "" {
		return errors.New("ledger: created without an ID")
	}
	at := l.now().UTC()
	return l.append(m2LedgerEntry{Event: m2EventCreated, Type: typ, Name: name, ID: id, HTTPStatus: status, CreatedAt: &at})
}

// CreateFailed closes an intent whose create failed. An ambiguous failure
// leaves the intent open: the resource may exist without a known ID.
func (l *m2Ledger) CreateFailed(typ, name string, status int, ambiguous bool) error {
	return l.append(m2LedgerEntry{Event: m2EventCreateFailed, Type: typ, Name: name, HTTPStatus: status, Ambiguous: ambiguous})
}

// Address records a public IP observed on an M2 VM. owner is the VM name: a
// public IP has no name of its own, so the m2t- prefix rule applies to its
// owner instead.
func (l *m2Ledger) Address(owner, id, address string) error {
	if id == "" {
		return errors.New("ledger: address without an ID")
	}
	return l.append(m2LedgerEntry{Event: m2EventAddress, Type: m2TypePublicIP, Name: owner, ID: id, Address: address})
}

// Deleted records that the resource is confirmed gone.
func (l *m2Ledger) Deleted(typ, name, id string) error {
	at := l.now().UTC()
	return l.append(m2LedgerEntry{Event: m2EventDeleted, Type: typ, Name: name, ID: id, DeletedAt: &at})
}

// m2LedgerRecord is the fold of the lines of one resource.
type m2LedgerRecord struct {
	Type    string
	Name    string
	ID      string
	Region  string
	Address string
	Deleted bool
}

// m2LedgerIndex is every ledger of the M2 directory folded by resource.
type m2LedgerIndex struct {
	byID map[string]*m2LedgerRecord
	// open counts intents without an outcome, by type and name.
	open map[string]int
	// BadLines counts lines that could not be decoded; they are skipped,
	// which can only make the cleaner select less.
	BadLines int
	// Files is the number of ledgers read.
	Files int
}

func m2Key(typ, s string) string { return typ + "\x00" + s }

// Lookup returns the record of the resource typ with this ID.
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

// Records returns the records of typ.
func (x *m2LedgerIndex) Records(typ string) []m2LedgerRecord {
	var out []m2LedgerRecord
	for _, r := range x.byID {
		if r.Type == typ {
			out = append(out, *r)
		}
	}
	return out
}

// OpenIntents is the number of creates that never got an ID nor a definite
// failure. Their resources, if any, are not selected: the cleaner needs an
// ID or a label, so they are left to a human with the console.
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
			record()
		}
	case m2EventCreateFailed:
		if !e.Ambiguous && x.open[nameKey] > 0 {
			x.open[nameKey]--
		}
	case m2EventAddress:
		if e.ID != "" {
			record().Address = e.Address
		}
	case m2EventDeleted:
		if e.ID != "" {
			record().Deleted = true
		}
	default:
		x.BadLines++
	}
}

// m2ReadLedgers folds every ledger-*.jsonl of dir, so that a cleanup also
// finds what earlier sessions left. A missing directory is an empty index.
func m2ReadLedgers(dir string) (*m2LedgerIndex, error) {
	files, err := filepath.Glob(filepath.Join(dir, "ledger-*.jsonl"))
	if err != nil {
		return nil, fmt.Errorf("listing ledgers: %w", err)
	}
	return m2ReadLedgerFiles(files...)
}

// m2ReadLedgerFiles folds the given ledgers. A missing file is skipped: a
// session that created nothing has no ledger yet.
func m2ReadLedgerFiles(files ...string) (*m2LedgerIndex, error) {
	x := &m2LedgerIndex{byID: map[string]*m2LedgerRecord{}, open: map[string]int{}}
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
