------------------------- MODULE DapLifecycleApalache -------------------------
(*
 * Apalache symbolic model-checking wrapper for DapLifecycle at MaxRequests = 2
 * (beyond TLC's explicit-state limit of MaxRequests = 1).
 *)
EXTENDS DapLifecycle

CInit ==
    /\ MaxServers = 2
    /\ MaxHandles = 2
    /\ MaxRequests = 2

SafetyInvariants ==
    /\ NoOrphanResponses
    /\ AnsweredWasInflight
    /\ NoTokenCollision
    /\ CrossServerIsolation
    /\ NotificationsAreAttributable

================================================================================
