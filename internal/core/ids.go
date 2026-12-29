// Package core is the Functional Core of the MCP-to-DAP router.
//
// Every function in this package is pure: it takes a state value and returns a
// new state value plus a description of the effects the caller must perform.
// This package performs no I/O and holds no concurrency primitives.
//
// The purity is load-bearing, not stylistic. It is what makes the Tier 2
// obligations in verify/z3/id_mapping.py statable as a closed-form theorem over
// the runtime domain, and it is enforced mechanically by purity_test.go, which
// fails if any file in this package imports encoding/json, context, net, os,
// sync, time, or io.
package core

import (
	"errors"
	"fmt"
)

// ServerID identifies one running DAP adapter process.
//
// It is a router-local index, not a DAP identifier: the adapter never sees it.
// It is bounded so that the router cannot accumulate adapter handles faster
// than it can name them.
type ServerID uint16

// MaxServers is the inclusive upper bound on ServerID. It matches the 11-bit
// server field the Z3 script models, so the proof and the implementation share
// one domain.
const MaxServers = 2048

// DAPID is an identifier as it appears on the DAP wire.
//
// DAP 1.71.0 specifies every id property as format "int32" (threadId, frameId,
// variablesReference, breakpoint.id, moduleId's integer arm). It is signed
// there, and adapters do emit negative sentinels, so this type is signed too.
//
// DAPID is only ever used as a map key. It is never widened into a counter and
// never arithmetically combined with a ServerID: sign extension and bit
// collision are the two failure modes this package exists to make impossible.
type DAPID int32

// VirtualID is the identifier shape the MCP client sees.
//
// Per the verified design it carries no semantic content: it is an opaque,
// dense, per-session index. Small dense integers are what an LLM client can
// echo back verbatim without transcription error, and unlike a bit-packed
// encoding they impose no width coupling between ServerID and DAPID.
type VirtualID int64

// Epoch identifies one incarnation of a DAP server's id space.
//
// Adapters restart, and on restart they reuse small integer ids for entirely
// different objects. Epoch is what keeps a stale VirtualID the client still
// holds from silently resolving to a different thread after a restart.
type Epoch uint32

// IDKind discriminates the five independent DAP id namespaces.
//
// Threads, frames, variables, breakpoints, and sources are numbered by the
// adapter independently, so thread 3 and frame 3 are unrelated. They must not
// share a virtual namespace.
type IDKind uint8

const (
	// KindThread identifies a DAP threadId.
	KindThread IDKind = iota
	// KindFrame identifies a DAP frameId.
	KindFrame
	// KindVariable identifies a DAP variablesReference.
	KindVariable
	// KindBreakpoint identifies a DAP breakpoint id.
	KindBreakpoint
	// KindSource identifies a DAP sourceReference.
	KindSource
)

// KindCount is the total number of IDKind namespaces modeled by Tier 2.
const KindCount = int(KindSource) + 1

// String renders the kind for error messages and test output.
func (k IDKind) String() string {
	switch k {
	case KindThread:
		return "thread"
	case KindFrame:
		return "frame"
	case KindVariable:
		return "variable"
	case KindBreakpoint:
		return "breakpoint"
	case KindSource:
		return "source"
	}
	return fmt.Sprintf("IDKind(%d)", uint8(k))
}

// ErrUnknownID is returned when a VirtualID does not resolve in the table.
var ErrUnknownID = errors.New("core: unknown virtual id")

// ErrStaleEpoch is returned when a VirtualID resolves to a binding from a
// previous incarnation of the server. It is distinct from ErrUnknownID so the
// MCP layer can tell the client "your handle is from a dead session" rather
// than "your handle is garbage".
var ErrStaleEpoch = errors.New("core: virtual id belongs to a superseded epoch")

// ErrUnknownServer is returned when a ServerID is not present in the table.
var ErrUnknownServer = errors.New("core: unknown server id")

// ErrServerLimit is returned by AllocServer when MaxServers is reached.
var ErrServerLimit = fmt.Errorf("core: server limit %d reached", MaxServers)

// Binding is the authoritative record behind one VirtualID.
//
// It is the sole place the true (ServerID, DAPID) pair is stored once an
// identifier has been handed to the client, which is what makes the reverse
// direction total: the client never has to reverse-engineer an encoding.
type Binding struct {
	Server ServerID
	Kind   IDKind
	DAP    DAPID
	Epoch  Epoch
}

// key is the forward index key: a DAP identity is (server, epoch, kind, id).
type key struct {
	Server ServerID
	Epoch  Epoch
	Kind   IDKind
	DAP    DAPID
}

// Table is the pure id-translation state for the whole router.
//
// All maps are private so that every mutation goes through a method whose
// postconditions are the ones verify/z3/id_mapping.py reasons about. A single
// Table spans all MCP sessions because the DAP side is shared: two clients
// attached to the same adapter must observe the same adapter identity for the
// same object. DAPID is int32 and therefore non-negative in practice, but the
// table is keyed on the signed value so negative sentinels round-trip faithfully.
type Table struct {
	// servers maps each live ServerID to its current monotonic Epoch.
	// Storing the epoch here ensures BumpEpoch strictly advances even when
	// the server currently holds zero live bindings.
	servers map[ServerID]Epoch

	// forward maps a DAP identity to its virtual id.
	forward map[key]VirtualID
	// reverse maps a virtual id back to its binding. Reverse is total on live
	// virtual ids: every value inserted into forward has an entry here.
	reverse map[VirtualID]Binding

	// next is the single global virtual id counter. See nextVirtual.
	next VirtualID

	// graveyard holds bindings whose epoch was superseded. Their virtual ids
	// are never reissued, so the map only grows if a server is restarted
	// repeatedly; entries are dropped when the server is released.
	graveyard map[VirtualID]Binding
}

// NewTable returns an empty Table with no servers registered.
func NewTable() *Table {
	return &Table{
		servers: make(map[ServerID]Epoch),
		forward: make(map[key]VirtualID),
		reverse: make(map[VirtualID]Binding),
		// Virtual id 0 is never issued. It is reserved so that a zero value of
		// VirtualID is always an invalid handle, which removes an entire class
		// of "uninitialised field is silently accepted" bugs at the MCP
		// boundary, and lets the Go side of the contract assertion treat 0 as
		// a sentinel rather than a valid index.
		next:      1,
		graveyard: make(map[VirtualID]Binding),
	}
}

// nextVirtual returns the next unused virtual id and advances the counter.
//
// The counter is global rather than per-kind. Thread 3 and frame 3 are
// unrelated objects (the adapter numbers each namespace independently), so a
// per-kind counter would hand both of them the same handle and produce exactly
// the cross-namespace collision this table exists to prevent.
//
// It is monotonic for the lifetime of the Table and is never rewound by
// deallocation, so two distinct live bindings can never share a virtual id even
// across dealloc/realloc cycles. That is what makes the Tier 2 injectivity
// argument inductive instead of dependent on reclamation discipline.
func (t *Table) nextVirtual() VirtualID {
	v := t.next
	t.next = v + 1
	return v
}

// AllocServer registers a new adapter incarnation and returns its ServerID and
// Epoch. Epoch starts at 1 so that the zero value of Epoch is never live.
func (t *Table) AllocServer() (ServerID, Epoch, error) {
	id, ok := t.freeServerID()
	if !ok {
		return 0, 0, ErrServerLimit
	}
	t.servers[id] = 1
	return id, 1, nil
}

// CurrentEpoch returns the active incarnation epoch for live server s.
func (t *Table) CurrentEpoch(s ServerID) (Epoch, error) {
	ep, ok := t.servers[s]
	if !ok {
		return 0, fmt.Errorf("%w: %d", ErrUnknownServer, s)
	}
	return ep, nil
}

// freeServerID picks the lowest unused ServerID. Lowest-first allocation keeps
// the small ServerID values in use, which keeps any future bit-packed variant
// of this table inside a narrow field.
func (t *Table) freeServerID() (ServerID, bool) {
	for i := ServerID(1); i <= ServerID(MaxServers); i++ {
		if _, used := t.servers[i]; !used {
			return i, true
		}
	}
	return 0, false
}

// ReleaseServer removes a server and every binding that belongs to it.
//
// This is the isolation guarantee the TLA+ model states as an invariant: a
// terminated event on server A must not disturb server B. ReleaseServer only
// ever deletes keys whose Server matches, so B's virtual ids are untouched and
// their values remain stable for as long as B lives.
func (t *Table) ReleaseServer(s ServerID) {
	delete(t.servers, s)
	for k, v := range t.forward {
		if k.Server != s {
			continue
		}
		delete(t.forward, k)
		delete(t.reverse, v)
	}
	// Drop the released server's tombstones. BumpEpoch keeps them so a stale
	// handle reports ErrStaleEpoch instead of ErrUnknownID, but once the server
	// itself is gone there is nothing left to be stale relative to, and
	// retaining them would grow without bound across adapter restarts.
	for v, b := range t.graveyard {
		if b.Server == s {
			delete(t.graveyard, v)
		}
	}
}

// IsLive reports whether s is currently registered.
func (t *Table) IsLive(s ServerID) bool {
	_, ok := t.servers[s]
	return ok
}

// Virtualize returns the virtual id for (server, epoch, kind, dap), allocating
// one on first use.
//
// This is the function Tier 2 proves injective. Two distinct DAP identities
// with the same kind must never yield the same virtual id; conversely, distinct
// kinds may not collide either. The proof is in verify/z3/id_mapping.py and its
// contract is asserted by internal/contract.
func (t *Table) Virtualize(server ServerID, epoch Epoch, kind IDKind, dap DAPID) (VirtualID, error) {
	cur, ok := t.servers[server]
	if !ok {
		return 0, fmt.Errorf("%w: %d", ErrUnknownServer, server)
	}
	if epoch != cur {
		return 0, fmt.Errorf("%w: server %d current epoch %d, got %d", ErrStaleEpoch, server, cur, epoch)
	}
	k := key{Server: server, Epoch: epoch, Kind: kind, DAP: dap}
	if v, ok := t.forward[k]; ok {
		return v, nil
	}
	v := t.nextVirtual()
	t.forward[k] = v
	t.reverse[v] = Binding{Server: server, Kind: kind, DAP: dap, Epoch: epoch}
	return v, nil
}

// Resolve is the inverse of Virtualize.
//
// It always succeeds for a live virtual id, so the round trip
// Resolve(Virtualize(x)) == x holds for every x in the domain. For a virtual id
// from a superseded incarnation it returns ErrStaleEpoch rather than a wrong
// binding.
func (t *Table) Resolve(v VirtualID) (Binding, error) {
	b, ok := t.reverse[v]
	if !ok {
		if tomb, dead := t.graveyard[v]; dead {
			return Binding{}, fmt.Errorf("%w: handle %d belonged to %d epoch %d",
				ErrStaleEpoch, v, tomb.Server, tomb.Epoch)
		}
		return Binding{}, fmt.Errorf("%w: %d", ErrUnknownID, v)
	}
	if !t.IsLive(b.Server) {
		return Binding{}, fmt.Errorf("%w: %d", ErrStaleEpoch, v)
	}
	return b, nil
}

// Dealloc drops a single binding. The virtual id it occupied is not reused,
// which is what keeps the injectivity argument inductive rather than
// dependent on reclamation discipline.
func (t *Table) Dealloc(v VirtualID) {
	b, ok := t.reverse[v]
	if !ok {
		return
	}
	delete(t.reverse, v)
	delete(t.forward, key{Server: b.Server, Epoch: b.Epoch, Kind: b.Kind, DAP: b.DAP})
}

// BumpEpoch moves s to a new incarnation and invalidates every binding that
// belonged to the old one. This models the adapter restarting: the client's
// existing handles must not silently re-point at new objects.
func (t *Table) BumpEpoch(s ServerID) (Epoch, error) {
	cur, ok := t.servers[s]
	if !ok {
		return 0, fmt.Errorf("%w: %d", ErrUnknownServer, s)
	}
	nextEpoch := cur + 1
	t.servers[s] = nextEpoch
	// Invalidate the old epoch's bindings.
	//
	// The bindings are moved to graveyard rather than deleted outright. If they
	// were deleted, a stale handle the client still holds would resolve to
	// ErrUnknownID and be indistinguishable from a handle that was never valid.
	// Keeping a tombstone lets Resolve report ErrStaleEpoch, which is the
	// difference between "your handle is from a dead debug session" and "your
	// handle is garbage" -- a distinction the MCP layer has to make in order to
	// tell the client to re-fetch rather than to give up.
	for v, b := range t.reverse {
		if b.Server != s {
			continue
		}
		delete(t.reverse, v)
		delete(t.forward, key{Server: b.Server, Epoch: b.Epoch, Kind: b.Kind, DAP: b.DAP})
		t.graveyard[v] = b
	}
	return nextEpoch, nil
}

// TombstoneKinds moves all live bindings for server s whose kind matches any
// entry in kinds into graveyard without advancing s's epoch or touching other
// kinds or other servers.
//
// In DAP, resuming execution (continue/step) invalidates frame and variable
// handles while thread and breakpoint handles remain valid. Tombstoning rather
// than deleting ensures stale frame/variable handles return ErrStaleEpoch, and
// keeping next monotonic guarantees subsequent stops allocate fresh VirtualIDs
// even when the adapter reuses small integers like frameId 0.
func (t *Table) TombstoneKinds(s ServerID, kinds ...IDKind) error {
	if !t.IsLive(s) {
		return fmt.Errorf("%w: %d", ErrUnknownServer, s)
	}
	var match [KindCount]bool
	for _, k := range kinds {
		if int(k) < len(match) {
			match[k] = true
		}
	}
	for v, b := range t.reverse {
		if b.Server != s {
			continue
		}
		if int(b.Kind) >= len(match) || !match[b.Kind] {
			continue
		}
		delete(t.reverse, v)
		delete(t.forward, key{Server: b.Server, Epoch: b.Epoch, Kind: b.Kind, DAP: b.DAP})
		t.graveyard[v] = b
	}
	return nil
}

// ServerCount returns the number of live servers. Used by tests and the
// contract assertion.
func (t *Table) ServerCount() int { return len(t.servers) }

// LiveBindings returns the number of resolvable virtual ids.
func (t *Table) LiveBindings() int { return len(t.reverse) }

// GraveyardLen returns the number of tombstoned handles from superseded
// epochs. It is exposed so tests can assert that BumpEpoch tombstones rather
// than silently forgets.
func (t *Table) GraveyardLen() int { return len(t.graveyard) }

// NextCounter exposes the next-to-issue virtual id, so that the contract
// assertion can check the compiled-in monotonicity bound against the value the
// Z3 model proved.
func (t *Table) NextCounter() VirtualID { return t.next }
