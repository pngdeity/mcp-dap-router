---------------------- MODULE BoundaryCustodyConcurrent ------------------------
(*
 * Concurrent-waiter response-custody model mirroring internal/shell/router:
 * multiple requests may be in flight simultaneously, each registered atomically
 * in `pending` when issued, removed on timeout/cancellation, and matched solely
 * by `request_seq` in the draining pump goroutine.
 *)
EXTENDS Naturals, FiniteSets, TLC

CONSTANTS
    MaxSeq

ASSUME MaxSeq \in Nat /\ MaxSeq > 1

SeqSet == 1..MaxSeq

VARIABLES
    outstanding,   \* requests issued on the wire and not yet drained by pump
    pending,       \* seqs with an active waiter channel in router's pending[seq]
    headSeq,       \* next response request_seq at read head (0 = non-response event)
    delivered,     \* set of seqs delivered to their owning waiter
    orphans,       \* responses dropped cleanly because waiter timed out / canceled
    misrouted      \* defect set: responses delivered to a non-owning waiter

vars == <<outstanding, pending, headSeq, delivered, orphans, misrouted>>

TypeOK ==
    /\ outstanding \subseteq SeqSet
    /\ pending \subseteq SeqSet
    /\ headSeq \in 0..MaxSeq
    /\ delivered \subseteq SeqSet
    /\ orphans \subseteq SeqSet
    /\ misrouted \subseteq SeqSet

DefectState ==
    misrouted = {}

ConcurrentCustody ==
    \A q \in pending : q \in outstanding

DeliveredOwned ==
    delivered \cap orphans = {}

Init ==
    /\ outstanding = {}
    /\ pending = {}
    /\ headSeq = 0
    /\ delivered = {}
    /\ orphans = {}
    /\ misrouted = {}

\* Atomic sequence allocation + waiter registration under pendingMu.
IssueAndRegister(q) ==
    /\ q \notin outstanding
    /\ q \notin delivered
    /\ q \notin orphans
    /\ outstanding' = outstanding \cup {q}
    /\ pending' = pending \cup {q}
    /\ UNCHANGED <<headSeq, delivered, orphans, misrouted>>

\* Caller ctx.Done() removes waiter from pending while wire response remains outstanding.
CancelWaiter(q) ==
    /\ q \in pending
    /\ pending' = pending \ {q}
    /\ UNCHANGED <<outstanding, headSeq, delivered, orphans, misrouted>>

WireResponse(q) ==
    /\ q \in outstanding
    /\ headSeq = 0
    /\ headSeq' = q
    /\ UNCHANGED <<outstanding, pending, delivered, orphans, misrouted>>

\* Sole pump goroutine matches strictly by request_seq.
PumpRead ==
    /\ headSeq # 0
    /\ IF headSeq \in pending
       THEN /\ delivered' = delivered \cup {headSeq}
            /\ pending' = pending \ {headSeq}
            /\ orphans' = orphans
       ELSE /\ delivered' = delivered
            /\ pending' = pending
            /\ orphans' = orphans \cup {headSeq}
    /\ outstanding' = outstanding \ {headSeq}
    /\ headSeq' = 0
    /\ UNCHANGED misrouted

Next ==
    \/ \E q \in SeqSet : IssueAndRegister(q) \/ CancelWaiter(q) \/ WireResponse(q)
    \/ PumpRead

Spec == Init /\ [][Next]_vars

================================================================================
