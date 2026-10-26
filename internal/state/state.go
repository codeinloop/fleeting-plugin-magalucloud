package state

import (
	"strings"
	"time"

	"gitlab.com/gitlab-org/fleeting/fleeting/provider"
)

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

var knownStates = map[string]struct{}{
	"new":       {},
	"error":     {},
	"running":   {},
	"stopped":   {},
	"suspended": {},
	"deleted":   {},
}

var knownStatuses = map[string]struct{}{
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

	"creating_error_capacity": {},

	"retyping_error_capacity": {},
}

var creatingStatuses = map[string]struct{}{
	"provisioning":     {},
	"creating":         {},
	"starting_pending": {},
	"starting":         {},
}

type Action int

const (
	ActionNone Action = iota

	ActionDelete

	ActionReissueDelete
)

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

type Input struct {
	State string

	Status string

	CreatedAt time.Time

	Now time.Time

	CreationTimeout time.Duration

	SelfDeleted bool
}

type Result struct {
	State provider.State

	Action Action

	CreationError bool

	TimedOut bool

	Unknown bool

	MissingCreatedAt bool
}

func Map(in Input) Result {
	r := Result{Unknown: isUnknown(in.State, in.Status)}

	switch {
	case in.State == stateDeleted || in.Status == statusDeleted:
		r.State = provider.StateDeleted

	case in.SelfDeleted:
		r.State = provider.StateDeleting
		if !isDeleting(in.Status) {
			r.Action = ActionReissueDelete
		}

	case isCreationError(in.Status):
		r.State = provider.StateDeleting
		r.Action = ActionDelete
		r.CreationError = true

	case isDeleting(in.Status):
		r.State = provider.StateDeleting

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

	default:
		r.State = provider.StateRunning
	}

	return r
}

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
