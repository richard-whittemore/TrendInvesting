# Architecture

## Decision boundary

The system deliberately separates trading decisions from market and brokerage mechanics. The IBKR adapter owns live market data and brokerage (ADR 0025) and talks to Go over one transport and envelope contract. The LEAN adapter that fed backtests is retired and kept at the `turtle-final` tag (ADR 0029). A live engine refuses any adapter but the one its configuration names (ADR 0025, point 3): in dry-run, paper and live, an envelope whose source is neither that adapter nor the data job whose envelopes it forwards (`marketdata`) is refused at the boundary: it is not recorded in the durable log, and the run stops. The transport admits one connection at a time. The live target-weight strategies (momentum, Boost) decide target weights only; a strategy-independent order planner turns targets into orders, and hard limits are checked outside the strategy, in Go and again in the adapter, which stops at any order outside them (ADR 0026, point 3). Each account runs its own engine.

```text
IB Gateway (ADR 0025)
  -> thin Python adapter (the IBKR adapter)
  -> versioned, transport-neutral messages
  -> Go application
       - strategy modules
       - portfolio risk controller
       - decision and reconciliation state machine
       - durable event journal and projections
       - structured telemetry
  -> trade proposals returned to the same Python adapter
  -> the adapter submits orders to IBKR
  -> orders and fill events returned to Go
```

Go never assumes an intended order was filled. Positions, protective stops, and pyramid state change only from recorded brokerage events.

## Event contract

Every input and output uses an immutable envelope containing:

- stable event identifier;
- a required envelope shape version (`envelope_version`), distinct from the payload schema version below — it versions the envelope struct itself, and replay of a version this build does not recognise fails closed unless an explicit upcaster exists (ADR 0015);
- event type and schema version;
- event time and recording time;
- ordered processing sequence;
- correlation and causation identifiers;
- the source that emitted the event, the strategy version, and the configuration hash it was produced under;
- a payload integrity hash — the SHA-256 of the payload bytes exactly as stored, hex-encoded; and
- an immutable JSON payload.

The provenance fields are required. Together they let a reviewer reading a journal say which component, which build, and which configuration produced a decision, and the integrity hash makes a payload altered after recording detectable rather than silent. Results are retained under their configuration hash (ADR 0012), so this is what ties a journal back to a declared Baseline or Variant.

Replay rejects invalid events, sequence gaps, and payloads that do not match their integrity hash. Payload schemas and upcasting rules will be introduced explicitly as the contract evolves.

## Replay engine

`internal/replay.Engine.Run` is the seam between events in and decisions out: it applies a contiguous input stream to a `Handler`, and returns every decision envelope the handler emitted, in emission order. A handler emitting nothing for a given input is valid.

Emitted envelopes form their own contiguous output stream, independent of the input stream: the engine assigns each one's `Sequence` from a counter starting at 1, in emission order, overwriting whatever the handler set — input sequences are left exactly as the producer set them. A later journal writer interleaves the two streams by recording order; replay equivalence compares output streams. The engine also sets `CausationID` (the input envelope's `ID`) and `CorrelationID` (the input's `CorrelationID` if set, else its `ID`) on every emission, overwriting whatever the handler set — a handler cannot claim causation or correlation it did not have. Each emitted envelope is validated after stamping, so an invalid emission fails closed, naming the input sequence and the emission index. A handler remains responsible for `Source`, `StrategyVersion`, `ConfigurationHash`, `Payload`, and `PayloadHash` on what it emits.

**A handler that fails closed may emit a final event explaining why**, alongside the error rather than instead of it: `Apply` may return a non-empty emission slice together with a non-nil error on the same call. The engine journals that emission — stamping and validating it exactly like a successful one — before returning the error, so a capital-safety halt or similar terminal decision reaches the journal even though the run does not continue. `Run` returns every emission collected up to and including the failing call's own, alongside the (possibly further-wrapped, if the final emission is itself invalid) error. Without this, a handler's own explanation of why it stopped would never reach a caller of `Run` at all — the run would fail closed *silently*, at exactly the seam a reviewer most needs to see why (PR #72's review round).

## Backtest loop (retired)

This section describes the retired Turtle backtest (ADR 0029). Its fill model (`internal/fills`), the backtest command and the LEAN adapter that drove it have left the tree and are kept at the `turtle-final` tag; the text below describes them as they were, in the present tense.

A backtest has no broker, so something must decide which resting orders a bar executed. `internal/fills` does: it holds the orders in force for an instrument, learned entirely from the reducer's own emissions, and turns one completed bar into `execution.fill` events that are indistinguishable in shape from adapter-produced ones. It implements ADR 0005's fill model and ADR 0013's cost model, and it makes no strategy decision of its own — every level it fills against was computed by the reducer from completed prior bars.

`fills.RunSession` is the loop, and the single place the protocol is defined; the backtest command and the LEAN adapter both follow it rather than re-deriving it. It runs one **Session** at a time (CONTEXT.md; ADR 0021): every completed bar sharing one period end. Steps 1 and 2 run for each bar of the Session in the order given; then `market.session.closed` ends the Session, naming every bar it held, and the reducer decides the Session's Adds and then its entries, across instruments; then step 3 runs for each instrument in ascending instrument order. `fills.RunBar` is a Session of one bar. For each completed bar **B** of an instrument, in order:

1. **Open-instant pass.** Every order already resting before B whose level lay beyond B's open executed *at the open* — the first instant of the bar — so those fills reach the reducer **before** B does. A Campaign that gapped through its stop was already closed for the whole of that session, and journalling a Campaign-evaluated event for it, or adding a Unit to it later in the bar, would record something that cannot have happened.
2. **The bar, then the Session's close.** B is delivered to the reducer, which expires yesterday's proposals (ADR 0011; a fill-chained Add alone survives one more bar while its Campaign is open and that bar proposes no exit) and evaluates an open Campaign — the stop and Exit Channel levels in force, and on a breach the exit proposal — or, with no Campaign open, evaluates the Setup and signals a breakout. No Add or entry is proposed at the bar. When the Session closes, the reducer proposes every Add its bars reached, then sizes every Signal into a trade proposal in ranked order: ADR 0010's "exits before Adds before entries", across the whole universe (ADR 0021).
3. **Intrabar fixpoint.** Every order now resting is evaluated against B, repeatedly, until nothing more fills: every covered **buy** first, then, when no buy is covered, the next covered **sell**: a Unit's Exit Order resting at its own stop, worst price first, and once none is left, the Exit Orders resting at the Exit Channel, as one exit fill. Each fill is delivered as it is decided and whatever it causes — a Unit, its own Exit Order, the next rung, a cancelled Add, a closed Campaign — is folded back into the book before the next pass. This is what lets all four Units be added inside one bar, each rung measured from the fill before it.
4. Anything still unfilled keeps resting. The reducer expires an entry or an ordinary Add at B+1. A fill-chained Add (one proposed in reply to a fill) is expired at B+2 instead, or earlier, at B+1, if that bar proposes an exit. A stop fill that closes the Campaign, in part or in full, cancels any pending Add at once (ADR 0011, as amended).

The three rules that keep the model from flattering the equity curve are ADR 0005's, and all three are pessimistic by construction:

- **The coverage test is one-sided per side** — a buy executes when the bar's high reaches its level, a sell when the low does — and the executed price is `max(level, reference)` for a buy, `min(level, reference)` for a sell. A two-sided "low ≤ level ≤ high" would make a bar that gapped clean through a level never fill at all, which contradicts the ADR's own gap rule.
- **Slippage of `SlippageN × N` is applied against the trader on every fill**, and a configuration with a non-positive `SlippageN` is refused at construction.
- **Same-bar ambiguity resolves pessimistically**: buys fill before sells, so a bar covering both an entry and the stop that entry sets is entered and *then* stopped, and a bar reaching both a rung and a stop adds the Unit and *then* stops the Campaign. Sells never compete: each held Unit rests exactly one, its **Exit Order**, at the higher of its Protective Stop and any proposed Exit-Channel exit's level (ADR 0005, as amended; the level is the reducer's `strategy.exit-order.set`), so a stop and an exit never both sell the same shares and every covered Exit Order fills at its own level. A Unit at its own stop fills as a stop naming that Unit; the Units at the Exit Channel fill together as the exit, after any stop fills in the same bar, because an exit fill closes everything the Campaign still holds. Knowledge overrides pessimism: an order that gapped through its level executed at the open, which is a fact the bar states rather than an ambiguity to resolve — which is also why an order created by a fill *inside* the bar takes that fill's price, not the bar's open, as its gap reference.

Fills are stamped at the bar's own period end, inside the window the reducer polices from both sides; the order of fills within a bar is carried by the order they are delivered in, not by their timestamps, because a daily bar cannot say what time of day anything happened.

The loop numbers the composed input stream itself — bars and the fills interleaved around them — because only it knows the running order once fills are interleaved, and `replay.Engine.Run` refuses a stream with a gap. That stream is the journal: replaying it through a fresh reducer reproduces the same decisions, which is what makes it evidence rather than a summary.

A run's last input is `replay.run.completed`, stating the instant the input stream ran to. The reducer handles it by expiring every proposal still outstanding, so a proposal raised by the final bar — which no later bar can supersede under ADR 0011 — still reaches exactly one terminal event. Carrying the fact as an input envelope rather than as a method the engine calls after the last input is what keeps two invariants intact: every emission has a causing input to name in `CausationID`, and a replay of the journal's own input stream reproduces the expiries, because the event that caused them is in that stream.

## Journal

`cmd/engine` composes the strategy, the socket and `internal/journal`, and contains no rules. The journal it writes is a header line — the run's configuration hash and strategy version, both derived from the configuration it ran (ADR 0016), the span of input event times covered, the chain algorithm and the format version — followed by one record per line: each input, then the decisions that input caused, each record stating which of the two it is (`kind`) and carrying a hash chained over the previous record's hash, that kind, and the canonical bytes of its own envelope (ADR 0017). Decisions are stamped by `replay.Stamp`, the same function `Engine.Run` uses, so a replay of the journal's inputs reproduces the recorded decisions byte for byte.

The chain lives in the record and never on the envelope: a chain field on an envelope would make the same decision hash differently depending on its position in a journal, and byte-identical replay would become unsatisfiable. The `kind` is inside the chain because replay equivalence reads it to decide what to feed in and what to compare against, so a record relabelled from decision to input would otherwise change that check's meaning undetectably. `journal.Verify` recomputes it and reports the first broken link by sequence. That is tamper-evidence, not tamper-proofing, and it is a different question from replay equivalence — see ADR 0017.

Every `cmd/engine` run also streams a **durable log** beside the journal, to the file `-log` names, which every mode requires (ADR 0027). For each input it writes the input, the decisions that input caused and a commit line, all in one write followed by one fsync, before any of those decisions is returned to the adapter. That ordering is journal-before-send (ADR 0026 §3). The log's records are chained with ADR 0017's formula, seeded from a header that names the run and states no span. `-resume` rebuilds a restarted process from a previous log. It replays the logged inputs through a fresh reducer, requires every regenerated record to match the log byte for byte, and writes them into a new log. A torn tail left by a crash mid-write is excluded and the adapter sends that input again. Any other damage is refused. The old log is never modified.

## Local transport

Envelopes cross the Python-to-Go boundary over a Unix-domain socket carrying newline-delimited JSON, one request and one reply at a time per connection. Local gRPC was measured against it and rejected: at the universe size this system runs it was no faster, worse at p99, and cost 37 modules of transitive dependency. ADR 0014 records the measurements and the constraints the choice imposes — notably that a socket on a macOS bind mount cannot be reached from inside the container, that a reply must be checked against the input it answers, and that a connection whose exchange did not complete must be abandoned rather than reused.

The socket is `0600` inside a `0700` directory owned by the engine effective UID (ADR 0014, access amendment). The adapter shares that dedicated numeric UID and kernel identity mapping. The private directory protects the bind-to-chmod interval; deployment must keep its ancestors stable and exclude unrelated workloads from that identity. This boundary does not elect or fence the single active executor.

The Go side of the boundary is the `transport` package. It lives outside `internal/` because the domain must not import networking, and `depguard`'s `domain-purity` rule enforces that.

## Safety invariants

- If the Go decision engine is unavailable, the adapter submits no new orders.
- Duplicate decision and order identifiers must be idempotent.
- Startup requires reconciliation against brokerage holdings and open orders.
- Material reconciliation differences force safe mode.
- Only one active executor may submit orders.
- Consequential transitions are durably recorded before derived projections are trusted.
- Live use remains prohibited until paper-trading and limited-live gates pass.

## Deferred decisions

The following are intentionally not selected in the initial scaffold:

- a database: the hash-chained durable log is the record and every projection is rebuilt from it (ADR 0027); a database would be adopted only for a measured need;
- observability vendor;
- cloud provider and deployment topology; and
- Kubernetes or service decomposition.

Brokerage is no longer deferred: Interactive Brokers, through our own
adapter (ADR 0025).

These decisions require evidence from the corresponding GitHub issues (see #4 and `docs/agents/issue-tracker.md`).
