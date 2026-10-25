// Package state maps a Magalu Cloud VM's (state, status) pair to a fleeting
// provider.State, following the precedence recorded in D-024 (spec 4.2,
// REQ-006, REQ-008, REQ-009, REQ-010).
//
// Everything here is a pure function: no I/O, no clock and no package-level
// mutable state. The caller supplies the current time, the creation timeout
// and whether the VM is in the plugin's self-deletion set, and acts on the
// returned Action and flags (delete, re-issue delete, log).
package state
