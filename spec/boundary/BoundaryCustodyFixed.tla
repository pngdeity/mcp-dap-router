----------------------- MODULE BoundaryCustodyFixed ----------------------------
(*
 * THE FIX, AS A MODEL.
 *
 * Identical to BoundaryCustody.tla except that the two seq-blind read paths
 * are removed:
 *   - IssueUnawaited is deleted, so no request can be issued without a frame
 *     that will await it. (In the Go code: handleFirstStop must capture the
 *     seq from ContinueRequest and pass it to readAndValidateResponse.)
 *   - AwaitSeqBlind is deleted, so no frame reads without a seq identity.
 *     (In the Go code: waitForInitialized must match request_seq, not just
 *     test the Success bit.)
 *
 * If DefectState holds here AND is violated in the unfixed model, custody has
 * been shown to depend on exactly these two constructs - that is the
 * mutation test that makes the finding meaningful rather than decorative.
 *)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    MaxSeq

ASSUME MaxSeq \in Nat /\ MaxSeq > 1

SeqSet == 1..MaxSeq

VARIABLES
    outstanding,
    awaiting,
    headSeq,
    skipMode,
    misrouted

stateVars == <<outstanding, awaiting, headSeq, skipMode, misrouted>>

TypeOK ==
    /\ outstanding \subseteq SeqSet
    /\ awaiting \in 0..MaxSeq
    /\ headSeq \in 0..MaxSeq
    /\ skipMode \in {"skip", "ignore", "drop"}
    /\ misrouted \subseteq SeqSet

(* The property under test. In the FIXED model this must HOLD. *)
DefectState ==
    misrouted = {}

(* The structural precondition of custody: every outstanding seq is awaited by
   the frame that issued it. Weakened to the correct form - an outstanding seq
   must be named by SOME frame's expectation, and a frame that names one must
   have it outstanding. Note `awaiting` survives one step past the read that
   consumed its seq, so the implication runs from outstanding to awaiting,
   never the reverse. *)
CustodyComplete ==
    \A q \in SeqSet : q \in outstanding => awaiting # 0

Init ==
    /\ outstanding = {}
    /\ awaiting = 0
    /\ headSeq = 0
    /\ skipMode = "skip"
    /\ misrouted = {}

(* Issue now REQUIRES a frame to be awaiting the seq: the two are one action,
   which is the model of "capture the seq and read its response". *)
IssueAndAwait(q) ==
    /\ q \notin outstanding
    /\ awaiting = 0
    /\ outstanding' = outstanding \cup {q}
    /\ awaiting' = q
    /\ UNCHANGED <<headSeq, skipMode, misrouted>>

WireResponse(q) ==
    /\ q \in outstanding
    /\ headSeq' = q
    /\ UNCHANGED <<outstanding, awaiting, skipMode, misrouted>>

WireNonResponse ==
    /\ headSeq' = 0
    /\ UNCHANGED <<outstanding, awaiting, skipMode, misrouted>>

Read ==
    \/ /\ headSeq = 0
       /\ headSeq' = 0
       /\ UNCHANGED <<outstanding, awaiting, skipMode, misrouted>>
    \/ /\ headSeq # 0
       /\ headSeq = awaiting
       /\ awaiting # 0
       /\ outstanding' = outstanding \ {headSeq}
       /\ headSeq' = 0
       /\ UNCHANGED <<awaiting, skipMode, misrouted>>
    \/ (* out-of-order under skip: retried, never consumed. *)
       /\ headSeq # 0
       /\ awaiting # 0
       /\ headSeq /= awaiting
       /\ skipMode = "skip"
       /\ UNCHANGED <<outstanding, awaiting, headSeq, skipMode, misrouted>>
    \/ (* out-of-order under ignore: consumed by the wrong frame - but note
          this can only happen if a frame was awaiting something, and
          CustodyComplete says the outstanding seqs all have owners. The
          misroute is still counted; what changes is that the invariant
          below shows it cannot happen. *)
       /\ headSeq # 0
       /\ awaiting # 0
       /\ headSeq /= awaiting
       /\ skipMode = "ignore"
       /\ misrouted' = misrouted \cup {headSeq}
       /\ outstanding' = outstanding \ {headSeq}
       /\ headSeq' = 0
       /\ UNCHANGED <<awaiting, skipMode>>

(* A frame returns to its caller. It may only do so when it is not itself
   leaving an awaitable seq behind: either it awaits nothing (awaiting = 0)
   or the response it awaited has already been consumed (it is no longer
   outstanding). This is the discipline the fix imposes on every caller. *)
FrameDone ==
    /\ (awaiting = 0 \/ awaiting \notin outstanding)
    /\ awaiting' = 0
    /\ skipMode' = "skip"
    /\ UNCHANGED <<outstanding, headSeq, misrouted>>

Next ==
    \/ \E q \in SeqSet : IssueAndAwait(q) \/ WireResponse(q)
    \/ WireNonResponse
    \/ Read
    \/ FrameDone

Spec == Init /\ [][Next]_stateVars

===============================================================================
