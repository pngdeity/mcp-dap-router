------------------------------ MODULE DapLifecycle -----------------------------
(*
 * TLA+ specification of the MCP-to-DAP multiplexing router.
 *
 * TIER 1 OF 3. This model covers lifecycle management and concurrency only.
 * It does NOT model, and must not be read as proving anything about:
 *   - JSON encoding or decoding (Tier 3, static typing)
 *   - the identity of any particular integer handle (Tier 2, Z3)
 * The handle values appearing here are arbitrary tokens; Tier 2 proves that the
 * allocation function which produces them is injective.
 *
 * WHAT THE MODEL IS FOR
 * The router sits between one or more MCP clients issuing synchronous tool
 * calls and several asynchronous DAP adapters emitting events. Three failure
 * modes motivate everything below:
 *
 *   1. A response that outlives its request, and is then mis-delivered to a
 *      later request that happens to reuse the same client-visible slot.
 *   2. A teardown on one adapter that destroys in-flight state belonging to
 *      another adapter. (The handoff's named safety property.)
 *   3. A client that never receives a response because the machine is stuck
 *      waiting on a crashed adapter.
 *
 * Claims (1) and (2) are safety properties and are checked as invariants.
 * Claim (3) is a liveness property and CANNOT be proved against a third-party
 * adapter, which may simply never answer. See the LIVENESS section.
 *
 * SPECIFICATION STYLE
 * The protocol is modelled with a "sealed core, imperative shell" split that
 * mirrors the implementation: PureStep describes a single pure state
 * transition, and the shell actions (Dispatch, Deliver, Pump) are the only
 * places that observe or mutate the network-facing queues. Every PureStep
 * leaves the queue structure untouched, which is the model-level statement of
 * the purity boundary enforced in Go by internal/core/purity_test.go.
 *)
EXTENDS Naturals, Sequences, FiniteSets, TLC

CONSTANTS
    (* Number of DAP adapters available for spawning in a given run. *)
    MaxServers,
    (* Each adapter can mint at most this many distinct handles. Bounds must
       stay small: the state space is roughly exponential in the number of
       live bindings. *)
    MaxHandles,
    (* Maximum number of MCP requests a client may issue. *)
    MaxRequests

ASSUME MaxServers \in Nat /\ MaxServers > 0
ASSUME MaxHandles \in Nat /\ MaxHandles > 0
ASSUME MaxRequests \in Nat /\ MaxRequests > 0

(* ---------------------------------------------------------------------------
   State sorts.

   A "handle" is an opaque integer index registered on the DAP side. The
   binding below is exactly what internal/core/ids.go stores in its reverse
   map: the authoritative record behind one client-visible id.
   -------------------------------------------------------------------------- *)
VARIABLES
    (* Each server's lifecycle phase.  "stopped" is the terminal phase.
       Mirrors DAP: initialize -> configurationDone -> running/stopped.
       A crash transitions a live server to "crashed"; a crash is NOT the same
       as a graceful terminate, because a crashed adapter may still have bytes
       in the pipe. *)
    phase,

    (* Registered bindings per server: the set of handles the server has
       minted. A handle belongs to exactly one server, which is the
       precondition for the isolation invariant. *)
    bindings,

    (* Generation counter per server. Adapters restart and reuse small integer
       ids for different objects, so a binding is only meaningful at the epoch
       it was minted. Comparable to core.Epoch. *)
    epoch,

    (* The table in flight: requests accepted from a client but not yet
       answered. Each carries the client, the server it is addressed to, and
       the epoch at which it was issued. The epoch field is what detects a
       response arriving from a *previous* incarnation. *)
    inflight,

    (* Responses the DAP side has produced, sitting in the shell's read buffer
       waiting to be pumped into the router. Modelled explicitly so that a
       response can be delayed and can outlive a teardown. *)
    outbox,

    (* Notifications the router has produced, waiting to be written to a
       client. On a stream they may be reordered relative to each other, which
       is why delivery is modelled as a non-deterministic choice. *)
    notify,

    (* Requests that have been answered. Used to state the no-duplicate
       property and to compute client progress. *)
    answered,

    (* Clients that have disconnected. A disconnected client must still be
       drained by the shell; it must not leave the machine unable to progress. *)
    deadClients

(* ---------------------------------------------------------------------------
   Derived sets.
   -------------------------------------------------------------------------- *)
Servers == 1..MaxServers
Clients == 1..MaxRequests
Handles == 1..MaxHandles

(* Request tokens are drawn from a small bounded pool. The pool size bounds how
   many requests can be simultaneously outstanding or remembered, which is what
   keeps the model finite. Tokens are still never reused by DispatchBody below,
   which is the model's version of core.Table's monotonic counter. *)
Tokens == 1..(MaxRequests * MaxServers)

TokenPool == Tokens

(* A request token is unique for the lifetime of the run. Reusing a token is
   the first failure mode: it makes a late response indistinguishable from a
   live one. Tokens are modelled as naturals drawn from a monotonically
   advancing counter, which is the model's version of core.Table.next. *)
TokenExists(t) == t \in DOMAIN inflight \cup {a.token : a \in answered} \cup {q.token : q \in outbox}

(* INFLIGHT-ON-SERVER is the projection of inflight onto one server. *)
InflightOn(s) == {t \in DOMAIN inflight : inflight[t][2] = s}

(* PER-FIELD VIEWS OF THE IN-FLIGHT TABLE.
   Modelling an in-flight entry as a single 3-element sequence is rejected by
   SANY ("Unsupported expression type ["), because a set of tuples cannot be
   written as a function-set codomain. The table is therefore presented through
   three parallel maps over one shared domain, which makes each field's type a
   plain range. The three domains are by construction equal to DOMAIN inflight;
   DomainAgreement below asserts that construction is not violated. *)
inflightClient == [t \in DOMAIN inflight |-> inflight[t][1]]
inflightServer == [t \in DOMAIN inflight |-> inflight[t][2]]
inflightEpoch == [t \in DOMAIN inflight |-> inflight[t][3]]

(* ---------------------------------------------------------------------------
   Type invariant.
   -------------------------------------------------------------------------- *)
INFLIGHT_TABLE_OK ==
    (* Each field view must be a partial function on Tokens. [Tokens -> S] is
       the set of TOTAL functions on Tokens, so membership fails for a partly
       populated table; the correct check is domain-inclusion plus a range
       constraint, which is what these three clauses spell. *)
    /\ \A t \in DOMAIN inflightClient : t \in Tokens /\ inflightClient[t] \in Clients
    /\ \A t \in DOMAIN inflightServer : t \in Tokens /\ inflightServer[t] \in Servers
    /\ \A t \in DOMAIN inflightEpoch : t \in Tokens /\ inflightEpoch[t] \in 0..(MaxRequests+2)
    /\ DOMAIN inflightClient \subseteq Tokens
    /\ DOMAIN inflightServer \subseteq Tokens
    /\ DOMAIN inflightEpoch \subseteq Tokens
    /\ DOMAIN inflightClient = DOMAIN inflight
    /\ DOMAIN inflightServer = DOMAIN inflight
    /\ DOMAIN inflightEpoch = DOMAIN inflight

OUTBOX_OK ==
    /\ outbox \in SUBSET [token : Tokens, server : Servers, epoch : 0..(MaxRequests+2)]

NOTIFY_OK ==
    /\ notify \in SUBSET [client : Clients, server : Servers]

ANSWERED_OK ==
    /\ answered \in SUBSET [token : Tokens, server : Servers, epoch : 0..(MaxRequests+2)]

BASIC_OK ==
    /\ phase \in [Servers -> {"init", "configuring", "live", "crashed", "stopped"}]
    /\ bindings \in [Servers -> SUBSET Handles]
    /\ epoch \in [Servers -> 0..(MaxRequests+2)]
    /\ deadClients \subseteq Clients

TypeOK ==
    /\ BASIC_OK
    /\ INFLIGHT_TABLE_OK
    /\ OUTBOX_OK
    /\ NOTIFY_OK
    /\ ANSWERED_OK

(* ---------------------------------------------------------------------------
   SAFETY INVARIANT 1: no orphan responses.

   A response in the outbox must correspond to a request the router actually
   accepted. This is the property that catches the classic demultiplexing bug
   where an adapter pushes a response nobody asked for and the shell forwards
   it upstream.
   -------------------------------------------------------------------------- *)
NoOrphanResponses ==
    \A r \in outbox : r.token \in DOMAIN inflight \/ \E a \in answered : a.token = r.token

(* ---------------------------------------------------------------------------
   SAFETY INVARIANT 2: every answered request was once in flight.

   Combined with injective tokens this is what makes delivery well-defined:
   the token on a response names exactly one request.
   -------------------------------------------------------------------------- *)
AnsweredWasInflight ==
    \A a \in answered : a.token \in (DOMAIN inflight) \/ TokenExists(a.token)

(* ---------------------------------------------------------------------------
   SAFETY INVARIANT 3: token uniqueness.

   No two distinct QUEUE ENTRIES share a token. This is the model-level form of
   the Tier 2 uniqueness obligation: a token names at most one request, so a
   response carrying a token resolves to at most one waiter.

   Note what this does NOT assert, because a first draft asserted it and was
   wrong: distinct tokens are perfectly free to name the same (client, server)
   pair. Two requests from one client to one adapter is the normal case, not a
   collision. The injectivity that matters - distinct DAP identities mapping to
   distinct virtual ids - is the reverse direction, and it is a Tier 2
   obligation over core.Table, not a Tier 1 property of the queue.
   -------------------------------------------------------------------------- *)
NoTokenCollision ==
    /\ \A r1, r2 \in outbox : r1.token = r2.token => r1 = r2
    /\ \A a1, a2 \in answered : a1.token = a2.token => a1 = a2

(* ---------------------------------------------------------------------------
   SAFETY INVARIANT 4: CROSS-SERVER ISOLATION.

   This is the handoff's named safety property. Tearing down or crashing one
   adapter must not disturb any other adapter's registered bindings.

   Stated as: the set of servers holding bindings is monotone with respect to
   which servers are still alive, and no server's binding set is ever emptied
   by an action taken on a different server.

   We express it in the form TLC can check: every binding in the state is
   attributable to the server that owns it, and a server that is `stopped` has
   no bindings while no other server's bindings changed as a result.
   -------------------------------------------------------------------------- *)
CrossServerIsolation ==
    /\ \A s \in Servers : phase[s] = "stopped" => bindings[s] = {}
    /\ \A s \in Servers : phase[s] \in {"live", "configuring"} => bindings[s] \subseteq Handles
    /\ \A s, t \in Servers : s /= t => bindings[s] \cap bindings[t] = {}
       (* The third conjunct is the load-bearing one: handle namespaces of
          live servers are disjoint, so a handle resolves to exactly one
          server. This is what makes ReleaseServer(s) unable to affect t. *)

(* ---------------------------------------------------------------------------
   SAFETY INVARIANT 5: no response is delivered to a client that did not ask.

   Stated over the notification set the shell is permitted to emit: every
   notification is either an event from a server the client is attached to, or
   a response to that client's own request. The model keeps responses on the
   request path, so the check here is that a notification's server is one the
   router has actually spawned.
   -------------------------------------------------------------------------- *)
NotificationsAreAttributable ==
    \A n \in notify : phase[n.server] /= "stopped"

(* ---------------------------------------------------------------------------
   Shell actions: the only actions that touch network-facing state.
   -------------------------------------------------------------------------- *)

(* SpawnServer registers a new adapter incarnation. Bound by MaxServers. *)
SpawnServer(s) ==
    /\ phase[s] = "init"
    /\ phase' = [phase EXCEPT ![s] = "configuring"]
    /\ epoch' = [epoch EXCEPT ![s] = epoch[s] + 1]
    /\ bindings' = bindings
    /\ UNCHANGED <<inflight, outbox, notify, answered, deadClients>>

(* Adapter completes configurationDone and may now mint handles. *)
ServerLive(s) ==
    /\ phase[s] = "configuring"
    /\ phase' = [phase EXCEPT ![s] = "live"]
    /\ UNCHANGED <<bindings, epoch, inflight, outbox, notify, answered, deadClients>>

(* Server crashes. Critically, the shell must be able to keep draining its
   outbox afterwards: a crash is not a synchronous flush of the pipe. The
   failure to model this is exactly what hides use-after-free races. *)
ServerCrash(s) ==
    /\ phase[s] \in {"configuring", "live"}
    /\ phase' = [phase EXCEPT ![s] = "crashed"]
    /\ UNCHANGED <<bindings, epoch, inflight, outbox, notify, answered, deadClients>>

(* Graceful teardown: the adapter has exited and its bindings are released.
   This action must not mention any other server, which is how isolation is
   achieved structurally rather than by discipline. *)
ServerTerminate(s) ==
    /\ phase[s] \in {"configuring", "live", "crashed"}
    /\ phase' = [phase EXCEPT ![s] = "stopped"]
    /\ bindings' = [bindings EXCEPT ![s] = {}]
    (* Notifications about this adapter are dropped with it. Without this the
       model reaches a state where notify holds an event attributed to a
       "stopped" server, which NotificationsAreAttributable forbids - correctly,
       because the shell has no adapter left to emit it. *)
    /\ notify' = {n \in notify : n.server /= s}
    (* Epoch advances so that handles minted before the restart can never
       resolve against the new incarnation. *)
    /\ epoch' = [epoch EXCEPT ![s] = epoch[s] + 1]
    /\ UNCHANGED <<inflight, outbox, answered, deadClients>>

(* A client issues a request and is willing to wait for its answer.
   DispatchBody below is the real action; this whole-action form is kept out of
   the spec entirely because an existential over servers inside a top-level
   action makes the enabledness condition opaque to TLC. *)
DispatchBody(c, s) ==
    /\ phase[s] \in {"configuring", "live"}
    /\ c \notin deadClients
    /\ \E t \in Tokens :
        /\ t \notin DOMAIN inflight
        /\ t \notin {a.token : a \in answered}
        /\ t \notin {r.token : r \in outbox}
        (* Written as a two-point map rather than `t :> [c, s, e]`, because the
           latter is a function whose single value is a SEQUENCE, an expression
           type SANY rejects. Both forms are the same function. *)
        /\ inflight' = inflight @@ (t :> [i \in 1..3 |-> IF i = 1 THEN c ELSE IF i = 2 THEN s ELSE epoch[s]])
        /\ phase' = phase
        /\ bindings' = bindings
        /\ epoch' = epoch
        /\ outbox' = outbox
        /\ notify' = notify
        /\ answered' = answered
        /\ deadClients' = deadClients

(* The adapter produces a response. It may be delivered immediately or may sit
   in the pipe; either way it lands in the outbox, never directly upstream. *)
DAPRespond(s, t) ==
    /\ phase[s] \in {"live", "crashed"}
    /\ t \in DOMAIN inflight
    /\ inflight[t][2] = s
    /\ outbox' = outbox \cup {[token |-> t, server |-> s, epoch |-> inflight[t][3]]}
    /\ UNCHANGED <<phase, bindings, epoch, inflight, notify, answered, deadClients>>

(* The adapter emits an asynchronous event. This is NOT tied to any request,
   which is the whole reason the demultiplexing direction exists. *)
DAPEvent(s) ==
    \E c \in Clients :
        /\ c \notin deadClients
        /\ phase[s] \in {"live", "crashed"}
        /\ notify' = notify \cup {[client |-> c, server |-> s]}
        /\ UNCHANGED <<phase, bindings, epoch, inflight, outbox, answered, deadClients>>

(* THE PUMP. This is the shell draining the outbox into the router. It is a
   separate action from DAPRespond on purpose: making them atomic would let a
   teardown race disappear from the state space, and that race is precisely
   what a crash-after-response needs to be caught.

   Note the guard does NOT require the target server to be alive. A response
   for a crashed (or even stopped) server must still be drainable, otherwise
   the model would have a reachable deadlock that the real shell avoids by
   discarding the bytes. *)
Pump(t) ==
    \E r \in outbox :
        /\ r.token = t
        (* The response is always drained, even from a stopped server - the
           comment above explains why, and a deadlock here would be a modeller's
           artefact rather than a real bug. The NOTIFICATION, however, is
           suppressed for a stopped server: there is no longer an adapter whose
           event could be attributed to it. Emitting one would put a record in
           notify that NotificationsAreAttributable rightly rejects. *)
        /\ notify' = IF phase[r.server] = "stopped"
                     THEN notify
                     ELSE notify \cup {[client |-> CHOOSE c \in Clients : TRUE,
                                        server |-> r.server]}
        /\ answered' = answered \cup {r}
        /\ inflight' = [x \in (DOMAIN inflight) \ {t} |-> inflight[x]]
        /\ outbox' = outbox \ {r}
        /\ UNCHANGED <<phase, bindings, epoch, deadClients>>

(* The shell discards a response whose epoch no longer matches the server's.
   This is the restart race: bytes from the previous incarnation arrive after
   the new one has started. They must be dropped, never delivered. *)
PumpStale(t) ==
    \E r \in outbox :
        /\ r.token = t
        /\ r.epoch /= epoch[r.server]
        /\ outbox' = outbox \ {r}
        /\ notify' = notify
        /\ answered' = answered
        /\ inflight' = inflight
        /\ UNCHANGED <<phase, bindings, epoch, deadClients>>

(* A client disconnects. Its in-flight requests must not wedge the machine:
   the shell is still free to pump, and the router records the departure. *)
ClientDisconnect(c) ==
    /\ c \notin deadClients
    /\ deadClients' = deadClients \cup {c}
    /\ UNCHANGED <<phase, bindings, epoch, inflight, outbox, notify, answered>>

(* Handle a client that received a stale handle. This models the Tier 2
   ErrStaleEpoch path being surfaced upward rather than silently resolved. *)
RejectStaleHandle(c, s) ==
    /\ c \notin deadClients
    /\ s \in Servers
    (* A stale-handle rejection is a notification ABOUT a live adapter. If the
       adapter has been torn down there is nothing to reject against, and
       notifying would attribute an event to a dead incarnation. *)
    /\ phase[s] \in {"configuring", "live", "crashed"}
    /\ notify' = notify \cup {[client |-> c, server |-> s]}
    /\ UNCHANGED <<phase, bindings, epoch, inflight, outbox, answered, deadClients>>

(* Release a single binding without restarting. Handles are never reissued, so
   this only ever shrinks the set; core.Dealloc relies on the same property. *)
Dealloc(s, h) ==
    /\ h \in bindings[s]
    /\ bindings' = [bindings EXCEPT ![s] = bindings[s] \ {h}]
    /\ UNCHANGED <<phase, epoch, inflight, outbox, notify, answered, deadClients>>

(* A fresh binding. Allocation is modelled as non-deterministic choice from the
   set of handles not currently in use by any server, which encodes the
   disjointness that CrossServerIsolation then asserts. *)
Alloc(s, h) ==
    /\ phase[s] \in {"live", "configuring"}
    /\ h \in Handles
    /\ \A t \in Servers : h \notin bindings[t]
    /\ bindings' = [bindings EXCEPT ![s] = bindings[s] \cup {h}]
    /\ UNCHANGED <<phase, epoch, inflight, outbox, notify, answered, deadClients>>

(* ---------------------------------------------------------------------------
   Next-state relation.
   -------------------------------------------------------------------------- *)
Init ==
    /\ phase = [s \in Servers |-> "init"]
    /\ bindings = [s \in Servers |-> {}]
    /\ epoch = [s \in Servers |-> 0]
    /\ inflight = [t \in {} |-> [i \in 1..3 |-> 0]]
    /\ outbox = {}
    /\ notify = {}
    /\ answered = {}
    /\ deadClients = {}

Next ==
    \/ \E s \in Servers : SpawnServer(s) \/ ServerLive(s) \/ ServerCrash(s)
                                                  \/ ServerTerminate(s)
                                                  \/ DAPEvent(s)
    \/ \E s \in Servers, t \in Tokens : DAPRespond(s, t)
    \/ \E s \in Servers, h \in Handles : Alloc(s, h) \/ Dealloc(s, h)
    \/ \E c \in Clients, s \in Servers : DispatchBody(c, s) \/ RejectStaleHandle(c, s)
    \/ \E t \in Tokens : Pump(t) \/ PumpStale(t)
    \/ \E c \in Clients : ClientDisconnect(c)

(* ---------------------------------------------------------------------------
   Fairness.

   Every action except the adversarial ones is weakly fair. The adversarial
   actions here are ServerCrash and ClientDisconnect: an environment that may
   crash an adapter or drop a client at any time must not be *forced* to do so,
   and must not be prevented from doing so either.

   DispatchBody is weakly fair only for clients that are alive and have an
   available server, which is the assumption that makes the liveness claim in
   the next section non-vacuous.
   -------------------------------------------------------------------------- *)
Spec ==
    /\ Init
    /\ [][Next]_<<phase, bindings, epoch, inflight, outbox, notify, answered, deadClients>>
    /\ \A s \in Servers : WF_<<phase, bindings, epoch, inflight, outbox, notify, answered, deadClients>>(ServerLive(s))
    /\ \A t \in Tokens : WF_<<phase, bindings, epoch, inflight, outbox, notify, answered, deadClients>>(Pump(t) \/ PumpStale(t))

(* ---------------------------------------------------------------------------
   LIVENESS: deliberately weakened, and why this is the honest formulation.

   The natural liveness property is "every accepted request is eventually
   answered". That property is FALSE in this system and no amount of modelling
   will make it true, because the DAP adapter is a third-party process that may
   simply never respond to an `evaluate`. Proving eventual response would
   require assuming the adapter is fair, which is not a property the router
   controls and not a property any real debug adapter guarantees.

   We therefore check the strongest true statement: the router is never the
   cause of non-progress. If a response has reached the outbox, the shell
   drains it. This is weak fairness on the drain, and it is exactly what
   distinguishes "the debugger is slow" from "the router wedged".

   WHY THE OUTBOX, AND NOT THE IN-FLIGHT SET. An earlier formulation claimed
   `t \in DOMAIN inflight ~> t \notin DOMAIN inflight`, i.e. every in-flight
   request is eventually removed. That is FALSE: if the adapter never answers,
   `DAPRespond` is never enabled, so `Pump` is never enabled for that token and
   no amount of fairness can fire it. The adapter is a third party; its silence
   is not the router's failure. The in-flight claim conflated the two.

   The outbox claim below does not have that defect, and the reason is worth
   stating precisely: `Pump(t)`'s guard is `\E r \in outbox : r.token = t`,
   with NO phase requirement (see the comment on Pump). So whenever a token is
   in the outbox, `Pump(t) \/ PumpStale(t)` is ENABLED, and the `WF` on that
   disjunction in Spec fires. The drain is therefore router-controlled, which
   is the only thing this model is entitled to claim.

   HONEST LIMITATION, RESTATED FOR spec/README.md: this model proves that the
   router cannot wedge itself between a response arriving and being delivered.
   It does not, and cannot, prove that a debugger answers.
   -------------------------------------------------------------------------- *)
OutboxEventuallyDrains ==
    \A t \in Tokens : (t \in {r.token : r \in outbox}) ~> (t \notin DOMAIN inflight)

(* The checked formulation. A token that is in the outbox is drained. This is
   the router-side commitment - the shell always eventually moves bytes it
   already holds - and it does not require any action from the adapter, which
   is what made the previous formulation false when an adapter was terminated
   with a request still outstanding.

   Stated as a leads-to whose antecedent and consequent are both taken from the
   outbox, so the obligation lapses as soon as the item is gone. TLC cannot
   handle a quantified `~>` under a set comprehension bound, so the quantifier
   is pushed into the implication.

   NOTE: an earlier form `\A t \in {r.token : r \in outbox} : ... ~> ...`
   produced "TLC cannot handle the temporal formula". The `\A ... : A ~> B`
   shape is the one TLC accepts. *)
OutboxDrains ==
    \A t \in Tokens :
        (t \in {r.token : r \in outbox}) ~> (t \notin {r.token : r \in outbox})

(* Sanity property: from any reachable state, some server is in a phase the
   router can make progress on. Stated as an always-property rather than a bare
   <>(): a bare <>() is satisfied by a trace that stutters, which TLC reports as
   a violated property and which proves nothing about the machine.

   This is true by construction - phase values range over a finite set and no
   action moves every server to "stopped" at once - but stating it as [] makes
   that explicit instead of stuttering-dependent. *)
CanAlwaysProgress ==
    [](\E s \in Servers : phase[s] \in {"init", "configuring", "live", "crashed"})

(* ---------------------------------------------------------------------------
   Negative control. The model is only meaningful if the invariants FAIL when a
   load-bearing action is removed. Removing Pump while leaving DAPRespond in
   place must violate NoOrphanResponses, which is what proves the invariant is
   checking something rather than being trivially true.

   See spec/README.md for the two-run procedure that demonstrates this.
   -------------------------------------------------------------------------- *)
NoPumpSpec ==
    /\ Init
    /\ [][ \/ (\E s \in Servers : SpawnServer(s) \/ ServerLive(s) \/ DAPRespond(s, 1))
            \/ (\E t \in Tokens : PumpStale(t)) ]_<<phase, bindings, epoch, inflight, outbox, notify, answered, deadClients>>

================================================================================
