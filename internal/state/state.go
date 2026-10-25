package state

import (
	"strings"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

// Literals used by the precedence rules (QST-001, D-024).
const (
	stateNew     = "new"
	stateRunning = "running"
	stateDeleted = "deleted"

	statusCompleted       = "completed"
	statusDeleted         = "deleted"
	statusDeleting        = "deleting"
	statusDeletingPending = "deleting_pending"
	statusCreatingPrefix  = "creating_"
	errorMarker           = "error"
)

// knownStates is the `state` enum from the OpenAPI spec (QST-001 evidence (a),
// spec/discovery/A-vm-api.md). Audit this table against that sheet.
var knownStates = map[string]struct{}{
	"new":       {},
	"error":     {},
	"running":   {},
	"stopped":   {},
	"suspended": {},
	"deleted":   {},
}

// knownStatuses is every `status` literal listed in QST-001
// (spec/discovery/A-vm-api.md): the 43 values of the OpenAPI enum (evidence
// (b)), plus the literals that only Terraform (evidence (f)) or the capacity
// troubleshooting page (evidence (j)) list. Audit this table against that
// sheet.
var knownStatuses = map[string]struct{}{
	// OpenAPI enum, in the order of InstanceV1Status.
	"attaching_nic":                    {},
	"attaching_nic_error":              {},
	"detaching_nic":                    {},
	"attach_nic_pending":               {},
	"detach_nic_pending":               {},
	"detaching_nic_error":              {},
	"provisioning":                     {},
	"creating":                         {},
	"creating_error":                   {},
	"creating_error_gpu":               {},
	"creating_network_error":           {},
	"creating_error_quota":             {},
	"creating_error_quota_ram":         {},
	"creating_error_quota_vcpu":        {},
	"creating_error_quota_disk":        {},
	"creating_error_quota_instance":    {},
	"creating_error_quota_floating_ip": {},
	"creating_error_quota_network":     {},
	"completed":                        {},
	"retyping_pending":                 {},
	"retyping":                         {},
	"retyping_confirmed":               {},
	"retyping_error":                   {},
	"retyping_error_quota_ram":         {},
	"retyping_error_quota_vcpu":        {},
	"retyping_error_quota":             {},
	"stopping_pending":                 {},
	"stopping":                         {},
	"stopping_error":                   {},
	"suspending_pending":               {},
	"suspending":                       {},
	"suspending_error":                 {},
	"rebooting_pending":                {},
	"rebooting":                        {},
	"rebooting_error":                  {},
	"starting_pending":                 {},
	"starting":                         {},
	"starting_error":                   {},
	"deleting_pending":                 {},
	"deleting":                         {},
	"deleting_error":                   {},
	"deleting_network_error":           {},
	"deleted":                          {},

	// Terraform provider only (QST-001 evidence (f)).
	"creating_error_capacity": {},

	// Capacity troubleshooting page only (QST-001 evidence (j)).
	"retyping_error_capacity": {},
}

// creatingStatuses are the in-progress creation statuses of D-024 rule 5.
var creatingStatuses = map[string]struct{}{
	"provisioning":     {},
	"creating":         {},
	"starting_pending": {},
	"starting":         {},
}

// Action tells the caller what to do with the VM after mapping it.
type Action int

const (
	// ActionNone means the caller only reports the state.
	ActionNone Action = iota
	// ActionDelete means the caller deletes the VM (with delete_public_ip)
	// and adds it to the self-deletion set: creation error (D-024 rule 3) or
	// creation timeout (D-024 rule 5, REQ-009).
	ActionDelete
	// ActionReissueDelete means the VM is already in the self-deletion set
	// but its status shows no delete in progress, so the caller issues the
	// delete again (D-024 rule 2).
	ActionReissueDelete
)

// String returns a stable name for logs.
func (a Action) String() string {
	switch a {
	case ActionNone:
		return "none"
	case ActionDelete:
		return "delete"
	case ActionReissueDelete:
		return "reissue_delete"
	default:
		return "unknown"
	}
}

// Input is everything the D-024 mapping needs. The caller fills it from the
// VM listing, its own clock, the plugin configuration and the self-deletion
// set.
type Input struct {
	// State is the VM's `state` literal.
	State string
	// Status is the VM's `status` literal.
	Status string
	// CreatedAt is the VM's `created_at`.
	CreatedAt time.Time
	// Now is the caller's current time.
	Now time.Time
	// CreationTimeout is `creation_timeout` from the plugin configuration
	// (REQ-009).
	CreationTimeout time.Duration
	// SelfDeleted reports whether the VM is in the plugin's self-deletion set
	// (D-024 rule 2).
	SelfDeleted bool
}

// Result is the outcome of Map.
type Result struct {
	// State is the fleeting state to report from Update (REQ-006).
	State provider.State
	// Action is what the caller must do with the VM.
	Action Action
	// CreationError is set when D-024 rule 3 fired: the caller logs the
	// VM's `error.slug` (REQ-010).
	CreationError bool
	// TimedOut is set when D-024 rule 5 found the creation timeout exceeded:
	// the caller logs the tail of the init-logs (REQ-009).
	TimedOut bool
	// Unknown is set when State or Status is outside the known literal sets
	// (QST-001): the caller logs a warning (D-024 rule 7). It is computed
	// independently of the rule that decided the outcome, so an unknown
	// literal is reported even when a known one drove the mapping.
	Unknown bool
	// MissingCreatedAt is set when D-024 rule 5 applied but CreatedAt is
	// zero: the VM stays creating instead of timing out and the caller logs
	// a "missing created_at" warning (D-039).
	MissingCreatedAt bool
}

// Map applies the D-024 precedence, top to bottom, to one VM. A VM missing
// from the listing is not mapped here: the provisioner treats it as deleted.
//
// D-058 replaces timeout with deleting in rules 2, 3 and 5: Map never
// returns provider.StateTimeout. The provisioner drops an unknown instance
// reported as timeout without consuming its pending request
// (provisioner.go:297-301), which would leak capacity; an unknown instance
// in deleting consumes it (:303-323) and is pruned once gone (:572-591).
func Map(in Input) Result {
	r := Result{Unknown: isUnknown(in.State, in.Status)}

	switch {
	// Rule 1: `deleted` in either field.
	case in.State == stateDeleted || in.Status == statusDeleted:
		r.State = provider.StateDeleted

	// Rule 2: the plugin already deleted this VM. Report deleting, so the
	// provisioner neither calls Decrease (provisioner.go:400-409) nor keeps
	// a phantom pending request (D-058); re-issue the delete when status is
	// not deleting_pending, deleting or deleted (deleted never gets here:
	// rule 1 took it).
	case in.SelfDeleted:
		r.State = provider.StateDeleting
		if !isDeleting(in.Status) {
			r.Action = ActionReissueDelete
		}

	// Rule 3: creation error, e.g. creating_error_quota_vcpu or
	// creating_network_error.
	case isCreationError(in.Status):
		r.State = provider.StateDeleting
		r.Action = ActionDelete
		r.CreationError = true

	// Rule 4: delete in progress.
	case isDeleting(in.Status):
		r.State = provider.StateDeleting

	// Rule 5: still creating, subject to creation_timeout (REQ-009). A
	// missing created_at never counts as a timeout (D-039).
	case in.State == stateNew || isCreating(in.Status):
		switch {
		case in.CreatedAt.IsZero():
			r.State = provider.StateCreating
			r.MissingCreatedAt = true
		case in.Now.Sub(in.CreatedAt) > in.CreationTimeout:
			r.State = provider.StateDeleting
			r.Action = ActionDelete
			r.TimedOut = true
		default:
			r.State = provider.StateCreating
		}

	// Rule 6 and rule 7: ready, or anything else. Rule 7 covers state
	// error/stopped/suspended, stopping*, suspending*, rebooting*,
	// retyping*, NIC operations, every other *_error and unknown literals;
	// Heartbeat rejects them (REQ-008, D-007).
	// D-024: deleting_error and deleting_network_error land here as running
	// on purpose, because fleeting only retries Decrease for instances
	// outside deleting/deleted/timeout (provisioner.go:400-409).
	default:
		r.State = provider.StateRunning
	}

	return r
}

// Healthy reports whether Heartbeat accepts the VM: only state `running` with
// status `completed` (REQ-008, D-024). The caller handles a VM that no longer
// exists.
func Healthy(state, status string) bool {
	return state == stateRunning && status == statusCompleted
}

func isCreationError(status string) bool {
	return strings.HasPrefix(status, statusCreatingPrefix) && strings.Contains(status, errorMarker)
}

func isDeleting(status string) bool {
	return status == statusDeletingPending || status == statusDeleting
}

func isCreating(status string) bool {
	_, ok := creatingStatuses[status]
	return ok
}

func isUnknown(state, status string) bool {
	_, stateOK := knownStates[state]
	_, statusOK := knownStatuses[status]
	return !stateOK || !statusOK
}
