----------------------- MODULE DapLifecycleOrphanControl -----------------------
(*
 * Negative control for DapLifecycle: allows an unissued orphan response into
 * outbox. Both NoOrphanResponses and AnsweredWasInflight must be violated.
 *)
EXTENDS DapLifecycle

InjectOrphan ==
    \E s \in Servers, t \in Tokens :
        /\ t \notin everIssued
        /\ outbox' = outbox \cup {[token |-> t, server |-> s, epoch |-> epoch[s]]}
        /\ UNCHANGED <<phase, bindings, epoch, inflight, notify, answered, everIssued, deadClients>>

BadNext == Next \/ InjectOrphan

BadSpec == Init /\ [][BadNext]_vars

================================================================================
