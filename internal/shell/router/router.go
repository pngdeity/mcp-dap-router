// Package router implements the Tier 3 multi-adapter DAP supervisor and
// response-custody transport guided by spec/lifecycle/DapLifecycle.tla and
// spec/boundary/BoundaryCustodyFixed.tla.
package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pngdeity/mcp-dap-router/internal/core"
	"github.com/pngdeity/mcp-dap-router/internal/protocol/dap"
	"github.com/pngdeity/mcp-dap-router/internal/shell/adapter"
	"github.com/pngdeity/mcp-dap-router/internal/shell/dapwire"
)

// Phase mirrors DapLifecycle.tla's per-server lifecycle state machine.
type Phase string

const (
	// PhaseInit indicates a server slot before spawn completes.
	PhaseInit Phase = "init"
	// PhaseConfiguring indicates an adapter is performing DAP initialization.
	PhaseConfiguring Phase = "configuring"
	// PhaseLive indicates an adapter is initialized and ready for debugging.
	PhaseLive Phase = "live"
	// PhaseCrashed indicates an adapter disconnected unexpectedly.
	PhaseCrashed Phase = "crashed"
	// PhaseStopped indicates a server has been cleanly stopped or detached.
	PhaseStopped Phase = "stopped"
)

// ErrAdapterCrashed is returned to waiting requests when the adapter stream
// closes unexpectedly or fails to decode.
var ErrAdapterCrashed = errors.New("router: adapter crashed or disconnected")

// ErrKindMismatch is returned when a VirtualID resolves to a binding of a
// different IDKind than requested.
var ErrKindMismatch = errors.New("router: virtual id kind mismatch")

// ErrServerNotLive is returned when an operation requires a configuring or live server.
var ErrServerNotLive = errors.New("router: server is not live")

// ResponseFrame holds a matched DAP response frame and its raw JSON payload.
type ResponseFrame struct {
	Envelope dapwire.Envelope
	Raw      json.RawMessage
	Err      error
}

// RouterEvent is emitted to subscribers when a live adapter produces a DAP event.
// DAP identifiers known to the router are translated into VirtualIDs.
//
//nolint:revive // kept as RouterEvent for clarity in cross-package event streams.
type RouterEvent struct {
	ServerID  core.ServerID   `json:"serverId"`
	ParentID  core.ServerID   `json:"parentId,omitempty"`
	Epoch     core.Epoch      `json:"epoch"`
	Event     string          `json:"event"`
	Seq       uint64          `json:"seq"`
	Body      json.RawMessage `json:"body,omitempty"`
	ThreadVID core.VirtualID  `json:"threadId,omitempty"`
}

// ReverseRequest captures an adapter-initiated DAP request frame (such as
// startDebugging or runInTerminal).
type ReverseRequest struct {
	ServerID  core.ServerID
	Epoch     core.Epoch
	Seq       int32
	Command   dap.Command
	Arguments json.RawMessage
}

// ReverseRequestHandler handles an adapter-initiated DAP request and returns
// an optional response body or error.
type ReverseRequestHandler func(ctx context.Context, req ReverseRequest) (body any, err error)

// OutputEntry records one captured OutputEvent line from an adapter.
type OutputEntry struct {
	Category string
	Output   string
	Time     time.Time
}

// SessionInfo summarizes one managed adapter for inspection.
type SessionInfo struct {
	ServerID      core.ServerID  `json:"serverId"`
	ParentID      core.ServerID  `json:"parentId,omitempty"`
	Epoch         core.Epoch     `json:"epoch"`
	AdapterID     string         `json:"adapterId"`
	Phase         Phase          `json:"phase"`
	Stopped       bool           `json:"stopped"`
	StopReason    string         `json:"stopReason,omitempty"`
	ThreadVID     core.VirtualID `json:"threadId,omitempty"`
	LastError     string         `json:"lastError,omitempty"`
	OrphanDrops   uint64         `json:"orphanDrops"`
	HasExited     bool           `json:"hasExited"`
	HasTerminated bool           `json:"hasTerminated"`
}

const (
	maxOutputEntries      = 200
	maxEventHistory       = 128
	cancelTimeout         = 2 * time.Second
	reverseRequestTimeout = 30 * time.Second
)

type sequencedEvent struct {
	seq uint64
	env dapwire.Envelope
	raw json.RawMessage
}

type threadStopState struct {
	reason string
	vid    core.VirtualID
}

type managedServer struct {
	id      core.ServerID
	backend adapter.Backend
	conn    *dapwire.Conn
	router  *Router

	// Sequence allocation, dead flag, and pending waiter registration share
	// pendingMu so issuing a request, observing shutdown/crash, and registering
	// a waiter are atomic (BoundaryCustodyConcurrent).
	pendingMu   sync.Mutex
	dead        bool
	deadErr     error
	nextSeq     int32
	pending     map[int32]chan ResponseFrame
	orphanDrops atomic.Uint64

	mu             sync.Mutex
	parentID       core.ServerID
	epoch          core.Epoch
	phase          Phase
	capabilities   dap.Capabilities
	lastErr        string
	stopped        bool
	stopReason     string
	stoppedDAP     core.DAPID
	stoppedVID     core.VirtualID
	hasStoppedDAP  bool
	hasGlobalStop  bool
	stoppedThreads map[core.DAPID]threadStopState
	hasExited      bool
	hasTerminated  bool
	outputs        []OutputEntry
	events         []sequencedEvent
	eventSeq       uint64
	eventNotify    chan struct{}
	done           chan struct{}
	stopOnce       sync.Once
}

func newManagedServer(r *Router, id core.ServerID, epoch core.Epoch, b adapter.Backend, rwc io.ReadWriteCloser) *managedServer {
	s := &managedServer{
		id:             id,
		epoch:          epoch,
		phase:          PhaseConfiguring,
		backend:        b,
		conn:           dapwire.NewConn(rwc),
		router:         r,
		pending:        make(map[int32]chan ResponseFrame),
		stoppedThreads: make(map[core.DAPID]threadStopState),
		eventNotify:    make(chan struct{}),
		done:           make(chan struct{}),
	}
	go s.pump()
	return s
}

func (s *managedServer) setLogger(w io.Writer) {
	s.conn.SetLogger(w)
}

func (s *managedServer) setCapabilities(caps dap.Capabilities) {
	s.mu.Lock()
	s.capabilities = caps
	s.mu.Unlock()
}

func (s *managedServer) getCapabilities() dap.Capabilities {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capabilities
}

func (s *managedServer) setPhase(p Phase) {
	s.mu.Lock()
	if s.phase != PhaseStopped {
		s.phase = p
	}
	s.mu.Unlock()
}

func (s *managedServer) info() SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return SessionInfo{
		ServerID:      s.id,
		ParentID:      s.parentID,
		Epoch:         s.epoch,
		AdapterID:     s.backend.AdapterID(),
		Phase:         s.phase,
		Stopped:       s.stopped,
		StopReason:    s.stopReason,
		ThreadVID:     s.stoppedVID,
		LastError:     s.lastErr,
		OrphanDrops:   s.orphanDrops.Load(),
		HasExited:     s.hasExited,
		HasTerminated: s.hasTerminated,
	}
}

// sendAndWait atomically checks liveness, allocates a sequence number,
// registers its waiter, sends the DAP request, and waits for the matching
// response_seq or ctx.Done(). No unawaited request and no seq-blind read exist
// in this transport.
func (s *managedServer) sendAndWait(ctx context.Context, cmd string, args any) (ResponseFrame, error) {
	return s.sendAndWaitReady(ctx, cmd, args, nil)
}

func (s *managedServer) sendAndWaitReady(ctx context.Context, cmd string, args any, onSent func()) (ResponseFrame, error) {
	ch := make(chan ResponseFrame, 1)
	s.pendingMu.Lock()
	if s.dead {
		err := s.deadErr
		s.pendingMu.Unlock()
		if onSent != nil {
			onSent()
		}
		if err == nil {
			err = fmt.Errorf("%w: server %d", ErrServerNotLive, s.id)
		}
		return ResponseFrame{}, err
	}
	s.nextSeq++
	seq := s.nextSeq
	s.pending[seq] = ch
	s.pendingMu.Unlock()

	defer func() {
		s.pendingMu.Lock()
		delete(s.pending, seq)
		s.pendingMu.Unlock()
	}()

	payload, err := dapwire.BuildRequest(seq, cmd, args)
	if err != nil {
		if onSent != nil {
			onSent()
		}
		return ResponseFrame{}, err
	}
	if err := s.conn.WriteRaw(payload); err != nil {
		if onSent != nil {
			onSent()
		}
		return ResponseFrame{}, err
	}
	if onSent != nil {
		onSent()
	}

	select {
	case resp := <-ch:
		if resp.Err != nil {
			return resp, resp.Err
		}
		if !resp.Envelope.Success {
			msg := resp.Envelope.Message
			if msg == "" {
				msg = "request failed"
			}
			return resp, fmt.Errorf("dap %s failed: %s", cmd, msg)
		}
		return resp, nil
	case <-ctx.Done():
		// Run cancel asynchronously so a wedged stdin pipe can never block timeout return.
		go s.bestEffortCancel(seq)
		return ResponseFrame{}, ctx.Err()
	}
}

func (s *managedServer) bestEffortCancel(reqSeq int32) {
	caps := s.getCapabilities()
	if caps.SupportsCancelRequest == nil || !*caps.SupportsCancelRequest {
		return
	}
	s.pendingMu.Lock()
	if s.dead {
		s.pendingMu.Unlock()
		return
	}
	s.nextSeq++
	cancelSeq := s.nextSeq
	s.pendingMu.Unlock()
	// Cancel is a fire-and-forget protocol hint; we register no waiter so a
	// late cancel response is cleanly dropped as an unawaited response by pump().
	payload, err := dapwire.BuildRequest(cancelSeq, string(dap.CommandCancelRequest), dap.CancelArguments{
		RequestId: &reqSeq,
	})
	if err == nil {
		_ = s.conn.WriteRaw(payload)
	}
}

// eventCursor returns the current event sequence number. Callers snapshot this
// before issuing continue/step/launch so WaitEvent never misses or double-counts
// an event that races the response.
func (s *managedServer) eventCursor() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eventSeq
}

// waitEvent blocks until an event strictly after cursor matches pred, the
// server crashes/stops, or ctx is canceled.
func (s *managedServer) waitEvent(ctx context.Context, cursor uint64, pred func(dapwire.Envelope) bool) (dapwire.Envelope, uint64, error) {
	for {
		s.mu.Lock()
		for _, ev := range s.events {
			if ev.seq > cursor && pred(ev.env) {
				s.mu.Unlock()
				return ev.env, ev.seq, nil
			}
		}
		phase := s.phase
		notify := s.eventNotify
		s.mu.Unlock()

		if phase == PhaseCrashed || phase == PhaseStopped {
			return dapwire.Envelope{}, cursor, fmt.Errorf("%w: server %d phase=%s", ErrAdapterCrashed, s.id, phase)
		}

		select {
		case <-notify:
		case <-ctx.Done():
			return dapwire.Envelope{}, cursor, ctx.Err()
		}
	}
}

func (s *managedServer) drainOutputs() []OutputEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.outputs) == 0 {
		return nil
	}
	out := make([]OutputEntry, len(s.outputs))
	copy(out, s.outputs)
	s.outputs = s.outputs[:0]
	return out
}

func (s *managedServer) currentStop() (stopped bool, reason string, threadDAP core.DAPID, hasThread bool, threadVID core.VirtualID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped, s.stopReason, s.stoppedDAP, s.hasStoppedDAP, s.stoppedVID
}

func (s *managedServer) clearAllStopsLocked() {
	clear(s.stoppedThreads)
	s.hasGlobalStop = false
	s.stopped = false
	s.stopReason = ""
	s.stoppedDAP = 0
	s.stoppedVID = 0
	s.hasStoppedDAP = false
}

func (s *managedServer) syncStoppedSummaryLocked() {
	if len(s.stoppedThreads) == 0 {
		if !s.hasGlobalStop {
			s.stopped = false
			s.stopReason = ""
			s.stoppedDAP = 0
			s.stoppedVID = 0
			s.hasStoppedDAP = false
		}
		return
	}
	s.stopped = true
	if s.hasStoppedDAP {
		if st, ok := s.stoppedThreads[s.stoppedDAP]; ok {
			s.stopReason = st.reason
			s.stoppedVID = st.vid
			return
		}
	}
	var (
		bestID core.DAPID
		bestSt threadStopState
		found  bool
	)
	for tid, st := range s.stoppedThreads {
		if !found || tid < bestID {
			bestID = tid
			bestSt = st
			found = true
		}
	}
	s.stoppedDAP = bestID
	s.stoppedVID = bestSt.vid
	s.stopReason = bestSt.reason
	s.hasStoppedDAP = true
}

func (s *managedServer) markContinued() {
	s.markThreadContinued(0, true)
}

func (s *managedServer) markThreadContinued(tid core.DAPID, allThreads bool) {
	s.mu.Lock()
	if allThreads {
		s.clearAllStopsLocked()
	} else {
		delete(s.stoppedThreads, tid)
		s.syncStoppedSummaryLocked()
	}
	stillStopped := s.stopped
	s.mu.Unlock()
	if !stillStopped {
		_ = s.router.TombstoneKinds(s.id, core.KindFrame, core.KindVariable)
	}
}

// pump is the sole reader goroutine for this adapter. It ALWAYS drains the
// stream until EOF/error and NEVER blocks on subscribers (OutboxDrains).
func (s *managedServer) pump() {
	defer close(s.done)
	for {
		env, raw, err := s.conn.ReadEnvelope()
		if err != nil {
			s.handleReadFailure(err)
			return
		}
		switch env.Type {
		case "response":
			s.pendingMu.Lock()
			ch, ok := s.pending[env.RequestSeq]
			if ok {
				delete(s.pending, env.RequestSeq)
			}
			s.pendingMu.Unlock()
			if !ok {
				// Orphan / post-timeout / canceled response: drop safely.
				s.orphanDrops.Add(1)
				continue
			}
			ch <- ResponseFrame{Envelope: env, Raw: raw}

		case "event":
			s.handleEvent(env, raw)

		case "request":
			s.handleReverseRequest(env)

		default:
			// Unknown frame types do not block the pump.
			s.orphanDrops.Add(1)
		}
	}
}

func (s *managedServer) handleReverseRequest(env dapwire.Envelope) {
	s.mu.Lock()
	epoch := s.epoch
	s.mu.Unlock()

	s.router.mu.Lock()
	handler := s.router.reverseHandler
	s.router.mu.Unlock()

	// Dispatch asynchronously so a slow reverse request (e.g., startDebugging)
	// can never stall the adapter pump (OutboxDrains liveness).
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), reverseRequestTimeout)
		defer cancel()
		stopWatch := make(chan struct{})
		defer close(stopWatch)
		go func() {
			select {
			case <-s.done:
				cancel()
			case <-stopWatch:
			}
		}()

		var (
			body any
			err  error
		)
		if handler == nil {
			err = fmt.Errorf("unsupported reverse request %q", env.Command)
		} else {
			body, err = handler(ctx, ReverseRequest{
				ServerID:  s.id,
				Epoch:     epoch,
				Seq:       env.Seq,
				Command:   dap.Command(env.Command),
				Arguments: env.Arguments,
			})
		}

		s.pendingMu.Lock()
		if s.dead {
			s.pendingMu.Unlock()
			return
		}
		s.nextSeq++
		respSeq := s.nextSeq
		s.pendingMu.Unlock()

		success := err == nil
		errMsg := ""
		if err != nil {
			errMsg = err.Error()
			body = nil
		}
		payload, merr := dapwire.BuildResponse(respSeq, env.Seq, env.Command, success, errMsg, body)
		if merr == nil {
			_ = s.conn.WriteRaw(payload)
		}
	}()
}

func (s *managedServer) handleEvent(env dapwire.Envelope, raw json.RawMessage) {
	var threadVID core.VirtualID
	evName := dap.EventName(env.Event)
	// Instantiate the schema-generated event body type via dispatch.gen.go.
	typedBody := dap.NewEventBody(evName)
	if typedBody != nil && len(env.Body) > 0 {
		_ = json.Unmarshal(env.Body, typedBody)
	}

	switch evName {
	case dap.EventNameStoppedEvent:
		if body, ok := typedBody.(*dap.StoppedEventBody); ok {
			if body.ThreadId != nil {
				tid := core.DAPID(*body.ThreadId)
				if vid, verr := s.router.Virtualize(s.id, core.KindThread, tid); verr == nil {
					threadVID = vid
				}
				s.mu.Lock()
				s.stoppedThreads[tid] = threadStopState{reason: body.Reason, vid: threadVID}
				s.stopped = true
				s.stopReason = body.Reason
				s.stoppedDAP = tid
				s.stoppedVID = threadVID
				s.hasStoppedDAP = true
				s.mu.Unlock()
			} else {
				s.mu.Lock()
				s.hasGlobalStop = true
				s.stopped = true
				s.stopReason = body.Reason
				s.mu.Unlock()
			}
		}

	case dap.EventNameContinuedEvent:
		body, ok := typedBody.(*dap.ContinuedEventBody)
		singleThread := ok && body != nil && body.AllThreadsContinued != nil && !*body.AllThreadsContinued
		s.mu.Lock()
		if singleThread {
			delete(s.stoppedThreads, core.DAPID(body.ThreadId))
			s.syncStoppedSummaryLocked()
		} else {
			s.clearAllStopsLocked()
		}
		stillStopped := s.stopped
		s.mu.Unlock()
		if !stillStopped {
			_ = s.router.TombstoneKinds(s.id, core.KindFrame, core.KindVariable)
		}

	case dap.EventNameInvalidatedEvent:
		if body, ok := typedBody.(*dap.InvalidatedEventBody); ok {
			s.tombstoneInvalidatedAreas(body.Areas)
		} else {
			_ = s.router.TombstoneKinds(s.id, core.KindFrame, core.KindVariable)
		}

	case dap.EventNameOutputEvent:
		if body, ok := typedBody.(*dap.OutputEventBody); ok && body.Output != "" {
			cat := body.Category
			if cat == "" {
				cat = "console"
			}
			s.mu.Lock()
			s.outputs = append(s.outputs, OutputEntry{Category: cat, Output: body.Output, Time: time.Now()})
			if len(s.outputs) > maxOutputEntries {
				s.outputs = s.outputs[len(s.outputs)-maxOutputEntries:]
			}
			s.mu.Unlock()
		}

	case dap.EventNameTerminatedEvent:
		s.mu.Lock()
		s.hasTerminated = true
		s.clearAllStopsLocked()
		s.mu.Unlock()

	case dap.EventNameExitedEvent:
		s.mu.Lock()
		s.hasExited = true
		s.mu.Unlock()
	}

	s.mu.Lock()
	if s.phase == PhaseStopped {
		// Per NotificationsAreAttributable in DapLifecycle.tla, suppress events
		// once the server is stopped.
		s.mu.Unlock()
		return
	}
	s.eventSeq++
	evSeq := s.eventSeq
	epoch := s.epoch
	parentID := s.parentID
	s.events = append(s.events, sequencedEvent{seq: evSeq, env: env, raw: raw})
	if len(s.events) > maxEventHistory {
		s.events = s.events[len(s.events)-maxEventHistory:]
	}
	prev := s.eventNotify
	s.eventNotify = make(chan struct{})
	s.mu.Unlock()
	close(prev)

	sanitizedBody := s.sanitizeEventBody(evName, typedBody)
	s.router.broadcast(RouterEvent{
		ServerID:  s.id,
		ParentID:  parentID,
		Epoch:     epoch,
		Event:     env.Event,
		Seq:       evSeq,
		Body:      sanitizedBody,
		ThreadVID: threadVID,
	})
}

func toInt32VID(v core.VirtualID) (int32, bool) {
	if v <= 0 || v > math.MaxInt32 {
		return 0, false
	}
	return int32(v), true
}

func (s *managedServer) virtualizeEventID(kind core.IDKind, rawID core.DAPID) (int32, bool) {
	vid, err := s.router.Virtualize(s.id, kind, rawID)
	if err != nil {
		return 0, false
	}
	return toInt32VID(vid)
}

func (s *managedServer) virtualizeEventIDPtr(kind core.IDKind, raw *int32) *int32 {
	if raw == nil {
		return nil
	}
	v, ok := s.virtualizeEventID(kind, core.DAPID(*raw))
	if !ok {
		return nil
	}
	return &v
}

func (s *managedServer) sanitizeStoppedEvent(body *dap.StoppedEventBody) {
	body.ThreadId = s.virtualizeEventIDPtr(core.KindThread, body.ThreadId)
	if len(body.HitBreakpointIds) > 0 {
		vids := make([]int32, 0, len(body.HitBreakpointIds))
		for _, bpID := range body.HitBreakpointIds {
			if v, ok := s.virtualizeEventID(core.KindBreakpoint, core.DAPID(bpID)); ok {
				vids = append(vids, v)
			}
		}
		body.HitBreakpointIds = vids
	}
}

func (s *managedServer) virtualizeSource(src *dap.Source) {
	if src == nil {
		return
	}
	if src.SourceReference != nil {
		if *src.SourceReference > 0 {
			src.SourceReference = s.virtualizeEventIDPtr(core.KindSource, src.SourceReference)
		} else {
			src.SourceReference = nil
		}
	}
	for i := range src.Sources {
		s.virtualizeSource(&src.Sources[i])
	}
}

func (s *managedServer) sanitizeOutputEvent(body *dap.OutputEventBody) {
	if body.VariablesReference != nil && *body.VariablesReference > 0 {
		v, ok := s.virtualizeEventID(core.KindVariable, core.DAPID(*body.VariablesReference))
		if !ok {
			v = 0
		}
		body.VariablesReference = &v
	}
	body.LocationReference = nil
	s.virtualizeSource(body.Source)
}

func (s *managedServer) sanitizeEventBody(evName dap.EventName, typedBody any) json.RawMessage {
	if typedBody == nil {
		// Unrecognized custom events are dropped from broadcast payloads so
		// unvalidated backend IDs can never cross the router boundary.
		return nil
	}
	switch evName {
	case dap.EventNameStoppedEvent:
		if body, ok := typedBody.(*dap.StoppedEventBody); ok {
			s.sanitizeStoppedEvent(body)
		}
	case dap.EventNameContinuedEvent:
		if body, ok := typedBody.(*dap.ContinuedEventBody); ok {
			v, _ := s.virtualizeEventID(core.KindThread, core.DAPID(body.ThreadId))
			body.ThreadId = v
		}
	case dap.EventNameThreadEvent:
		if body, ok := typedBody.(*dap.ThreadEventBody); ok {
			v, _ := s.virtualizeEventID(core.KindThread, core.DAPID(body.ThreadId))
			body.ThreadId = v
		}
	case dap.EventNameOutputEvent:
		if body, ok := typedBody.(*dap.OutputEventBody); ok {
			s.sanitizeOutputEvent(body)
		}
	case dap.EventNameBreakpointEvent:
		if body, ok := typedBody.(*dap.BreakpointEventBody); ok {
			body.Breakpoint.ID = s.virtualizeEventIDPtr(core.KindBreakpoint, body.Breakpoint.ID)
			s.virtualizeSource(body.Breakpoint.Source)
		}
	case dap.EventNameInvalidatedEvent:
		if body, ok := typedBody.(*dap.InvalidatedEventBody); ok {
			body.ThreadId = s.virtualizeEventIDPtr(core.KindThread, body.ThreadId)
			body.StackFrameId = s.virtualizeEventIDPtr(core.KindFrame, body.StackFrameId)
		}
	case dap.EventNameLoadedSourceEvent:
		if body, ok := typedBody.(*dap.LoadedSourceEventBody); ok {
			s.virtualizeSource(&body.Source)
		}
	}
	sanitized, err := json.Marshal(typedBody)
	if err != nil {
		return nil
	}
	return sanitized
}

func (s *managedServer) tombstoneInvalidatedAreas(areas []dap.InvalidatedAreas) {
	if len(areas) == 0 {
		_ = s.router.TombstoneKinds(s.id, core.KindFrame, core.KindVariable)
		return
	}
	var invFrames, invVars bool
	for _, a := range areas {
		switch a {
		case dap.InvalidatedAreasAll:
			invFrames, invVars = true, true
		case dap.InvalidatedAreasStacks:
			invFrames = true
		case dap.InvalidatedAreasVariables:
			invVars = true
		}
	}
	var kinds []core.IDKind
	if invFrames {
		kinds = append(kinds, core.KindFrame)
	}
	if invVars {
		kinds = append(kinds, core.KindVariable)
	}
	if len(kinds) > 0 {
		_ = s.router.TombstoneKinds(s.id, kinds...)
	}
}

func (s *managedServer) handleReadFailure(err error) {
	s.mu.Lock()
	wasStopped := s.phase == PhaseStopped
	if !wasStopped {
		s.phase = PhaseCrashed
		s.lastErr = err.Error()
		s.clearAllStopsLocked()
	}
	prev := s.eventNotify
	s.eventNotify = make(chan struct{})
	s.mu.Unlock()
	close(prev)

	failErr := fmt.Errorf("%w: %w", ErrAdapterCrashed, err)
	s.pendingMu.Lock()
	s.dead = true
	if s.deadErr == nil {
		s.deadErr = failErr
	}
	drainErr := s.deadErr
	for seq, ch := range s.pending {
		ch <- ResponseFrame{Err: drainErr}
		delete(s.pending, seq)
	}
	s.pendingMu.Unlock()

	if !wasStopped {
		s.mu.Lock()
		epoch := s.epoch
		parentID := s.parentID
		evSeq := s.eventSeq + 1
		s.eventSeq = evSeq
		s.mu.Unlock()
		s.router.broadcast(RouterEvent{
			ServerID: s.id,
			ParentID: parentID,
			Epoch:    epoch,
			Event:    "adapter_crashed",
			Seq:      evSeq,
		})
	}
}

func (s *managedServer) closeTransport() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.phase = PhaseStopped
		prev := s.eventNotify
		s.eventNotify = make(chan struct{})
		s.mu.Unlock()
		close(prev)

		stopErr := fmt.Errorf("%w: server %d stopped", ErrServerNotLive, s.id)
		s.pendingMu.Lock()
		s.dead = true
		if s.deadErr == nil {
			s.deadErr = stopErr
		}
		drainErr := s.deadErr
		for seq, ch := range s.pending {
			ch <- ResponseFrame{Err: drainErr}
			delete(s.pending, seq)
		}
		s.pendingMu.Unlock()

		_ = s.conn.Close()
		_ = s.backend.Close()
		<-s.done
	})
}

// Router multiplexes one or more frontends (MCP, CLI daemon) onto N isolated
// backend DAP adapters using internal/core.Table for verified ID virtualization
// and epoch-based stale-handle rejection.
type Router struct {
	mu             sync.Mutex
	table          *core.Table
	servers        map[core.ServerID]*managedServer
	reverseHandler ReverseRequestHandler

	subMu  sync.Mutex
	nextID uint64
	subs   map[uint64]chan RouterEvent
}

// SetReverseRequestHandler registers the handler invoked asynchronously for
// adapter-initiated DAP reverse requests.
func (r *Router) SetReverseRequestHandler(h ReverseRequestHandler) {
	r.mu.Lock()
	r.reverseHandler = h
	r.mu.Unlock()
}

// SetParent links childID to parentID (used for startDebugging child sessions).
func (r *Router) SetParent(childID, parentID core.ServerID) error {
	srv, err := r.server(childID)
	if err != nil {
		return err
	}
	srv.mu.Lock()
	srv.parentID = parentID
	srv.mu.Unlock()
	return nil
}

// ParentID returns the parent ServerID for serverID, or 0 if unparented or unknown.
func (r *Router) ParentID(serverID core.ServerID) core.ServerID {
	r.mu.Lock()
	srv := r.servers[serverID]
	r.mu.Unlock()
	if srv == nil {
		return 0
	}
	srv.mu.Lock()
	pid := srv.parentID
	srv.mu.Unlock()
	return pid
}

// EmitChildStarted broadcasts a child_session_started RouterEvent when a
// startDebugging reverse request spawns a linked child session.
func (r *Router) EmitChildStarted(parentID, childID core.ServerID, request string) {
	r.mu.Lock()
	srv := r.servers[childID]
	r.mu.Unlock()
	var (
		epoch core.Epoch
		evSeq uint64
	)
	if srv != nil {
		srv.mu.Lock()
		epoch = srv.epoch
		srv.eventSeq++
		evSeq = srv.eventSeq
		srv.mu.Unlock()
	}
	body, _ := json.Marshal(map[string]any{
		"childSessionId":  childID,
		"parentSessionId": parentID,
		"request":         request,
	})
	r.broadcast(RouterEvent{
		ServerID: childID,
		ParentID: parentID,
		Epoch:    epoch,
		Event:    "child_session_started",
		Seq:      evSeq,
		Body:     body,
	})
}

// New creates a new Router backed by a fresh pure core.Table.
func New() *Router {
	return &Router{
		table:   core.NewTable(),
		servers: make(map[core.ServerID]*managedServer),
		subs:    make(map[uint64]chan RouterEvent),
	}
}

// Spawn allocates a ServerID + Epoch in core.Table, starts backend, and begins
// pumping frames from the adapter.
func (r *Router) Spawn(ctx context.Context, b adapter.Backend, stderr io.Writer) (core.ServerID, core.Epoch, error) {
	rwc, err := b.Spawn(ctx, stderr)
	if err != nil {
		return 0, 0, err
	}

	r.mu.Lock()
	id, epoch, err := r.table.AllocServer()
	if err != nil {
		r.mu.Unlock()
		_ = rwc.Close()
		_ = b.Close()
		return 0, 0, err
	}
	srv := newManagedServer(r, id, epoch, b, rwc)
	r.servers[id] = srv
	r.mu.Unlock()
	return id, epoch, nil
}

// Backend returns the backend associated with serverID.
func (r *Router) Backend(serverID core.ServerID) (adapter.Backend, error) {
	srv, err := r.server(serverID)
	if err != nil {
		return nil, err
	}
	return srv.backend, nil
}

// SetProtocolLogger sets a protocol message logger on serverID.
func (r *Router) SetProtocolLogger(serverID core.ServerID, w io.Writer) error {
	srv, err := r.server(serverID)
	if err != nil {
		return err
	}
	srv.setLogger(w)
	return nil
}

// SetCapabilities records the adapter's InitializeResponse capabilities.
func (r *Router) SetCapabilities(serverID core.ServerID, caps dap.Capabilities) error {
	srv, err := r.server(serverID)
	if err != nil {
		return err
	}
	srv.setCapabilities(caps)
	return nil
}

// Capabilities returns the adapter's recorded capabilities.
func (r *Router) Capabilities(serverID core.ServerID) (dap.Capabilities, error) {
	srv, err := r.server(serverID)
	if err != nil {
		return dap.Capabilities{}, err
	}
	return srv.getCapabilities(), nil
}

// MarkLive transitions a server from configuring to live.
func (r *Router) MarkLive(serverID core.ServerID) error {
	srv, err := r.server(serverID)
	if err != nil {
		return err
	}
	srv.setPhase(PhaseLive)
	return nil
}

// Call sends a DAP request to serverID and awaits the exact matching response_seq.
func (r *Router) Call(ctx context.Context, serverID core.ServerID, cmd string, args any) (ResponseFrame, error) {
	srv, err := r.server(serverID)
	if err != nil {
		return ResponseFrame{}, err
	}
	return srv.sendAndWait(ctx, cmd, args)
}

// CallWithReady sends a DAP request, invokes onSent immediately after the frame
// is written to the adapter stream (or on write failure), and then waits for
// the matching response_seq. Used to enforce wire ordering when launch/attach
// must precede configurationDone while its response arrives afterwards.
func (r *Router) CallWithReady(ctx context.Context, serverID core.ServerID, cmd string, args any, onSent func()) (ResponseFrame, error) {
	srv, err := r.server(serverID)
	if err != nil {
		if onSent != nil {
			onSent()
		}
		return ResponseFrame{}, err
	}
	return srv.sendAndWaitReady(ctx, cmd, args, onSent)
}

// EventCursor snapshots the current event sequence number on serverID.
func (r *Router) EventCursor(serverID core.ServerID) (uint64, error) {
	srv, err := r.server(serverID)
	if err != nil {
		return 0, err
	}
	return srv.eventCursor(), nil
}

// WaitEvent waits for a DAP event strictly after cursor matching pred.
func (r *Router) WaitEvent(ctx context.Context, serverID core.ServerID, cursor uint64, pred func(dapwire.Envelope) bool) (dapwire.Envelope, uint64, error) {
	srv, err := r.server(serverID)
	if err != nil {
		return dapwire.Envelope{}, cursor, err
	}
	return srv.waitEvent(ctx, cursor, pred)
}

// MarkContinued clears the stopped state on serverID.
func (r *Router) MarkContinued(serverID core.ServerID) error {
	srv, err := r.server(serverID)
	if err != nil {
		return err
	}
	srv.markContinued()
	return nil
}

// MarkThreadContinued updates stopped state after a continue response. When
// allThreads is false, only threadDAP is resumed and frames/variables are
// tombstoned only once no threads remain stopped.
func (r *Router) MarkThreadContinued(serverID core.ServerID, threadDAP core.DAPID, allThreads bool) error {
	srv, err := r.server(serverID)
	if err != nil {
		return err
	}
	srv.markThreadContinued(threadDAP, allThreads)
	return nil
}

// CurrentStop returns the last observed stop state for serverID.
func (r *Router) CurrentStop(serverID core.ServerID) (stopped bool, reason string, threadDAP core.DAPID, hasThread bool, threadVID core.VirtualID, err error) {
	srv, err := r.server(serverID)
	if err != nil {
		return false, "", 0, false, 0, err
	}
	stopped, reason, threadDAP, hasThread, threadVID = srv.currentStop()
	return stopped, reason, threadDAP, hasThread, threadVID, nil
}

// DrainOutputs returns and clears captured OutputEvent entries for serverID.
func (r *Router) DrainOutputs(serverID core.ServerID) ([]OutputEntry, error) {
	srv, err := r.server(serverID)
	if err != nil {
		return nil, err
	}
	return srv.drainOutputs(), nil
}

// Virtualize maps a (serverID, currentEpoch, kind, dapID) to a VirtualID.
func (r *Router) Virtualize(serverID core.ServerID, kind core.IDKind, dapID core.DAPID) (core.VirtualID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	srv, ok := r.servers[serverID]
	if !ok {
		return 0, fmt.Errorf("%w: %d", core.ErrUnknownServer, serverID)
	}
	srv.mu.Lock()
	epoch := srv.epoch
	srv.mu.Unlock()
	return r.table.Virtualize(serverID, epoch, kind, dapID)
}

// Resolve translates a VirtualID back to its Binding and verifies expectedKind.
// Distinct errors are preserved: core.ErrStaleEpoch vs core.ErrUnknownID vs ErrKindMismatch.
func (r *Router) Resolve(vid core.VirtualID, expectedKind core.IDKind) (core.Binding, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b, err := r.table.Resolve(vid)
	if err != nil {
		return core.Binding{}, err
	}
	if b.Kind != expectedKind {
		return core.Binding{}, fmt.Errorf("%w: handle %d is %s, expected %s", ErrKindMismatch, vid, b.Kind, expectedKind)
	}
	return b, nil
}

// TombstoneKinds invalidates live handles of the specified kinds on serverID
// (for example KindFrame and KindVariable on resume) without advancing the
// server epoch or disturbing other kinds or servers.
func (r *Router) TombstoneKinds(serverID core.ServerID, kinds ...core.IDKind) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.table.TombstoneKinds(serverID, kinds...)
}

// BumpEpoch advances serverID's incarnation, tombstoning all previous handles
// so subsequent Resolve calls return core.ErrStaleEpoch.
func (r *Router) BumpEpoch(serverID core.ServerID) (core.Epoch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	srv, ok := r.servers[serverID]
	if !ok {
		return 0, fmt.Errorf("%w: %d", core.ErrUnknownServer, serverID)
	}
	epoch, err := r.table.BumpEpoch(serverID)
	if err != nil {
		return 0, err
	}
	srv.mu.Lock()
	srv.epoch = epoch
	srv.clearAllStopsLocked()
	srv.mu.Unlock()
	return epoch, nil
}

// Respawn shuts down serverID's current adapter transport, advances its epoch
// (tombstoning all previous handles with core.ErrStaleEpoch), and spawns a
// replacement backend under the same ServerID without disturbing sibling servers.
func (r *Router) Respawn(ctx context.Context, serverID core.ServerID, b adapter.Backend, stderr io.Writer) (core.Epoch, error) {
	r.mu.Lock()
	oldSrv, ok := r.servers[serverID]
	if !ok {
		r.mu.Unlock()
		return 0, fmt.Errorf("%w: %d", core.ErrUnknownServer, serverID)
	}
	r.mu.Unlock()

	dctx, cancel := context.WithTimeout(ctx, cancelTimeout)
	discDone := make(chan struct{})
	term := true
	go func() {
		defer close(discDone)
		_, _ = oldSrv.sendAndWait(dctx, string(dap.CommandDisconnectRequest), dap.DisconnectArguments{
			TerminateDebuggee: &term,
		})
	}()
	select {
	case <-discDone:
	case <-dctx.Done():
	}
	cancel()

	oldSrv.closeTransport()
	<-discDone

	r.mu.Lock()
	cur, ok := r.servers[serverID]
	if !ok || cur != oldSrv {
		r.mu.Unlock()
		return 0, fmt.Errorf("%w: server %d", ErrServerNotLive, serverID)
	}
	epoch, err := r.table.BumpEpoch(serverID)
	r.mu.Unlock()
	if err != nil {
		return 0, err
	}

	rwc, err := b.Spawn(ctx, stderr)
	if err != nil {
		oldSrv.mu.Lock()
		oldSrv.phase = PhaseCrashed
		oldSrv.epoch = epoch
		oldSrv.lastErr = err.Error()
		oldSrv.mu.Unlock()
		return epoch, err
	}

	r.mu.Lock()
	if _, stillPresent := r.servers[serverID]; !stillPresent {
		r.mu.Unlock()
		_ = rwc.Close()
		_ = b.Close()
		return epoch, fmt.Errorf("%w: server %d", ErrServerNotLive, serverID)
	}
	r.servers[serverID] = newManagedServer(r, serverID, epoch, b, rwc)
	r.mu.Unlock()
	return epoch, nil
}

// Stop sends a best-effort DAP disconnect, closes serverID's backend, and
// releases only serverID's bindings in core.Table without disturbing any other server.
func (r *Router) Stop(ctx context.Context, serverID core.ServerID, detach bool) error {
	r.mu.Lock()
	srv, ok := r.servers[serverID]
	if !ok {
		r.mu.Unlock()
		return fmt.Errorf("%w: %d", core.ErrUnknownServer, serverID)
	}
	r.mu.Unlock()

	dctx, cancel := context.WithTimeout(ctx, cancelTimeout)
	discDone := make(chan struct{})
	term := !detach
	go func() {
		defer close(discDone)
		_, _ = srv.sendAndWait(dctx, string(dap.CommandDisconnectRequest), dap.DisconnectArguments{
			TerminateDebuggee: &term,
		})
	}()
	select {
	case <-discDone:
	case <-dctx.Done():
	}
	cancel()

	// Closing the transport unblocks any stuck WriteRaw (e.g., a wedged adapter
	// whose stdin pipe is full) and stops the pump cleanly.
	srv.closeTransport()
	<-discDone

	r.mu.Lock()
	delete(r.servers, serverID)
	r.table.ReleaseServer(serverID)
	r.mu.Unlock()
	return nil
}

// CloseAll stops every active adapter.
func (r *Router) CloseAll(ctx context.Context) {
	r.mu.Lock()
	ids := make([]core.ServerID, 0, len(r.servers))
	for id := range r.servers {
		ids = append(ids, id)
	}
	r.mu.Unlock()
	for _, id := range ids {
		_ = r.Stop(ctx, id, false)
	}
}

// ListSessions returns snapshots of all tracked servers.
func (r *Router) ListSessions() []SessionInfo {
	r.mu.Lock()
	srvs := make([]*managedServer, 0, len(r.servers))
	for _, srv := range r.servers {
		srvs = append(srvs, srv)
	}
	r.mu.Unlock()
	out := make([]SessionInfo, 0, len(srvs))
	for _, srv := range srvs {
		out = append(out, srv.info())
	}
	return out
}

// Info returns the SessionInfo snapshot for serverID.
func (r *Router) Info(serverID core.ServerID) (SessionInfo, error) {
	srv, err := r.server(serverID)
	if err != nil {
		return SessionInfo{}, err
	}
	return srv.info(), nil
}

// Subscribe registers a non-blocking buffered subscriber for router events.
func (r *Router) Subscribe() (uint64, <-chan RouterEvent) {
	r.subMu.Lock()
	defer r.subMu.Unlock()
	r.nextID++
	id := r.nextID
	ch := make(chan RouterEvent, 64)
	r.subs[id] = ch
	return id, ch
}

// Unsubscribe removes a subscriber previously created by Subscribe.
func (r *Router) Unsubscribe(id uint64) {
	r.subMu.Lock()
	ch, ok := r.subs[id]
	if ok {
		delete(r.subs, id)
		close(ch)
	}
	r.subMu.Unlock()
}

func (r *Router) broadcast(ev RouterEvent) {
	r.subMu.Lock()
	for _, ch := range r.subs {
		// Non-blocking send guarantees a slow subscriber can never wedge the
		// adapter pump (OutboxDrains liveness).
		select {
		case ch <- ev:
		default:
		}
	}
	r.subMu.Unlock()
}

func (r *Router) server(id core.ServerID) (*managedServer, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	srv, ok := r.servers[id]
	if !ok {
		return nil, fmt.Errorf("%w: %d", core.ErrUnknownServer, id)
	}
	return srv, nil
}
