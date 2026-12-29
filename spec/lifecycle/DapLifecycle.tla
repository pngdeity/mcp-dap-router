------------------------------ MODULE DapLifecycle -----------------------------
(*
 * TLA+ specification of the MCP-to-DAP multiplexing router lifecycle.
 *
 * TIER 1 OF 3. Covers lifecycle management, concurrency, and response custody
 * across spawning, crashing, terminating, and restarting adapters.
 *
 * Represents inflight entries as records [client: Int, server: Int, epoch: Int]
 * so both TLC (explicit-state + liveness) and Apalache (symbolic SMT checking
 * at larger MaxRequests bounds) check the exact same module.
 *)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    \* @type: Int;
    MaxServers,
    \* @type: Int;
    MaxHandles,
    \* @type: Int;
    MaxRequests

ASSUME MaxServers \in Nat /\ MaxServers > 0
ASSUME MaxHandles \in Nat /\ MaxHandles > 0
ASSUME MaxRequests \in Nat /\ MaxRequests > 0

VARIABLES
    \* @type: Int -> Str;
    phase,
    \* @type: Int -> Set(Int);
    bindings,
    \* @type: Int -> Int;
    epoch,
    \* @type: Int -> { client: Int, server: Int, epoch: Int };
    inflight,
    \* @type: Set({ token: Int, server: Int, epoch: Int });
    outbox,
    \* @type: Set({ client: Int, server: Int });
    notify,
    \* @type: Set({ token: Int, server: Int, epoch: Int });
    answered,
    \* @type: Set(Int);
    everIssued,
    \* @type: Set(Int);
    deadClients

vars == <<phase, bindings, epoch, inflight, outbox, notify, answered, everIssued, deadClients>>

Servers == 1..MaxServers
Clients == 1..MaxRequests
Handles == 1..MaxHandles
Tokens == 1..(MaxRequests * MaxServers)

\* ---------------------------------------------------------------------------
\* Type invariant.
\* ---------------------------------------------------------------------------

TypeOK ==
    /\ phase \in [Servers -> {"init", "configuring", "live", "crashed", "stopped"}]
    /\ bindings \in [Servers -> SUBSET Handles]
    /\ epoch \in [Servers -> 0..(MaxRequests + 2)]
    /\ deadClients \subseteq Clients
    /\ everIssued \subseteq Tokens
    /\ DOMAIN inflight \subseteq Tokens
    /\ \A t \in DOMAIN inflight :
        /\ inflight[t].client \in Clients
        /\ inflight[t].server \in Servers
        /\ inflight[t].epoch \in 0..(MaxRequests + 2)
    /\ outbox \in SUBSET [token : Tokens, server : Servers, epoch : 0..(MaxRequests + 2)]
    /\ notify \in SUBSET [client : Clients, server : Servers]
    /\ answered \in SUBSET [token : Tokens, server : Servers, epoch : 0..(MaxRequests + 2)]

\* ---------------------------------------------------------------------------
\* Safety invariants.
\* ---------------------------------------------------------------------------

\* Every response in outbox belongs to a token actually issued and either still
\* in flight or already answered.
NoOrphanResponses ==
    \A r \in outbox :
        /\ r.token \in everIssued
        /\ (r.token \in DOMAIN inflight \/ \E a \in answered : a.token = r.token)

\* Non-vacuous: every answered response carries a token recorded in everIssued
\* when DispatchBody accepted the request.
AnsweredWasInflight ==
    \A a \in answered : a.token \in everIssued

\* Distinct queue entries never share a token.
NoTokenCollision ==
    /\ \A r1, r2 \in outbox : r1.token = r2.token => r1 = r2
    /\ \A a1, a2 \in answered : a1.token = a2.token => a1 = a2

\* Named safety property: tearing down or crashing one server never disturbs
\* another server's bindings, and live handle namespaces stay disjoint.
CrossServerIsolation ==
    /\ \A s \in Servers : phase[s] = "stopped" => bindings[s] = {}
    /\ \A s \in Servers : phase[s] \in {"live", "configuring"} => bindings[s] \subseteq Handles
    /\ \A s, t \in Servers : s /= t => bindings[s] \cap bindings[t] = {}

\* No queued notification is attributed to a stopped server.
NotificationsAreAttributable ==
    \A n \in notify : phase[n.server] /= "stopped"

\* ---------------------------------------------------------------------------
\* Actions.
\* ---------------------------------------------------------------------------

SpawnServer(s) ==
    /\ phase[s] = "init"
    /\ phase' = [phase EXCEPT ![s] = "configuring"]
    /\ epoch' = [epoch EXCEPT ![s] = epoch[s] + 1]
    /\ UNCHANGED <<bindings, inflight, outbox, notify, answered, everIssued, deadClients>>

ServerLive(s) ==
    /\ phase[s] = "configuring"
    /\ phase' = [phase EXCEPT ![s] = "live"]
    /\ UNCHANGED <<bindings, epoch, inflight, outbox, notify, answered, everIssued, deadClients>>

ServerCrash(s) ==
    /\ phase[s] \in {"configuring", "live"}
    /\ phase' = [phase EXCEPT ![s] = "crashed"]
    /\ UNCHANGED <<bindings, epoch, inflight, outbox, notify, answered, everIssued, deadClients>>

ServerTerminate(s) ==
    /\ phase[s] \in {"configuring", "live", "crashed"}
    /\ phase' = [phase EXCEPT ![s] = "stopped"]
    /\ bindings' = [bindings EXCEPT ![s] = {}]
    /\ notify' = {n \in notify : n.server /= s}
    /\ epoch' = [epoch EXCEPT ![s] = epoch[s] + 1]
    /\ UNCHANGED <<inflight, outbox, answered, everIssued, deadClients>>

DispatchBody(c, s) ==
    /\ phase[s] \in {"configuring", "live"}
    /\ c \notin deadClients
    /\ \E t \in Tokens :
        /\ t \notin everIssued
        /\ t \notin DOMAIN inflight
        /\ inflight' = inflight @@ (t :> [client |-> c, server |-> s, epoch |-> epoch[s]])
        /\ everIssued' = everIssued \cup {t}
        /\ UNCHANGED <<phase, bindings, epoch, outbox, notify, answered, deadClients>>

DAPRespond(s, t) ==
    /\ phase[s] \in {"live", "crashed"}
    /\ t \in DOMAIN inflight
    /\ inflight[t].server = s
    /\ ~(\E r \in outbox : r.token = t)
    /\ ~(\E a \in answered : a.token = t)
    /\ outbox' = outbox \cup {[token |-> t, server |-> s, epoch |-> inflight[t].epoch]}
    /\ UNCHANGED <<phase, bindings, epoch, inflight, notify, answered, everIssued, deadClients>>

DAPEvent(s) ==
    \E c \in Clients :
        /\ c \notin deadClients
        /\ phase[s] \in {"live", "crashed"}
        /\ notify' = notify \cup {[client |-> c, server |-> s]}
        /\ UNCHANGED <<phase, bindings, epoch, inflight, outbox, answered, everIssued, deadClients>>

\* Deliver a response ONLY when its epoch matches the server's current epoch.
\* Stale-epoch responses are discarded by PumpStale instead.
Pump(t) ==
    \E r \in outbox :
        /\ r.token = t
        /\ r.epoch = epoch[r.server]
        /\ notify' =
            IF phase[r.server] = "stopped" \/ t \notin DOMAIN inflight
            THEN notify
            ELSE notify \cup {[client |-> inflight[t].client, server |-> r.server]}
        /\ answered' = answered \cup {r}
        /\ inflight' = [x \in (DOMAIN inflight) \ {t} |-> inflight[x]]
        /\ outbox' = outbox \ {r}
        /\ UNCHANGED <<phase, bindings, epoch, everIssued, deadClients>>

\* Discard a response whose epoch has been superseded by ServerTerminate.
PumpStale(t) ==
    \E r \in outbox :
        /\ r.token = t
        /\ r.epoch /= epoch[r.server]
        /\ outbox' = outbox \ {r}
        /\ UNCHANGED <<phase, bindings, epoch, inflight, notify, answered, everIssued, deadClients>>

ClientDisconnect(c) ==
    /\ c \notin deadClients
    /\ deadClients' = deadClients \cup {c}
    /\ UNCHANGED <<phase, bindings, epoch, inflight, outbox, notify, answered, everIssued>>

RejectStaleHandle(c, s) ==
    /\ c \notin deadClients
    /\ s \in Servers
    /\ phase[s] \in {"configuring", "live", "crashed"}
    /\ notify' = notify \cup {[client |-> c, server |-> s]}
    /\ UNCHANGED <<phase, bindings, epoch, inflight, outbox, answered, everIssued, deadClients>>

Alloc(s, h) ==
    /\ phase[s] \in {"live", "configuring"}
    /\ h \in Handles
    /\ \A t \in Servers : h \notin bindings[t]
    /\ bindings' = [bindings EXCEPT ![s] = bindings[s] \cup {h}]
    /\ UNCHANGED <<phase, epoch, inflight, outbox, notify, answered, everIssued, deadClients>>

Dealloc(s, h) ==
    /\ h \in bindings[s]
    /\ bindings' = [bindings EXCEPT ![s] = bindings[s] \ {h}]
    /\ UNCHANGED <<phase, epoch, inflight, outbox, notify, answered, everIssued, deadClients>>

\* ---------------------------------------------------------------------------
\* Initial state, next-state, and fairness.
\* ---------------------------------------------------------------------------

Init ==
    /\ phase = [s \in Servers |-> "init"]
    /\ bindings = [s \in Servers |-> {}]
    /\ epoch = [s \in Servers |-> 0]
    /\ inflight = [t \in {} |-> [client |-> 1, server |-> 1, epoch |-> 0]]
    /\ outbox = {}
    /\ notify = {}
    /\ answered = {}
    /\ everIssued = {}
    /\ deadClients = {}

Next ==
    \/ \E s \in Servers :
        SpawnServer(s) \/ ServerLive(s) \/ ServerCrash(s)
        \/ ServerTerminate(s) \/ DAPEvent(s)
    \/ \E s \in Servers, t \in Tokens : DAPRespond(s, t)
    \/ \E s \in Servers, h \in Handles : Alloc(s, h) \/ Dealloc(s, h)
    \/ \E c \in Clients, s \in Servers : DispatchBody(c, s) \/ RejectStaleHandle(c, s)
    \/ \E t \in Tokens : Pump(t) \/ PumpStale(t)
    \/ \E c \in Clients : ClientDisconnect(c)

Spec ==
    /\ Init
    /\ [][Next]_vars
    /\ \A s \in Servers : WF_vars(ServerLive(s))
    /\ \A t \in Tokens : WF_vars(Pump(t) \/ PumpStale(t))

\* Liveness: every response already placed into the router's outbox is drained
\* (either delivered by Pump or discarded by PumpStale), regardless of whether
\* the adapter crashes or terminates.
OutboxDrains ==
    \A t \in Tokens :
        (t \in {r.token : r \in outbox}) ~> (t \notin {r.token : r \in outbox})

================================================================================
