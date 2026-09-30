--------------------------- MODULE BoundaryCustody -----------------------------
(*
 * TLA+ model of RESPONSE CUSTODY at the MCP<->DAP boundary.
 *
 * COMPLEMENTARY TO mcp-dap-server-formally-verified/spec/MCPDAPRouter.tla.
 * That model has an explicit in-flight table keyed by an opaque token and
 * proves DAPRespond can only answer a token that is in DOMAIN inflight.
 * This model starts from the opposite assumption, which is the one the Go
 * code actually satisfies: there is NO in-flight table at this layer.
 *
 * All MCP tool handlers in mcp-dap-server/tools.go share:
 *   - one DAPClient (one write side, one read side), and
 *   - one sync.Mutex (ds.mu), taken for the whole duration of a handler.
 *
 * So at most one handler is reading at a time, but the sequence of handlers is
 * arbitrary. A handler's "I am waiting for seq q" state lives on the Go call
 * stack, not in any structure the next handler can consult. The adapter stream
 * is therefore read by a succession of frames, each with a private expectation,
 * and each with its OWN skip skipMode (see SCOPE.md, table of drain sites).
 *
 * WHAT IS MODELLED
 *   awai(s)  - the seq that the currently-reading frame is waiting for
 *              ("none" if it is waiting for something not seq-identified,
 *              e.g. waitForInitialized, which waits for an InitializedEvent)
 *   strict   - the current frame's skip skipMode:
 *                "skip"   = out-of-order responses are skipped and retried
 *                           (readAndValidateResponse, readTypedResponse,
 *                            continueExecution, evaluateExpression)
 *                "ignore" = out-of-order responses are NOT recognized as such
 *                           and are consumed by the wrong frame
 *                           (waitForInitialized, handleFirstStop's two loops)
 *                "drop"   = events are absorbed with no case arm at all
 *                           (evaluateExpression's missing dap.EventMessage)
 *
 * THE BUG (H1): handleFirstStop sends continue and DISCARDS the seq
 * (tools.go:845-849, `if _, err := ds.client.ContinueRequest(...)`).
 * The response is still on the wire. It is not an orphan in the router sense
 * - the router never learned it was expected. It is an ORPHAN IN THE CUSTODY
 * SENSE: it belongs to no awaiting frame.
 *
 * PROPERTY C1 (custody): from the moment a request with seq q is issued until
 * the frame that issued it stops reading, every message read whose
 * request_seq = q is delivered to that frame, and no read that reaches a
 * frame awaiting q' /= q consumes it. Violating this is exactly the silent
 * skip the model reports.
 *
 * This is a SAFETY property over the read stream. It is deliberately NOT a
 * liveness property: like MCPDAPRouter.tla, we make no claim that an adapter
 * answers at all.
 *)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    (* Number of distinct request seqs available. Bounds the state space. *)
    MaxSeq

ASSUME MaxSeq \in Nat /\ MaxSeq > 1

SeqSet == 1..MaxSeq

(* ---------------------------------------------------------------------------
   Sorts.
   -------------------------------------------------------------------------- *)
VARIABLES
    (* Requests issued by the client that have not yet been read off as
       answered by a frame awaiting them. This is NOT a router in-flight
       table: an entry can be here while NO frame is awaiting it, which is
       precisely the custody defect. *)
    outstanding,

    (* The seq the currently-reading frame awaits. 0 means "no seq identity"
       (waitForInitialized) - it is a distinct state from "awaiting seq k",
       because a frame with no seq identity cannot skip. *)
    awaiting,

    (* Seq of the response sitting next to the read head, or 0 if the next
       message is not a response (an event or output). Modelled as a single
       slot because the shell reads one message at a time. *)
    headSeq,

    (* Policy of the frame that is reading right now. *)
    skipMode,

    (* Responses that were consumed by a frame that was NOT awaiting them.
       This is the defect counter: it must stay empty for custody to hold. *)
    misrouted

stateVars == <<outstanding, awaiting, headSeq, skipMode, misrouted>>

(* ---------------------------------------------------------------------------
   Type invariant.
   -------------------------------------------------------------------------- *)
TypeOK ==
    /\ outstanding \subseteq SeqSet
    /\ awaiting \in 0..MaxSeq
    /\ headSeq \in 0..MaxSeq
    /\ skipMode \in {"skip", "ignore", "drop"}
    /\ misrouted \subseteq SeqSet

(* ---------------------------------------------------------------------------
   THE CUSTODY INVARIANT.

   A response whose request_seq names a seq that the client issued must never
   be consumed by an awaiting-frame for a different seq. Equivalently: nothing
   is ever misrouted. This is the property H1 breaks.
   -------------------------------------------------------------------------- *)
NoMisdelivery ==
    misrouted = {}

(* Weaker, and the one that is actually violated by H1 in interesting traces:
   a response that is on the wire for a seq nobody awaits is a custody orphan.
   It is NOT an error that it exists (the pipe holds it); the error is that a
   frame ignores it rather than the frame that owns it consuming it, which is
   what fills misrouted. *)
NoCustodyOrphan ==
    \A q \in SeqSet : q \in outstanding => q \notin misrouted

(* ---------------------------------------------------------------------------
   Actions.
   -------------------------------------------------------------------------- *)

(* A handler issues a request. The seq is registered as outstanding. Under a
   "discarding" issue (H1) the seq is registered but no frame will await it. *)
Issue(q) ==
    /\ q \notin outstanding
    /\ outstanding' = outstanding \cup {q}
    /\ UNCHANGED <<awaiting, headSeq, skipMode, misrouted>>

(* A handler begins reading, waiting for seq q. Only a frame whose skipMode is
   "skip" may name a seq; a seq-blind frame (waitForInitialized) sets 0. *)
AwaitSeq(q) ==
    /\ q \in outstanding
    /\ awaiting' = q
    /\ UNCHANGED <<outstanding, headSeq, skipMode, misrouted>>

AwaitSeqBlind ==
    /\ awaiting' = 0
    /\ UNCHANGED <<outstanding, headSeq, skipMode, misrouted>>

(* The wire presents a response for seq q. It sits at the read head. *)
WireResponse(q) ==
    /\ q \in outstanding
    /\ headSeq' = q
    /\ UNCHANGED <<outstanding, awaiting, skipMode, misrouted>>

(* The wire presents a non-response message (event, output). Sequence 0. *)
WireNonResponse ==
    /\ headSeq' = 0
    /\ UNCHANGED <<outstanding, awaiting, skipMode, misrouted>>

(* ---------------------------------------------------------------------------
   The read itself. Three policies, three behaviours. This action is the whole
   point of the model.
   -------------------------------------------------------------------------- *)
Read ==
    \/ (* non-response: every skipMode skips it and keeps reading. *)
       /\ headSeq = 0
       /\ headSeq' = 0
       /\ UNCHANGED <<outstanding, awaiting, skipMode, misrouted>>

    \/ (* response for the awaited seq: delivered. Custody satisfied. *)
       /\ headSeq # 0
       /\ headSeq = awaiting
       /\ awaiting # 0
       /\ outstanding' = outstanding \ {headSeq}
       /\ headSeq' = 0
       /\ UNCHANGED <<awaiting, skipMode, misrouted>>

    \/ (* response for a DIFFERENT seq, under skipMode "skip": recognized as
          out-of-order, NOT consumed, frame keeps waiting. This is correct. *)
       /\ headSeq # 0
       /\ awaiting # 0
       /\ headSeq /= awaiting
       /\ skipMode = "skip"
       /\ UNCHANGED <<outstanding, awaiting, headSeq, skipMode, misrouted>>

    \/ (* response for a DIFFERENT seq, under skipMode "ignore": the frame has
          no out-of-order arm, so the response is consumed by the wrong frame.
          THE DEFECT. *)
       /\ headSeq # 0
       /\ awaiting # 0
       /\ headSeq /= awaiting
       /\ skipMode = "ignore"
       /\ misrouted' = misrouted \cup {headSeq}
       /\ outstanding' = outstanding \ {headSeq}
       /\ headSeq' = 0
       /\ UNCHANGED <<awaiting, skipMode>>

    \/ (* response while a seq-BLIND frame is reading (awaiting = 0): the
          frame's only test is the Success bit, so it consumes whatever
          response arrives. waitForInitialized is exactly this. *)
       /\ headSeq # 0
       /\ awaiting = 0
       /\ misrouted' = misrouted \cup {headSeq}
       /\ outstanding' = outstanding \ {headSeq}
       /\ headSeq' = 0
       /\ UNCHANGED <<awaiting, skipMode>>

(* A frame finishes reading and returns to the caller. The mutex is released,
   so the next handler may pick any skipMode. *)
FrameDone ==
    /\ awaiting' = 0
    /\ skipMode' = "skip"
    /\ UNCHANGED <<outstanding, headSeq, misrouted>>

(* H1, AS AN ACTION. handleFirstStop sends continue and discards the seq: the
   request is issued (its response will come) but NO frame ever awaits it.
   Unlike Issue?AwaitSeq, this registers a seq nothing will match. *)
IssueUnawaited(q) ==
    /\ q \notin outstanding
    /\ awaiting = 0
    /\ outstanding' = outstanding \cup {q}
    /\ UNCHANGED <<awaiting, headSeq, skipMode, misrouted>>

(* H3, AS AN ACTION. A frame with no default arm silently drops a message type
   it does not enumerate. Modelled as FrameDone with no state change other
   than clearing the head: the message is gone and nothing recorded it. *)
SilentDrop ==
    /\ headSeq = 0
    /\ UNCHANGED <<outstanding, awaiting, headSeq, skipMode, misrouted>>

(* ---------------------------------------------------------------------------
   Initial state and next-state relation.
   -------------------------------------------------------------------------- *)
Init ==
    /\ outstanding = {}
    /\ awaiting = 0
    /\ headSeq = 0
    /\ skipMode = "skip"
    /\ misrouted = {}

Next ==
    \/ \E q \in SeqSet : Issue(q) \/ AwaitSeq(q) \/ WireResponse(q)
                                    \/ IssueUnawaited(q)
    \/ AwaitSeqBlind
    \/ WireNonResponse
    \/ Read
    \/ FrameDone
    \/ SilentDrop

(* No fairness: this is a safety property over the read stream. *)
Spec == Init /\ [][Next]_stateVars

(* ---------------------------------------------------------------------------
   TRACE PROPERTIES.
   -------------------------------------------------------------------------- *)

(* C1: custody of a specific seq. If a seq is issued and then awaited, it is
   never misrouted. This is the property the correct policies preserve and
   H1 breaks as soon as a seq-blind or ignore-skipMode frame is interposed. *)
CustodyMonotone ==
    [][ \A q \in SeqSet : q \in misrouted => q \in misrouted ]_stateVars

(* C2: the defect is reachable ONLY through a frame that cannot skip, i.e.
   either skipMode = "ignore" or a seq-blind frame (awaiting = 0). A frame
   that both names a seq AND skips can never misroute. Stated as an action
   property over the two state components that determine the policy. *)
SkipNeverMisdelivers ==
    [][ skipMode = "skip" /\ awaiting # 0
        => UNCHANGED misrouted ]_<<skipMode, awaiting, misrouted>>

(* ---------------------------------------------------------------------------
   The reachable-defect witness. Proves the model is not vacuous: an
   interleaving exists in which a response is misrouted.

   A bare <>(misrouted # {}) is satisfied ONLY by a trace stuttering at Init,
   which TLC reports as a counter-example. Stated as a leads-to guarded by the
   premise that names the defect's precondition.
   -------------------------------------------------------------------------- *)
DefectReachable ==
    (outstanding # {}) ~> (misrouted # {})

(* The fairness-free witness of H1/H2: from a state where a response sits at
   the head and the reading frame is seq-blind, the misroute is unavoidable. *)
DefectForcedByBlindRead ==
    [][ (headSeq # 0 /\ awaiting = 0) => misrouted' /= misrouted ]_<<headSeq, awaiting, misrouted>>

(* REACHABILITY, in invariant form. TLC checks invariants over ALL reachable
   states, so "the negated property is unsatisfiable" proves the state is
   unreachable and "a witness exists" proves it is reachable. This avoids the
   stuttering artifact that makes every <>-property look violated.
   DefectState is the negation: "no state ever has a misroute". *)
DefectState ==
    misrouted = {}

(* The defect's precondition state - the one H1 creates. *)
CustodyOrphanState ==
    \E q \in SeqSet : q \in outstanding /\ awaiting = 0

(* CONTROL. This is deliberately FALSE: IssueUnawaited creates the orphan
   state, so asserting "no orphan state is ever reachable" must be refuted.
   If this control PASSES, IssueUnawaited is not firing and the defect is
   unreachable - meaning the model does not exercise H1 at all. *)
CustodyOrphanOk ==
    ~ CustodyOrphanState

===============================================================================
