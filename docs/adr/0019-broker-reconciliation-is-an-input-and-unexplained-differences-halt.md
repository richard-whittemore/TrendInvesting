# ADR 0019: Broker reconciliation is an input, and unexplained differences halt

- Status: Proposed (amended 2026-09-24: graduated response, alerting, recovery; amended 2026-10-15: one Halted exception for target-weight accounts; amended 2026-10-16: the same sale for a Degraded account's named instrument; amended 2026-10-17: eleven readings of the sale back to 98% (#352); amended 2026-10-21: the engine checks every close snapshot's holdings against its fills (#490); amended 2026-10-21, accepted by the owner 2026-10-22: a journalled deposit or withdrawal explains the cash difference; refined 2026-10-22 by the owner, with ADR 0026's amendment of that date: a sale back to 98% retired as never sent is no attempt, reading 4, and an ended run's never-sent sale is settled for the fresh run's approval; amended 2026-10-27 by the owner ("Flex"): the morning reading stands for the close with the Flex executions proof; noted 2026-10-28: IBKR's Eastern label does not follow daylight saving time, so IB Gateway's clock is checked against the adapter's instead; amended 2026-11-21 by ADR 0029: Turtle clauses moot; amended 2026-12-12 by the owner: the Flex reader records dividends and withholding tax in a dividends file of their own, behind a switch; note 2026-12-25: no incident sale beside any listed sell; note 2026-12-25: a fresh run's approval reads every reconciliation group whole; note 2026-12-26 by the owner: a fill's own commission covers the restart chain's fills; amended 2026-12-31: signed Flex dividend postings, still refused)
- Date: 2026-09-17

## In plain English

*A summary for reading the rest of this ADR against. Where the two differ, the detailed text below governs.*

**What this is about.** The system keeps its own record of what it holds: shares, cash and resting orders. The broker keeps the real one. They can drift apart: a fill report goes missing, a dividend posts, someone trades by hand, or the broker cancels an order. This ADR decides how the system notices, and what it does.

**How it checks.** It regularly compares its records with the broker's: at startup, before each trading day, after every fill, before every order, and on a timer in between. A difference is fine **only if the system already has a recorded reason for it**, such as a logged dividend or a logged fill. It never copies the broker's numbers to make a difference go away, because then it would be trading positions it can't explain. Every difference counts, down to one share or one cent.

**What it does when something doesn't add up.** There are three states:

| State | When | What the system still does | What it stops doing |
|---|---|---|---|
| **Normal** | Everything matches or is explained | Everything | Nothing |
| **Degraded** | A difference it can't explain, but it can say *which* cash or *which* stocks are affected | Keeps protecting every position: raises stops and takes exits on unaffected stocks, and **re-places a missing stop** on an affected stock at its last known level (once only) | Opens **no** new positions and adds to none. Leaves the affected stocks' orders alone, apart from that one stop repair |
| **Halted** | It can't trust the broker's data at all, or can't tell what's affected | Nothing. Stops already resting at the broker keep working on their own | Changes no orders |

The guiding rule: **a problem is a reason to stop taking on new risk, not a reason to stop protecting what you already hold.**

**Safety rules that always apply.**
- Every held Unit always has exactly **one** good-till-cancelled stop order at the broker. An exit **moves** that stop rather than placing a second sell order, so the system can never sell more than it owns and end up short.
- If the broker shows more sell orders than shares held, for example because of an unknown order, the alert says **CONTAINMENT REQUIRED** and you fix that first.
- If the broker holds a position the system knows nothing about, for example after a manual trade, the alert marks it **UNPROTECTED**. The system won't invent a stop for it. That's your call.

**How you find out.** Any move out of Normal alerts you **immediately** on at least two channels (your choice: SMS plus push, pager-style), and **keeps repeating until you acknowledge it**. Separately, an outside service watches for the system's regular heartbeat, so if the system crashes and can't alert you itself, you still get paged. Each alert tells you what happened, which positions are affected, whether each has a stop, and what the system is and isn't still doing.

**How it gets back to Normal.** Never on its own, even if the numbers later match, and not after a restart either. You follow the runbook (`docs/runbooks/reconciliation.md`): acknowledge the alert, find the cause in the broker's records, record the missing event (the fill, trade, dividend and so on), decide what to do with any affected order, then approve a restart. The restart must pass a fresh check before trading resumes.

**Before any of this is live.** This ADR records the design; its implementation is partial. *(Note, 2026-10-18: much of it is now built for the target-weight accounts: the states, the sale back to 98%, the morning reconciliation's engine side and the alerts. What is built and what is not is listed in `docs/manual/README.md`, "Built today and not built yet". The text below is the decision as recorded.)* It also needs journal durability (#151), the alert and heartbeat services set up and priced, and timing limits you choose and we prove out in paper trading.

## Context

Every sizing, risk and exit decision depends on believed holdings. Correct arithmetic over a position the broker has already liquidated is still wrong. [Issue #114](https://github.com/richard-whittemore/TrendInvesting/issues/114) identifies missed, late or malformed fill reports, incorrect partial-fill accounting, corporate actions, broker liquidations, manual trades, cash transfers, cancelled or expired orders, fees, interest and dividends as causes of divergence. Checking our holdings alone also misses a position present only at the broker.

ADR 0005 fixes the simulated fill model; the fill-driven position invariant is stated explicitly in `CONTEXT.md`'s Campaign definition and `internal/strategy/campaign.go`. The simulator is the only position-changing authority in a backtest. In live trading that exclusivity is an assumption. `docs/architecture.md` already requires startup reconciliation of holdings and open orders and safe mode for material disagreement, but does not define materiality.

The current reducer holds positions as open Campaign Units with integer quantities, aggregated by `filledQuantity`; proposals are not holdings. Its `availableCash` is a float-valued **previous-close sizing snapshot**, supplied by `account.snapshot`, not a running cash ledger. `account.cash-movement` currently represents deposits and withdrawals and scales the Notional Account; it does not cover dividends, interest or fees. ADR 0010 forbids spending same-day exit proceeds. A broker balance cannot simply replace this sizing basis.

The existing halt from #12 emits `strategy.engine.state` with `state = halted` alongside an error. `replay.Engine.Run` retains the emission and stops. There is no existing resumable halt state machine. ADR 0017 distinguishes recorded inputs from reducer decisions and requires replay to reproduce the latter from the former. ADR 0012 requires provenance and retention of failed results. These constraints make reconciliation a safety rule and evidence contract, not a balance import.

## Decision

### Explain changes by causing events; never adopt a balance

Compare complete positions, cash and open orders for the same account, accounting basis and effective cutoff. A successful comparison is classified as `matched` if nothing changed since the verified anchor, or `explained` if already-journalled events account for the changes exactly. Any unexplained residual is `unexplained`; incomplete, stale, inconsistent or unavailable evidence is `unverifiable`. Both latter classifications halt the whole engine. Success advances reconciliation evidence, never overwrites Campaigns, fills, cash or orders from the snapshot.

> **Amended 2026-09-24** (see *Amendment: a graduated response* below): an `unexplained` result whose scope the evidence bounds enters **Degraded**, not a halt. Only `unverifiable` evidence, or a discrepancy that cannot be bounded, enters **Halted**.

**Explained means all of the following hold:**

1. The starting anchor is a previously verified reconciliation, or an explicitly approved and journalled opening account baseline. The observation being checked cannot serve as its own anchor. An existing holding cannot be seeded as a Campaign merely by approving a balance: its causing history and required Campaign state must be reconstructed, or trading remains blocked.
2. Every change from that anchor to the cutoff is enumerated by a typed, validated event recorded **before this reconciliation input**. Each has a stable source transaction identity, account and instrument or currency, effective time, exact economic effect, and a supported deterministic transition. The journal retains the underlying evidence, not just a broker URL. A description such as “probably dividend,” an announcement of a future corporate action, or a balancing adjustment derived from the residual is not an explanation.
3. Events are uniquely matched to broker activities through the cutoff, with complete activity coverage and no gaps, duplicate use, conflicting identities or unexplained broker activities. Matching uses identity and effect, not just equal net totals: a missing debit and credit that cancel do not explain one another. Corrections and reversals are explicit linked events, never edits to history.
4. Applying those transitions exactly once to the anchor produces the expected positions, cash and orders. The recorded believed state agrees with the reducer's own state at the declared processed-input boundary, and with this projection at the cutoff. A reference to a fill already applied cannot be added again to erase a difference. A valid event still awaiting application must be applied through its ordinary handler before reconciliation can succeed; the comparison is not a second mutation path.
5. The expected projection equals the broker observation component by component. Every differing quantity, monetary component and order attribute has its own bridge and a zero residual. A cash surplus cannot excuse a missing position or protective order.

Thus an overnight dividend with its exact posted amount, identity and effective time recorded and applied through a supported cash-event rule can reconcile without a halt, whatever its size. A journalled and applied delisting transition can likewise explain an old holding becoming zero; merely knowing a delisting was announced cannot. A genuinely missing or malformed fill report cannot be excused by the broker's new quantity. Recover and validate the actual report, preserving the original failure, before a later reconciliation can succeed.

This does **not** authorise inventing fills for splits, spin-offs, mergers or delistings. Position-changing non-fill events require separately approved corporate-action semantics (#38, #113), including Campaign quantities, frozen values and stops. Until that contract exists and its event has been applied, such a change is unverifiable and halts. The fill-driven invariant is not silently broadened here. Manual trades and broker liquidations likewise require supported execution history; an unexplained position never becomes a new Campaign by adoption.

> **Supplied for one case by [ADR 0023](0023-a-split-carries-its-cash-in-lieu-as-a-corporate-action.md) (2026-09-25, Proposed):** a split's cash in lieu is a journalled `market.corporate-action` of kind `split`. It reduces the most recent Units by one raw share each, at most one per Unit held, and credits its cash through the next snapshot. Every other position-changing corporate action still halts.
>
> **Supplied for two more cases by [ADR 0024](0024-symbol-changes-carry-instrument-state-and-dividends-are-cash.md) (2026-09-25, Proposed):** a dividend's exact posted cash is a journalled `market.corporate-action` of kind `dividend`, crediting the account through the next snapshot exactly like a split's cash in lieu — the case this ADR's own Context already names ("an overnight dividend with its exact posted amount... can reconcile without a halt"), now given an actual event. A symbol change is a journalled `market.corporate-action` of kind `symbol-change`: it changes no position, cash or order, only which instrument id the reducer's own state is filed under, so it is not itself a case this section's position/cash/order comparison bears on — but the "stable instrument identity" and "a symbol rename must not merge unrelated instruments" language earlier in this ADR is exactly the invariant ADR 0024's own guard enforces. Every other position-changing corporate action still halts.

Compare the **union of both position sets**, including instruments outside the trading universe and instruments in the bridge. An absent row means zero only when that side explicitly declares a complete snapshot. Aggregate broker lots by stable instrument identity and preserve the contributing rows; a symbol rename must not merge unrelated instruments. A broker-only position, an unexpected short or a fractional holding outside the whole-share contract halts rather than being omitted, netted away or rounded.

> **Amended 2026-09-24** (see *Amendment: a graduated response* below): an `unexplained` result whose scope the evidence bounds enters **Degraded**, not a halt. Only `unverifiable` evidence, or a discrepancy that cannot be bounded, enters **Halted**.

Apply the same two-set rule to open orders. Compare stable order identity, instrument, side, type, original/filled/remaining quantity, limit and stop prices, time-in-force and lifecycle state. Expected broker orders come from journalled acknowledgements and lifecycle events, not unsubmitted proposals. An unknown order, a missing protective order, or an unexplained cancellation or expiry halts even if positions and cash match. An acknowledged, journalled lifecycle transition can explain the change. Client construction, executor election, order fencing and venue-specific mechanics remain out of scope.

> **Amended 2026-09-24** (see *Amendment: a graduated response* below): an `unexplained` result whose scope the evidence bounds enters **Degraded**, not a halt. Only `unverifiable` evidence, or a discrepancy that cannot be bounded, enters **Halted**.

### Quantities and unexplained cash residuals both have zero tolerance

For each instrument, expected signed integer quantity must equal actual quantity exactly. One share is a real disagreement. For cash, use the verified anchor plus **all enumerated cash effects** through the cutoff: execution debits and credits, fees, posted interest, dividends, deposits, withdrawals and supported corporate-action proceeds. Compare like balance components in the same currency and on the same trade-date or settlement basis. Buying power, equity, settled cash and accrued but unposted income are not interchangeable balances.

Use exact decimal monetary values with declared currency and scale for the reconciliation contract, including the source values and any documented booking-rounding rule. Binary floating-point epsilon is not a monetary tolerance. Any rounding movement must be derivable from the identified transaction and the declared rule; it cannot be an arbitrary residual labelled rounding. Unsupported precision, basis or currency makes the observation unverifiable. No unexplained residual, positive or negative, is small enough to ignore.

This requires a cash projection independent of the broker snapshot being tested. The reducer's current `availableCash` cannot supply it. The projection's event coverage and the conversion to the existing sizing representation must be specified before implementation; dividends must not masquerade as deposits and change Notional Account semantics. ADR 0004's cash treatment of dividends and ADR 0010's cash timing remain authoritative.

Reconcile the previous-close balance at that close's cutoff before releasing the day's first strategy decision, and reconcile the current account separately. Journalled overnight movements bridge the two; they do not become previous-close cash. An intraday match never increases the day's sizing allowance. If a withdrawal or other reduction leaves less usable cash than the frozen basis assumes, block affected trading pending a separately approved availability rule; reconciliation success alone does not authorise spending unavailable cash. A correction to an earlier close is appended with its effective time and provenance, never backdated into an old journal or used to rewrite prior decisions.

### Reconcile at decision boundaries and while exposure can change

Require a successful reconciliation at startup and reconnect, before the first strategy decision of each trading day, after every accepted fill, and immediately before each order submission. Also reconcile on a fixed schedule while the account can change, including when no new bars or orders arrive. This catches an externally cancelled resting stop or manual transaction that would otherwise wait until the next decision. Any intervening fill, cash movement, corporate action or order lifecycle event invalidates a previous pre-submission check.

The after-fill check follows state application but precedes any further sizing, risk or exit decision, including the next Add proposal that today's fill handler can emit. Bookkeeping emissions describing the accepted fill retain that fill as their cause. Missing a required check blocks progress. Snapshot collection, input recording, validation and the resulting halt or success must be ordered before dependent decisions; no proposal is emitted while a discrepancy is unresolved. Exact placement in a future live processing loop is implementation work, not permission to retain the current immediate fill-to-Add behavior without this gate.

Positions, cash, orders and activity coverage must describe a coherent cutoff. Record component timestamps and source watermarks or equivalent consistency evidence; an HTTP success or similar receipt is insufficient. A fill racing a snapshot cannot be called explained simply because delivery is eventually consistent. A bounded collection attempt may obtain a coherent view while decisions are blocked; if it cannot, record `unverifiable` and halt. A stale matching snapshot is not success.

The fixed interval, maximum snapshot age and collection deadline are required, versioned operational configuration with no permissive defaults. Their numerical values remain open: the owner must set a maximum acceptable detection delay, then validate it against measured publication lag, consistency guarantees and API capacity of the selected integration. Until those bounds are chosen and demonstrated, this design does not clear the live gate. These are declared safety choices, not performance-fitted strategy parameters (ADR 0012).

### Reconciliation evidence is an input; its consequence is a decision

Introduce a versioned `account.reconciliation` input envelope under ADR 0015 and record it with `kind = input` under ADR 0017. **Reconciliation is an input, not a decision:** the broker observation cannot be recomputed during replay because the historical broker is no longer there. The payload must therefore retain the full comparison evidence, not an instruction to fetch it or a bare pass/fail flag.

The input contract contains:

- Account identity and scope, reconciliation ID, trigger, trading session, requested cutoff, observation and receipt times, component watermarks, completeness and freshness evidence, and collection failures with explicit missing components. An unavailable balance is not zero.
- Prior verified anchor ID/hash, processed-input boundary, configuration and policy versions, currency/balance basis and exact decimal conventions. The normal envelope retains producer, strategy version, configuration hash, sequence and causation/correlation provenance.
- Full believed, projected and observed position sets and cash components, including zero/absent distinctions; full believed and observed open-order sets and the attributes compared. Include source rows needed to verify normalisation, rather than retaining only a digest of an unavailable response.
- The ordered explanation list, with causing event IDs and hashes, source transaction identities, effective times, matched activity records, per-component effects and their application boundaries. Include each pre-bridge difference and post-bridge residual, including unchanged components so completeness can be checked. Referenced evidence must be retained with the journal or its hash-linked evidence bundle, under the same never-overwrite rule.
- The collector's recorded classification (`matched`, `explained`, `unexplained`, `unverifiable`) and structured reasons naming affected instruments, orders or cash components. This classification is a claim to validate, not authority to replace state or bypass a halt.

The domain recomputes the classification from this recorded evidence and its reconstructed state, without broker calls or wall-clock reads. A false claimed success fails closed. It emits a reconciliation-result decision with the validated classification, reasons, evidence reference and action (`continue` or `halt`). An unexplained or unverifiable result additionally reuses `strategy.engine.state` and `EngineStatePayload`, extending its closed reason set for reconciliation divergence or unverifiable evidence; `Detail` identifies the disagreement and `CausationID` points to the input. Return the halt alongside the error, following the existing engine contract. Both decisions are journalled before the run terminates; the input never claims an action was performed before the reducer performed it.

> **Amended 2026-09-24** (see *Amendment: a graduated response* below): an `unexplained` result whose scope the evidence bounds enters **Degraded**, not a halt. Only `unverifiable` evidence, or a discrepancy that cannot be bounded, enters **Halted**.

Replay feeds these same inputs and earlier causing events, reproduces the comparison/result and halt byte for byte, and stops at the same boundary. Stable ordering by instrument, currency/component and order identity, explicit event identities and recorded times make that possible. Unknown schemas fail closed. No snapshot lookup, “latest” policy or current broker status participates in replay.

A halt is terminal for that run, as the existing engine contract provides. No automatic resume follows a later matching snapshot, and callers must not continue using the halted reducer. Human resolution records the recovered or corrected causing events, the disposition of affected orders and approval to restart; a linked recovery run reconstructs state and passes fresh reconciliation before any trading decision. The old failed run remains intact. Durable retention of the input and terminal decisions before further live action is required; the existing end-of-run journal writer alone does not establish live crash durability (ADRs 0017 and 0018).

> **Amended 2026-09-24** (see *Amendment: a graduated response* below): an `unexplained` result whose scope the evidence bounds enters **Degraded**, not a halt. Only `unverifiable` evidence, or a discrepancy that cannot be bounded, enters **Halted**.

### Alternatives rejected

- **Adopt broker balances, even with an adjustment log.** This manufactures state without supported causing events, cannot reconstruct Campaign entry state or stops, and weakens replay into reproducing an unexplained overwrite. The broker establishes what it reports holding, not the history needed to trade it safely.
- **Halt on every change from the last snapshot.** This treats a fully recorded dividend or fill as a failure and makes routine operation unusable. Exact causal reconciliation admits these changes without tolerating unknown ones.
- **Absolute cash floor, equity percentage, or floating-point epsilon.** Each conceals a missing fill or debit below its threshold, including at small account sizes. Enumerated movements remove the reason for a magnitude allowance.
- **Equal net balances or checking only our holdings.** Offsetting missing activities can leave net cash unchanged; an unknown broker position or order can sit outside our list. Complete activity matching and comparison of both sets address different gaps and both are required.
- **Daily-only, after-fill-only, pre-order-only, or periodic-only checks.** Each leaves an avoidable gap: external changes between days, missed fills that never trigger a callback, resting orders while no new orders are submitted, or decisions between timer ticks. The combined schedule costs more calls but bounds these gaps.
- **Journal only the result as a decision, or trust a collector's pass flag.** Neither preserves independently checkable historical inputs. Replay must validate the evidence and reproduce the action, not consult today's broker or accept an assertion of safety.

## Consequences

- Routine supported, journalled cash movements reconcile without halting; unsupported or delayed activity reports can halt an otherwise healthy account. Availability is deliberately subordinate to knowing what is held. Halting cannot stop already-resting broker orders from filling and is not a liquidation or cancellation policy.
- More API calls, larger evidence records and decision latency are accepted. Coherent snapshots still leave an observation-to-action window; reconciliation does not solve order fencing or exclusive execution.
- Implementation requires an independently seeded cash ledger, exact monetary normalisation, complete activity and order-lifecycle contracts, and ordering that gates fill-triggered decisions. Corporate-action semantics (#38/#113), external cash movements (#105/#106) and integration evidence (#29/#30/#81) must settle the identified dependencies. No undocumented adjustment is a fallback for missing support.
- The owner must approve the opening-baseline/recovery procedure and timing bounds. Broker accounting documentation and recorded integration fixtures must establish balance basis, precision, effective-time handling, complete activity coverage and coherent cutoffs. A separate rule must settle intraday cash reductions against ADR 0010. These are explicit prerequisites to live readiness, not guesses embedded in this ADR.
- The implementation ticket must first test one-share discrepancies in both directions, broker-only holdings/orders, supported journalled delisting and dividend bridges, a residual of one smallest supported monetary unit in either direction, offsetting missing cash activities, duplicate or unapplied explanations, stale/incomplete snapshots, cancelled protective orders, and no proposal after an unresolved discrepancy. Recorded success and failure runs must replay byte-identically, including terminal decisions. This design-only ADR adds no implementation or tests.
- Reconciliation policy, opening evidence, successful checks, halts and recovery links are retained under the run's provenance (ADRs 0012, 0017 and 0018). Failure is evidence, never a record to replace with a later successful check.

## Amendment (2026-09-24): a graduated response, alerting, and a recovery procedure

Approved by the owner on 2026-09-24.

### Why

As written above, an `unexplained` or `unverifiable` result halts the whole engine, and a halt stops everything. That treats every discrepancy alike. A cash difference of a few dollars would stop the management of every open position, and a share-count mismatch in one instrument would stop the management of every other. Worse, it stops **risk-reducing** actions: raising a Protective Stop, or taking an Exit-Channel exit. So a halt during a fast market becomes a risk of its own. The owner's concern was exactly this: that stopping the system could itself cause harm, because it would no longer be acting on open positions.

The principle this amendment adopts: **a discrepancy is a reason to stop adding risk, not a reason to stop managing risk already held.**

### Engine states

This supersedes every earlier clause that halts on an `unexplained` result, and each carries a pointer to this section:
- "Both latter classifications halt the whole engine" (*Explain changes by causing events*);
- the halts for a broker-only position and for a missing Protective Stop (the two-set comparisons of positions and of orders);
- the `continue`/`halt` action set of the reconciliation-result decision, which becomes **`continue`, `degrade` or `halt`**;
- the first sentence of the paragraph beginning "A halt is terminal for that run".

Only `unverifiable` evidence, or a discrepancy the evidence cannot bound, still halts.

| State | Entered when | New entries and Adds | Instruments the discrepancy does not name | Instruments it names |
|---|---|---|---|---|
| **Normal** | stays Normal while every check is `matched` or `explained`; returns only through recovery (below) | allowed | managed normally | — |
| **Degraded** | `unexplained`, with a scope the evidence bounds: named cash components and/or named instruments or orders | **blocked everywhere** | **risk-reducing management continues** (below) | **frozen**, except restoring a missing Protective Stop (below) |
| **Halted** | `unverifiable`, or `unexplained` with a scope the evidence cannot bound | blocked | no order changes | no order changes |

**Risk-reducing management** means only actions that cannot increase exposure: raising a Protective Stop under the Stop Ladder, an Exit-Channel exit, and a Delisting Exit where supported. Nothing that opens or adds to a position is allowed while not Normal.

**Exits never add sell quantity.** A resting good-till-cancelled Protective Stop and a separately submitted exit order could both fill, and together sell more than is held. So an exit is never a separate order. Protective Stops are per Unit: each Unit has its own level (the Stop Ladder raises earlier Units' stops separately), and a partial stop-out is a real outcome. So each Unit holds **one** good-till-cancelled sell-stop for **that Unit's quantity**, and the total working sell quantity always equals the holding.
- **Taking an Exit-Channel exit** means **amending** each Unit's stop to the Exit Channel level wherever that level is higher, never submitting a second order.
- **Raising a stop** likewise amends that Unit's order.
- **An amendment the broker has not acknowledged** leaves the previous level in force, so every Unit keeps exactly one stop throughout.

This is the order model #29 must implement in every state, not only while Degraded.

**Frozen** means the system changes no order for that instrument. Its Protective Stop keeps working at the broker, because under the order-lifetime decision recorded on #29 it is good-till-cancelled. There is one exception. If the discrepancy **is** a missing or cancelled Protective Stop **on a position the journal holds a Protective Stop for**, the system **restores** it at that last journalled level. Restoring protection reduces risk; leaving a position unprotected while waiting for a human does not.

- **Restoration is single-owner, idempotent and attempted once.** The restored order's client identifier derives deterministically from the missing stop's own journalled identifier, so a retry can't place a second stop. And the system attempts restoration **once per incident**. A restoration that fails, is rejected, or is cancelled by a person is never retried automatically, so a stop placed by hand can't be duplicated by a later attempt. Only recovery re-enables it. The alert reports the outcome: restored, with the order identifier, or failed. A person places a stop by hand only when the alert says restoration failed or was not attempted, never alongside an attempt in progress.
- **No journalled stop, no automatic restoration.** A broker-held position the journal has no Campaign for, such as a manual trade, has no level the system could restore. Its alert marks it **UNPROTECTED** with no system-held level, and the runbook directs the decision to a person. The system never invents a level.

**Exits and restored stops are sized from the broker-reported quantity of the most recent reconciliation,** never from the believed quantity, and never from the reconciliation that *entered* the state, since a later stop fill may have reduced the holding since then. ADR 0019 already requires a reconciliation immediately before each order submission and after every accepted fill. The order is sized from that one, and those checks don't themselves leave Degraded. When the discrepancy *is* the quantity, the current broker figure is the only one that can't sell shares not held and so accidentally open a short.

**Working sell quantity never exceeds the holding.** Every reconciliation also compares, per instrument, the total quantity of working and pending sell orders at the broker (ours and any unknown ones) against the broker-held quantity. If it exceeds the holding, for example an unknown sell order alongside our stop, both could fill and open a short. The alert marks it **CONTAINMENT REQUIRED**, and the runbook's first step is to bring it back to exactly one stop covering the holding, before any recovery. The system doesn't cancel an order it doesn't recognise; containment is a person's decision, made immediately rather than at recovery.

**An affected order freezes its instrument.** A discrepancy that names an order, such as an unknown order or a cancelled stop, freezes that order's instrument as if the instrument were named, so no management runs against an instrument whose order state is unresolved.

**A cash-only discrepancy names no instrument.** It blocks entries and Adds, because sizing depends on cash, and leaves every position under normal management.

**Degraded and Halted are decisions, not side effects.** The reducer derives the state and its scope from the recorded reconciliation input, and emits them through `strategy.engine.state`. It does this without broker calls or wall-clock reads, so replay reproduces the state, its scope and every order change made under it, byte for byte.

**The schema change (ADR 0015).** `EngineStatePayload` moves to schema version 2, which adds the state `degraded` and fields naming the affected instruments, orders and cash components. Version-1 records stay valid under the version-1 rules: `halted`, with no scope, meaning the whole engine. A version-2 `degraded` record with no scope is invalid. Scope is never inferred from absence.

**Leaving Degraded or Halted is never automatic.** A later matching reconciliation doesn't restore Normal on its own; only the recovery procedure below does, with the owner's approval. This keeps the original rule that the system never quietly resumes after something it couldn't explain.

**The state survives a restart.** A crash or restart while Degraded or Halted resumes in that same state and scope, read back from the run's durable record, and a passing startup reconciliation doesn't return it to Normal. This requires the state to be durably recorded when it's entered, not only in an end-of-run journal. #151 (engine journal durability) is therefore a prerequisite of this amendment going live.

### Alerting

An alert is the only way a person learns the system has stopped adding risk, so it is a safety requirement, not a convenience.

- **Every transition out of Normal alerts immediately**, as does every transition between Degraded and Halted. While the state persists, the alert repeats at a fixed interval until the owner acknowledges it. Acknowledgement is recorded.
- **At least two independent channels**, chosen by the owner. A failed delivery is itself recorded and retried on the other channel.
- **A heartbeat, checked from outside the system.** A crashed or wedged system cannot send its own alert, so the system emits a regular heartbeat and an external monitor alerts when it stops. This dead-man's switch is what catches the failure the system cannot report itself.
- **Every alert states:** the state and when it began; what triggered it (reconciliation ID, classification and reasons); the affected instruments, orders and cash components; for each affected position, **each Unit's** journalled stop level and quantity and whether the system restored that Unit's stop (with the order identifier), failed to, or has none to restore (**UNPROTECTED**); what the system is **still doing**; what it has **stopped doing**; and a link to the recovery procedure.
- **The alert interval, the heartbeat interval and the heartbeat timeout** are operational configuration, set with the timing bounds this ADR already leaves to the owner, and validated in paper trading.

### Recovery

`docs/runbooks/reconciliation.md` is the procedure, with one path per discrepancy class. In outline, recovery always:

1. **acknowledges** the alert;
2. **identifies the cause** from the broker's own activity records, not from our state;
3. **records the missing causing event(s)** through a supported input: a recovered fill report, a manual trade, a corporate action, or a cash movement. It never adopts a balance and never edits history;
4. **decides the disposition** of any affected order, and records it;
5. **approves a restart:** a linked recovery run rebuilds state from the journal plus the recorded events, and must pass a fresh reconciliation before returning to Normal.

The failed run stays intact as evidence, as above.

### Consequences of this amendment

- `docs/architecture.md`'s "safe mode" means **Degraded or Halted** as defined here.
- Positions stay protected in every state: each has a good-till-cancelled stop at the broker, and a missing one is restored while Degraded.
- More behaviour to build and test than a single halt. The implementation ticket must add tests for:
  - a cash-only discrepancy leaving positions managed;
  - an instrument-scoped discrepancy freezing only that instrument;
  - a restored Protective Stop sized from the broker quantity;
  - an exit never exceeding the broker-reported holding;
  - no entry or Add while Degraded;
  - no automatic return to Normal;
  - byte-identical replay of every state transition and every order change made while Degraded.
- Alerting and the heartbeat monitor are live-readiness prerequisites, alongside the timing bounds. The alert channels are the owner's choice.

## Amendment (2026-10-15): one risk-reducing sale while Halted, for target-weight accounts

The owner decided (decision D6, `docs/live-trading/plan.md`) that a Halted
margin account running a target-weight strategy may still sell back to its
unlevered weight by itself. Without it, a Halted account at 147% exposure
would keep its borrowed exposure until a person acted. This is the one
exception to "no order changes" in the Halted row above. It does not apply
to the Turtle reducer, and changes nothing else in this ADR.

- **When:** the strategy's own exit fires, or the margin alarm is urgent
  (`docs/live-trading/plan.md`, section 5), while the account is Halted.
- **What:** one sell-only order per instrument, bringing exposure toward
  98% of net liquidation and never below it.
- **Sized from the broker, net of every working sell.** The quantity is
  the smallest of: what reaches 98% of IBKR's reported net liquidation
  value; and IBKR's reported holding minus the total
  quantity of every working and pending sell order IBKR reports for the
  instrument, ours and unknown ones. *(Refined by the 2026-10-17 amendment,
  reading 1: a third bound, holding − every working or pending sell − keep,
  is added; the quantity is the smallest of the three bounds, never below
  zero, and never more than the holding. The sale is sized from the latest
  broker snapshot only (latest by journal sequence, as reading 1 defines
  it). Where that snapshot's net liquidation or mark is not
  strictly positive, or it is stale (older than `MaxSnapshotAge`, or
  stamped later than the triggering event), the sale is
  withheld without consuming the attempt and re-evaluated later: reading 1.
  Where it cannot be read, the broker's values cannot be read and the
  attempt is consumed: reading 4.)*
  This keeps the invariant above
  ("working sell quantity never exceeds the holding"), so no combination of
  fills can open a short.
- **One price basis.** The 98% target is computed from a single IBKR
  account snapshot: its net liquidation value and its current mark for the
  instrument, taken together, never mixed with the previous close. The
  shares to keep are 98% of that net liquidation value divided by that
  mark, rounded up, so the sale itself never targets less than 98%. For
  example, with 147 shares, $4,700 borrowed and a mark of $90, net
  liquidation is $8,530; keeping 93 shares ($8,370, 98.1%) means selling
  54.
- **Price moves during the sale** shift the result a little either side of
  98%, because the order executes after the snapshot. That is accepted:
  the sale is not resized or repeated, and the account stays Halted for a
  person to review, with the resulting exposure in the fill alert.
- **No order when it cannot be checked:** if IBKR's holding, net
  liquidation value or open orders cannot be read, or any working sell is
  one the journal does not recognise (CONTAINMENT REQUIRED), no order is
  sent, and the alert asks the owner to act by hand.
- **Attempted once per incident**, with a client identifier derived from
  the incident, like a restored stop. A failed or cancelled attempt is not
  retried automatically.
- **Alerts** when the account enters Halted, when the sale is sent, and
  when it fills or fails. It is journalled like any other order, and the
  account stays Halted until recovery.
- **Tests** before use: the sale sized net of a working sell; no order with
  an unknown working sell; no order without readable broker values; one
  attempt only; byte-identical replay.

## Amendment (2026-10-16): the same sale for a Degraded account's named instrument

The owner decided that the one sale back to 98% in the 2026-10-15 amendment
also applies to a Degraded margin account running a target-weight strategy
when the instrument to sell is the one the discrepancy names. Without it,
a joint account boosted on SPY, Degraded over its SPY quantity, would keep
its borrowed exposure until a person acted, while a Halted account would
not. The owner's reasoning: the system should not keep risk it does not
need to.

- **When:** the strategy's own exit fires, or the margin alarm is urgent
  (`docs/live-trading/plan.md`, section 5), while the account is Degraded
  and the instrument to sell is one its discrepancy names.
- **What, sizing, price basis, checks, attempts, alerts and tests:**
  exactly as the 2026-10-15 amendment states. Its sizing reads IBKR's own
  holding, net liquidation value and open orders, never the journal's
  quantity, so the discrepancy does not enter it.
- **Nothing else changes.** Every other order on the named instrument stays
  frozen, and the account stays Degraded until recovery. It does not apply
  to the Turtle reducer or to the IRAs.

## Amendment (2026-10-17, owner decision, #352): eleven readings of the sale back to 98%

The owner accepted eleven readings that slice 5 (#323, PR #353) built where
the 2026-09-24, 2026-10-15 and 2026-10-16 amendments and ADR 0026 were
ambiguous. They are rules from here on. Readings 5, 6 and 11 belong to
ADR 0026 and are stated in its amendment of the same date; they are listed
here so that all eleven are in one place.

1. **Sizing never takes exposure below 98%, even with a working sell.** The
   sale's quantity is the smallest of three bounds: what reaches 98%
   (holding − keep); holding − every working or pending sell; and
   holding − every working or pending sell − keep. This replaces the two-bound
   sizing of the 2026-10-15 amendment and of ADR 0026 point 4. The smallest of the three bounds
   governs, and the sale never sells past the holding: no combination of fills
   can open a short. The one-line form max(0, holding − every working or
   pending sell − keep) holds only when keep is zero or more, which needs a
   net liquidation and a mark that are both strictly positive. The third
   bound means a sell of ours that is still working (Boost's released exit,
   say) and the sale together never take exposure below 98%, whichever
   fills. When the smallest bound is zero or negative (a holding of 147, a
   keep of 93 and working sells of 60 give -6), the quantity is zero and no
   order is sent; it is nothing to sell, not an attempt (reading 4).

   **The snapshot rule.** This is the one statement of which broker snapshot
   sizes the sale, when the sale is withheld instead, whether that spends
   the attempt, and when the sale is evaluated again; the other readings,
   the 2026-10-15 amendment and ADR 0026 points 4 to 6 cite it.
   - **The latest snapshot only.** "The latest snapshot" means, here and
     wherever these readings or ADR 0026 use it, the latest journalled
     `account.broker.snapshot` for the account at or before the triggering
     event's journal sequence, not by its broker timestamp. A snapshot
     journalled after the triggering event is not the latest for that
     evaluation, so live and replay pick the same one. The sale is sized
     from it. An older snapshot is never used in its place, whatever the
     latest one's condition.
   - **Unreadable:** the latest snapshot cannot be read, or none has been
     recorded yet. This counts as
     "the broker's values cannot be read" (reading 4): the sale is
     withheld, the attempt is consumed, and the alert asks the owner to act
     by hand.
   - **Stale:** the latest snapshot is readable but older than
     `MaxSnapshotAge`, or its recorded broker timestamp is later than the
     triggering event's journalled time. The sale is withheld
     (`risk.sale.withheld`, reason `stale-broker-snapshot`). Age is the
     journalled time of the event that triggers the evaluation minus the
     snapshot's recorded broker timestamp; the wall clock is never read, so
     replay withholds exactly where live did. When the triggering event is
     a broker snapshot itself (the retry below), its age is its own
     journalled time minus its own broker timestamp. A negative age (the
     broker's timestamp ahead of our journalled time, from clock skew or a
     malformed timestamp) is stale, never fresh, with no tolerance; the
     withheld payload records the skew. A snapshot is fresh only when its age is
     zero or more and not above `MaxSnapshotAge`. `MaxSnapshotAge` is an
     account configuration field, covered by the configuration hash;
     configuration validation rejects a missing, zero or negative value
     (ADR 0026 point 6, Execution). This reason is the gate's, distinct
     from the strategy decision's `stale-account-snapshot` (ADR 0026
     point 1).
   - **Not strictly positive:** the latest snapshot is readable and fresh,
     but its net liquidation or its mark for the
     instrument is zero or negative, so keep cannot be trusted. The sale is
     withheld (`risk.sale.withheld`, reason `non-positive-broker-values`).
     Freshness is checked first: a snapshot that is both stale and
     non-positive is withheld as `stale-broker-snapshot`.
   - **Readable, fresh and positive:** the sale is sized by the three bounds
     above.

   The two readable-snapshot withholds, `stale-broker-snapshot` and
   `non-positive-broker-values`, leave the engine state unchanged (a
   Normal account stays Normal), leave the alarm, the kill-switch
   engagement or the incident in force, and do not consume the attempt
   (reading 4). The owner hears of them through the `risk.sale.withheld`
   alert, not through a Halt; a stale withhold alerts only when it opens a
   stale episode (reading 10). **Retry:** while the condition that produced
   the withheld sale is still in force, the next latest snapshot that is
   readable, fresh and strictly positive re-evaluates the sale. The exit
   (reading 7) is in force until whichever comes first:
   - no refusal cause of reading 7 still applies to the instrument: the
     kill switch is not engaged, and the account is neither Halted nor
     Degraded on the instrument. The exit stays in force while any one of
     them applies, whichever of them fired it, so a hand-off from the
     engagement to an incident, or from an incident to the engagement,
     does not lapse the sale. An escalation from Degraded to Halted is the
     same incident (reading 3) and does not end it;
   - a `strategy.targets.decided` for the account with a `decided`
     outcome that no longer plans the sell that fired it. A `withheld`
     decision (ADR 0026 point 1) plans nothing and decides nothing, so it
     leaves the exit in force.

   The alarm is in force while it is urgent. **Lapse:** when neither holds
   and the sale is still withheld, the gate journals one
   `risk.sale.withheld` with reason `lapsed`, and the attempt remains
   unspent. The lapse is reported in the daily summary, not paged, because
   the condition that needed the sale has ended. On re-evaluation the gate
   applies this reading afresh and picks the tag by reading 2's order at
   that time, so a change of engine state or of the kill switch between
   the two evaluations re-tags the sale, and the new tag's one attempt
   applies. The incident or the engagement is a tag, not
   a trigger: neither alone produces or retries the sale.
2. **The kill switch does not suppress the sale.** While the kill switch
   is engaged (ADR 0026 point 3), Boost's exit firing or the Excess
   Liquidity alarm turning urgent still produces the one sale back to 98%,
   in any engine state. Each sale carries one tag, and each tag allows one
   attempt per instrument. The tag is a durable incident decision, an
   `operator.kill-switch` engagement or a `risk.margin.alarm` decision;
   ADR 0026 point 2's order identity and point 3's journalled-decision
   limit accept all three (ADR 0026 amendment, 2026-10-17). The gate picks
   the tag in this order: the incident's while the account is Halted, or
   Degraded on that instrument; otherwise, with the switch engaged, the
   engagement's; otherwise the urgent alarm's.
   Engaging again while engaged is the same engagement.
   Engaging the kill switch does not itself start an incident. While the
   engine stays Normal there is no incident, so the limit is the
   engagement's: one sale per instrument. Disengaging and engaging again
   is a new engagement and may send one more sale, even after an earlier
   attempt failed or was withheld (reading 4). The consequences:
   - Once the account is Halted, or Degraded on the instrument, the
     incident's tag applies and the incident limit (reading 3) is what
     stops repeats; re-engaging then sends nothing more for that
     instrument.
   - A sale attempted under the engagement before that does not use up the
     incident's sale. If the account then becomes Halted (or Degraded on
     the instrument) under the same engagement, one more sale goes under
     the incident's tag. "Once per engagement" is therefore not an upper
     bound across an incident.
   - While the account is Degraded on a different instrument and the
     switch is engaged, a sale on this instrument is still tagged with the
     engagement, so the engagement's limit applies, not the incident's;
     disengaging and re-engaging allows another sale while that incident is
     open.
3. **Degraded to Halted is one incident.** An incident runs from the first
   engine-state record that leaves Normal until recovery. Moving from
   Degraded to Halted does not start another, so there is one sale per
   instrument for the whole episode.
4. **A withheld sale counts as the attempt only in two cases: the broker's
   values cannot be read, or a working sell is unknown.** An unreadable
   latest snapshot is one way the broker's values cannot be read (reading
   1's snapshot rule). A released order always consumes the attempt, unless
   it is retired as never sent *(the owner's decision of 2026-10-22, ADR
   0026's amendment of that date: nothing was sent, so it is no attempt, and
   the sale is attempted again under its own rule at the next opportunity,
   as a new order with a client identifier of its own; a sale an ended run
   released and the adapter never sent counts so too, once the adapter's
   settlement of it, which the fresh run's approval carries, is applied to
   that run's log by the same rule, below, "A sale an ended run never
   sent")*. No
   other withhold does: not "nothing to sell" (below), and not reading 1's
   `stale-broker-snapshot` or `non-positive-broker-values` withholds, which
   leave the attempt unspent and are re-evaluated as reading 1 states. In
   the two cases that do count, the sale counts as attempted and is never
   retried automatically; the alert asks the owner to act by hand, and a
   later automatic sale could duplicate the owner's.
   "Nothing to sell" is not an attempt, and covers three cases as built:
   the snapshot holds none of the instrument; the holding is short (a short
   is never sold further; the alert asks for a person, but a later trigger
   plans again and withholds again); or the smallest bound of reading 1 is
   zero or negative, which includes working sells that already cover the
   excess as well as exposure already at or below 98%.
5. **The urgent Excess Liquidity sale goes once per urgent alarm** (ADR 0026
   amendment, 2026-10-17).
6. **Risk-reducing orders are not counted toward N** (ADR 0026 amendment,
   2026-10-17).
7. **"The strategy's own exit fires"** means a sell the strategy planned
   that the gate refused because the account is Halted, Degraded on the
   instrument, or under the kill switch. The state is read after the gate's
   own refusal, not before it: a sell refused for a limit breach (reading
   10's `broker-holding`, say) while the account is Normal degrades it on
   that instrument in the same check, and the sale back to 98% then fires
   at once.
8. **An unknown working sell is per instrument.** It blocks the sale on that
   instrument only, matching CONTAINMENT REQUIRED.
9. **"98%" is the configured `InvestedFraction`**, the unlevered weight (0.98
   for Boost). The sale keeps ceil(`InvestedFraction` × net liquidation ÷
   mark) shares.
10. **A sell above the broker quantity is refused, not resized.** The
    check applies to every sell, in any engine state, not only Degraded,
    and reads the latest broker snapshot only (reading 1 defines latest);
    an older readable snapshot is never used in its place. When there is
    no readable latest snapshot, the engine state decides (below).
    - **ADR 0019's sale back to 98%** follows reading 1's snapshot rule
      instead of this reading: withheld (`risk.sale.withheld`); unspent and
      re-evaluated for `stale-broker-snapshot` and
      `non-positive-broker-values`; the attempt consumed when the latest
      snapshot is unreadable.
    - **Any other sell:** the snapshot gates only the broker-holding check,
      a quantity no more than the latest snapshot's holding. Net
      liquidation and the mark are not read for these sells; they are used
      only by the sale's keep (reading 1). With a latest snapshot that is
      readable and fresh (age as reading 1 states, measured from the sell's
      `strategy.order.planned`, a negative age being stale), the gate
      refuses a sell above its holding (`broker-holding`) and adds the
      instrument to the Degraded scope (ADR 0026 point 3, limits table); a
      Normal account becomes Degraded on that instrument. When no snapshot
      has yet been readable or the latest is unreadable, no broker-holding
      check is possible yet. A Normal account releases the sell against
      the journal's account book. This rests on this ADR's own premise: a
      Normal account's book has been reconciled against the broker that
      session, since an unexplained difference would have made it
      Degraded, and the broker snapshot input is a later, additional
      check. So a stale snapshot is refused and a missing one is not: a
      stale snapshot is positive evidence that the broker view is out of
      date, while no snapshot is not. Only an account Degraded on another
      instrument reaches the `broker-holding` refusal: every other state
      (Halted, Degraded on this instrument, the kill switch engaged) has
      already refused the sell under reading 7, by the check order below,
      and the exit has fired. An older readable snapshot is never used in
      its place. When the latest is stale, the sell is refused
      (`risk.order.refused`, reason `stale-broker-snapshot`) and the
      engine state is left unchanged (a Normal account stays Normal).
      **Stale episode:** an episode for the account starts at the first
      `stale-broker-snapshot` refusal or withhold (reading 1) and ends at
      whichever comes first: the first journalled `account.broker.snapshot`
      that is fresh by its own journalled time (its age measured as for
      the retry in reading 1), or the first gate check, a refusal, a
      withhold or a release, whose latest snapshot is fresh as measured
      from that check's triggering event. One urgent alert is raised at the
      episode's start, carried by that first refusal or withhold record;
      there is no new event type. The reporter treats the episode's end as
      the clear, so a later outage opens a new episode and alerts again.
      Both ends are journalled records, so replay and a restart rebuild the
      episode from the journal identically and do not send the alert
      again. Episodes are ordered by the triggering event's journal sequence.
      A stale check opens an episode when no episode is open for the account and
      either no episode has yet closed or the check's triggering event comes
      after (by journal sequence) the event that closed the most recent episode;
      a stale check whose triggering event precedes that close belongs to the
      closed episode and opens none. A sell
      refused as stale is re-planned at the next decision, like any refused
      planned sell; it is not retried when a fresh snapshot arrives.
    - **Check order.** The engine-state and kill-switch refusals of reading
      7 (Halted, Degraded on the instrument, the kill switch) are evaluated
      before this reading's snapshot checks. A planned sell refused for one
      of those is the strategy's exit firing, whatever the snapshot's
      condition, so a stale snapshot never prevents the exit from firing;
      the sale it fires then meets reading 1's snapshot rule.

    The planner, not the gate, chooses quantities.
11. **New event types** `account.broker.snapshot`, `risk.margin.alarm` and
    `risk.sale.withheld` are adopted (ADR 0026 amendment, 2026-10-17).
    `account.broker.snapshot` carries the observed side that
    `account.reconciliation` also needs; #227 folds one into the other or
    references it.

### A sale an ended run never sent (2026-10-22, the owner's decision that retirement be automatic)

Reading 4's retirement needs the engine to read it, and an engine run that
has ended reads nothing more: when a run ends while the IBKR adapter still
holds a sale it released and never sent, that run's log records the sale as
attempted, and the fresh run would never try it again. So, before the
owner approves the fresh run, the adapter settles each order any reply of
the ended run released (every input its log commits, not only the one
left waiting) that its own records show never sent (`relay.py
settle-ended-run`): for the waiting input, its write-ahead record leaves
the order unmarked, or marks it never sent with the owner's or the
adapter's decision behind the mark; for an earlier input, whose marks were
cleared with it, the last decision recorded for the order settles it never
sent for that input. A decision is evidence only when it names both the
input and the run it was made in: one recorded with no input or no run
(by a relay before the fields, or edited by hand) is never settlement
evidence, and one whose run is present but not a run's identifier is
refused, so the order is listed not settled with that reason and its sale
stays attempted, for the owner to sell by hand (fail closed). One line each, naming the ended log, the run, the
releasing input, its evidence and the owner's retirement it amounts to;
the order is marked never sent so no adapter sends it, and any retirement
of it still queued for the ended run's engine is struck off, since the
fresh run's engine would refuse it. Every other order is refused, never
settled (fail closed): one marked handed over, sent, or allowed to be sent
again; one the relay found IBKR showing, which it records durably
(`at-broker`: the decision, then the mark, and only then the strike of any
queued retirement, so a stop part way still leaves it `at-broker`) before it
stops; one the ended log released more than once; one whose last decision
was recorded in another run; a never-sent mark no decision backs; one the
ended log retires; and one the ended log or the adapter's outbox shows
reported on or executed (a retirement still queued in the outbox is struck
off, not a refusal). The owner's `resolve --sent` on such an order marks
it `at-broker` first, then records the finding and strikes any queued
retirement of it, before the mark that lets the relay go on, so a stop
part way still leaves it refused and stopped at on every start. Only the refusals the owner must act on are listed; an
order simply sent is counted, not listed. With no input waiting, the log
must be that of the run the adapter's decisions last record (each decision
carries the run of its input), or the command refuses, saying so; with no
decision that records a run it refuses too, saying that the run's end and
its never-sent orders cannot be proved, so each sale stays attempted for
the owner to sell by hand. That a run has ended is proved by the engine's
instance lock: one file in its state folder (the folder of `-log`, where
every log of the instance is written, a resume's new log included), which
the engine creates and locks exclusively before it creates its log and
holds for as long as it runs, whatever log it writes. The command refuses
unless it can share that lock, and refuses a folder without one, so only
a run that has ended is settled, even one resumed into a later log. An
engine refuses to start while another holds the lock, and one that cannot
take it (a filesystem without `flock`) refuses to start, naming it, before
it creates a log. The command writes its file whole, atomically, each time it
runs, so a line whose order the owner has since found at IBKR and marked
sent is withdrawn. The approval tool (`operator approve -never-sent`) applies each
line to the ended log after its last record, by the engine's own
retirement rule (the restart reading never re-implements it), and checks
that the named input released the order; a sale back to 98% it settles is
then no attempt: the approval states it not attempted, counts it among the
incident's retired sales, and carries the line as evidence
(`operator.run.approved` version 5, ADR 0027). The engine applies the same
lines to the same log before the fresh run starts and refuses the approval
for any the log does not bear out. Nothing the engine decides changes: the
fresh run reads the count as it did, so the target-weight `RulesVersion` is
unchanged; only the approval's schema grows.

## Amendment (2026-10-17, accepted by the owner 2026-10-18): operator instructions count in the order of the times they state

This amendment adds one rule to the kill-switch readings above (readings 2
and 7). The engine applies it now. **The owner accepted it on 2026-10-18**; it is
an owner decision.

The owner records each instruction (an `operator.kill-switch`, or an
`operator.rebalance.cleared` for an IRA) with the operator tool. The tool
stamps the instruction with the time the owner gives with `-at`, or the time
the tool ran. The engine delivers it before the adapter's next input.
Because `-at` can state an earlier time than the one the instruction was
written at, arrival order and stated order can differ. The rule:

1. **Instructions count in the order of the times they state**, not the
   order they arrive in. The engine delivers the instructions waiting in its
   inbox in the order of their stated times.
2. **A backdated kill switch is journalled and refused.** A kill switch
   stating a time earlier than the newest kill switch already applied for
   its account is recorded in the durable log and refused, with no effect,
   naming the later one. A stale `released` therefore never undoes a later
   `engaged`, and the log still shows it was tried. One stating the same
   time is applied, the later recorded winning. A clearance's stated time
   orders it among the instructions waiting in the inbox (rule 1), and so
   puts it before or after a kill switch delivered with it. It is not
   checked against an earlier clearance's time: a clearance is applied when
   it names the rebalance in progress and exactly its orders not terminal,
   whatever time it states. A stale clearance names a rebalance no longer in
   progress, or orders already terminal, and is journalled and refused.
3. **An instruction stating a time more than five minutes ahead of the
   engine's clock is refused before delivery.** It is never journalled: it
   would put every instruction stating the true time before it. Five minutes
   is the difference allowed between the tool's clock and the engine's; an
   instruction within it is delivered. This holds for every operator
   instruction, kill switch or clearance.

Rule 2 changes what the gate decides from a journalled input, so it is a
rules change under ADR 0016: target-weight RulesVersion 1.12.0 (1.10.0 was
reserved for it, but 1.11.0 landed first). The owner's manual states the rule
in [the operator chapter](../manual/operator.md).

## Amendment (2026-10-18, owner decision): the reading after the close counts as the close

The owner decided on 2026-10-18 that one IBKR account reading taken after a
session's close and before the next open stands for the account **as of that
close**, when the conditions below hold. Why it can equal the close: between
the close and the next open the account's positions and open orders change
only through an order that is still working, an execution or a corporate
action IBKR books overnight (a split, a spin-off), and its cash also through
postings that need no order at all (interest, a fee, a dividend). An order
or an execution shows in IBKR's lists, but only to a client that can see it:
IBKR shows other clients' and TWS's executions only to the Gateway's Master
API client ID. A corporate action or a posting shows in neither. So the
adapter checks both kinds of change, the second without relying on any
client ID:

1. **IBKR's lists.** No order is working or pending at IBKR for the account
   (from any client, cancel-pending included), in either account read or in
   the last open-order list IBKR returns, which the reading's cutoff covers:
   an order report or an execution arriving during that last list makes the
   adapter read again. No execution has reached the account at or since the
   close (IBKR's executions, asked for every client, reach back only to
   midnight, so the read must also be on the close's own New York date). An
   execution stamped at the close's own second counts: the engine applies a
   fill stamped in a book's second to that book, so a closing-auction fill
   the close's snapshot already showed would be counted twice.
2. **The previous close, with no client ID.** The holdings read are the
   previous close's book adjusted by the journalled fills since it, share
   for share, and the total cash is that book's cash adjusted by those
   fills' values and commissions, within a bound: **1% of the net
   liquidation at the close**, room for a posting such as a day's interest
   or a dividend (SPY's largest quarterly dividend on a holding at 147% of
   net liquidation exceeds 0.5%). The previous close's book is the latest
   of two, found back through the chain of runs the Run approvals name
   (however old, never only the run now running): the last committed
   `account.snapshot`, its cash the reconciliation recorded from the same
   reading; or the **starting book** a Run approval states (schema version
   3; ADR 0027, amended 2026-10-18), the holdings and total cash the owner
   checked in IBKR. An account's first run must be approved with one; a
   fresh run's approval may state one, the book after a change no fill
   explains (a transfer, a deposit) that the owner has checked. So a fresh
   run's first batch is compared with the previous run's last close, and a
   first run's with the owner's book; IBKR's book is never adopted
   unchecked. The day's difference is recorded on the broker snapshot as
   `cash_drift`, and beside it `unexplained_cash`: IBKR's total cash less
   the cash last explained (the latest reconciliation whose cash the engine
   compared and explained, or the starting book) and every fill since, so a
   posting within the bound each day is still seen as it adds up; the daily
   summary shows both. Any difference in holdings, or cash beyond the
   bound, fails the condition. This catches a trade another client made
   that IBKR did not show this client, a transfer, a split booked overnight
   and a large cash posting.
3. **A valuation at the close.** Every holding has an official close in the
   batch (below), IBKR's own net liquidation at the read is positive (the
   margin alarm's basis, stated beside the valuation), and the engine holds
   no snapshot already stamped at or after that close.

**Residual risk, and its mitigation.** A round trip another client makes
after the close (a sale and a repurchase of the same shares) leaves the
holdings unchanged and shows only as cash drift: a loss and commissions
within the bound pass condition 2, and only IBKR's execution list
(condition 1) shows the trades. The adapter asks IBKR for the executions of
every client, and IBKR shows other clients' executions only to the
Gateway's Master API client ID, so the runbook's precondition is that the
Gateway's Master API client ID is set to the adapter's client ID
(`docs/runbooks/first-paper-order.md`, A4); with it, such a round trip is an
execution since the close and fails condition 1. IBKR's API offers no way
to confirm that setting, so it stays a precondition, and the unexplained
cash in the daily summary is the owner's check on it.

**The engine checks the stamp it is given.** A version 2 snapshot stamped
as of the close is refused unless it states IBKR's own net liquidation at
the read as a positive figure whenever net liquidation was read (an absent
figure is not zero, so it can never fire the sale back to 98%), and unless
its `cash_drift` is within the same 1% of its net liquidation
(`event.CashDriftBound`): a snapshot that states contradictory evidence is
never a usable close.

Then the adapter stamps the `account.broker.snapshot` (schema version 2) with
the close as its as-of time and records the true read time beside it
(`read_at`) as evidence, so this ADR's snapshot rule (reading 1's age,
measured at the trigger's journalled time) finds it fresh for the sell
planned at that close.

**One price basis per rule.** A snapshot as of the close is valued at the
close: each holding is marked at the delivered bar's official close, and its
net liquidation, in both the broker snapshot and the engine's
`account.snapshot`, is the total cash plus each holding times that close.
This keeps "One price basis" (amendment of 2026-10-15) for the sale back to
98%, which takes net liquidation and mark together, and for Boost's sizing
and limits, which take the account snapshot's net liquidation with the
previous close as the reference price. IBKR's own net liquidation at the
read is recorded beside it (`read_net_liquidation`) as evidence. Excess
Liquidity stays IBKR's reading at the read, recorded as such: only the
margin alarm uses it, and the alarm divides it by IBKR's own net liquidation
at the same read (`read_net_liquidation`), never by the close's. A snapshot
stamped at its read time is IBKR's own reading throughout: net liquidation
IBKR's, each holding marked at IBKR's last price at the read (no mark when
IBKR gives none, so the sale back to 98% is withheld and the owner acts by
hand).

If a condition fails, the adapter stamps the true read time and states every
reason (`not_as_of_close`); the snapshot is then later than the close, which
the rule counts as stale (a negative age), and the engine's own account
snapshot, stamped the same way, withholds the session
(`stale-account-snapshot`): fail closed, and the reporter pages the owner
once with the reason.

**Reconciliation with every reading.** The adapter sends an
`account.reconciliation` from the same reading with every daily batch, ahead
of the batch's account snapshot once the engine holds a book: the engine
classifies IBKR's positions against the book it holds and the fills
journalled since, before the new snapshot replaces that book, so holdings no
fill explains are unexplained (Degraded on the instrument, or Halted when
unverifiable), never adopted by the next snapshot. A run's first batch,
before which the engine holds no book, carries it behind its snapshots, as
the start-of-run reconciliation (ADR 0025 point 5), once the adapter has
found the reading to be the previous close's book (condition 2): a reading
that differs from an earlier run's last close or from the starting book, or
has neither to compare with, sends its reconciliation alone instead, its
snapshots withheld, where the engine, holding no book, classifies it
unverifiable and halts, so the difference is never adopted, and no account
snapshot of that reading is committed for a fresh run's first reading to be
compared with later. The reconciliation of a start or
a reconnect is read only once every execution IBKR replayed has its
commission and its fill is recorded, and goes to the engine before any
stream input, so no fill reaches the engine after a reconciliation that
already shows its shares; a read whose positions or cash IBKR does not give
is tried again at most three times in a row, as the batch's reading is, and
then the adapter stops for a person rather than hold the day's stream behind
it in silence. Every reconciliation is stamped with its true read time,
never earlier than the book it is compared with.

Target-weight rules version 1.19.0 reads the new schema versions, and with
them the margin alarm's basis above and the price band's comparison (ADR
0026, point 3, amended 2026-10-18), so a journal holding one does not replay
under 1.18.0.

## Amendment (2026-10-21, #490): the engine checks every close snapshot's holdings against its own fills

**Why.** The book a reconciliation starts from is the latest
`account.snapshot` (*Reconcile with every reading*, above). Until this
amendment the engine took each new snapshot as its book without checking it,
so holdings that changed during a session through a trade the engine did not
place (one made by hand, or by another client), or through a fill it was never
given (a late execution the adapter passed over), arrived in that session's
close snapshot as if they had always been so. Every later reconciliation then
compared IBKR with a book that already held the difference. A difference that
only the owner's acknowledgement records is not a check.

**What the IBKR adapter already checks (the amendment of 2026-10-18), and
what it leaves to the engine.** The adapter checks a reading taken after the
close before it stamps it as the close: its holdings must be the previous
close's book (the latest committed account snapshot back through the chain
of runs, or the starting book a Run approval states) adjusted by the
journalled fills since, share for share (condition 2). A reading that fails
is stamped at its read time and the session is withheld; a run's first
reading that fails is sent as its reconciliation alone, which the engine,
holding no book, classifies unverifiable. Every batch also carries an
`account.reconciliation` from the same reading, ahead of its snapshots once
the engine holds a book, which the engine classifies against its book and the
fills since. Together these catch an intra-session trade in the IBKR flow.
But they are the adapter's checks: the engine adopted whatever snapshot it was
given, so its safety rested on the adapter sending a reconciliation with every
snapshot, from the same reading, and on the adapter's own comparison being
right.

**Decision: the engine checks the snapshot itself.** Every
`account.snapshot` after a run's first is compared, before it becomes the
book, with the book in force adjusted by every change journalled since it
(fills, dividends and splits; *Explained means*), exactly as a reconciliation
is classified, with the snapshot's holdings as the observation:

1. **The same window and the same zero tolerance.** A change counts when it
   is stamped from the book's second up to, not including, the snapshot's: a
   fill stamped in a snapshot's second post-dates it, the convention every
   book follows, so a snapshot that already holds such a fill states holdings
   no fill explains, and is a difference (the safe side). The positions
   compared are the union of the book's, the snapshot's and those a change
   touched. One share counts.
2. **Holdings only.** The snapshot's cash is not compared: it moves with
   postings no event records yet (interest, fees), which the adapter's drift
   bound (condition 2, 1% of net liquidation) and the daily summary's
   unexplained cash watch.
3. **A difference is unexplained.** The engine journals a
   `risk.reconciliation.result` (schema version 1, unchanged) whose input is
   the snapshot (`input_id` its envelope ID) and whose reconciliation ID is
   `close-snapshot:<snapshot envelope ID>`, and the account goes Degraded on
   exactly the instruments that differ (`strategy.engine.state`, reason
   `reconciliation-unexplained`), as for any unexplained reconciliation. A
   change no book can apply (a delisting, a merger, a symbol change) makes the
   check unverifiable, and the account Halted (`reconciliation-unverifiable`).
   The reporter's reconciliation alert pages the owner, urgent and repeated
   until acknowledged, and the engine-state record the check caused is the
   same incident. Recovery is the runbook's, as for any reconciliation.
4. **The snapshot still becomes the book.** It is the book the planner sizes
   from (ADR 0026, point 2), as before; the Degraded scope is what stops the
   engine acting on the difference, and leaving it is never automatic.
5. **Nothing is journalled for a check that continues**: a snapshot the fills
   explain is the ordinary close, and every such journal keeps its bytes.
6. **One difference, one report.** A snapshot whose holdings are exactly the
   positions a reconciliation already classified against the same book and
   the same journalled changes is not classified again: the adapter sends
   each reading's reconciliation ahead of its snapshot, and that result,
   matched or not, already stands for those holdings. A new book, or a fill
   or corporate action journalled after that reconciliation, or dated between
   the reconciliation's reading and the snapshot's (whichever came first) so
   that only one of the two checks would apply it, ends its standing: the
   two did not apply the same changes, so the snapshot is checked even when
   it holds the same shares. A difference already reported is not reported
   again with the same residual; one a reconciliation read at or after the one
   that reported it, against the same book, finds explained is forgotten, so
   its recurrence is a new difference. An unverifiable snapshot halts and is
   journalled, neither rule suppressing it, unless the account is already
   Halted on every reason it gives: the same unapplicable change is not
   halted or paged twice, and a Halt for a new change always is.
7. **Not the run's first book.** A run's first snapshot has no book in the
   engine to be checked against; the adapter checks that reading against the
   previous close or the starting book (condition 2), and the Run approval
   states the starting book.

**What this does not cover.** A difference that arises and is reversed within
one session (a round trip by another client) leaves the holdings unchanged and
shows only in cash, which this check does not compare (the residual risk of
the amendment of 2026-10-18). The after-fill, pre-order and scheduled
reconciliations, the comparison of open orders and cash activity matching
remain unbuilt.

This changes what the engine decides from journalled inputs, so it is a rules
change under ADR 0016: target-weight RulesVersion 1.20.0. No schema changes.

## Amendment (2026-10-21, accepted by the owner 2026-10-22): a journalled deposit or withdrawal explains the cash difference

**Status.** Proposed by the developer on 2026-10-21 in answer to the owner's
question that day ("If I do a transfer into one of the accounts for which the
strategy is ongoing, will that cause any hiccups?"). **The owner accepted it
on 2026-10-22**, and it is in force. The cash-drift bound, 1% of net
liquidation (the amendment of 2026-10-18, condition 2), is unchanged.

**Why.** An IRA's book states its cash, and the reconciliation compares
IBKR's total cash with the book's cash plus every journalled fill, commission,
dividend and cash in lieu. A deposit or withdrawal the owner makes is none of
those, so until this amendment it was a difference no event explained: the
account went Degraded (buys stopped, an urgent page) and stayed so until the
owner approved a fresh run with the new book. The Flex reader
(`adapter/ibkr/flex.py`) already journals each transfer, with IBKR's own
transaction ID, in the instance's ledger, `account.cash-movement` version 2;
the engine did not read it. And the reader runs after the close, while a
deposit lands during the day, so the morning (or evening) reconciliation can
meet the money before the reader has recorded it.

**Decision.**

1. **The ledger is an input.** The engine reads the instance's ledger
   (`-cash-ledger`, `/var/lib/trend-investing/flex/<instance>/cash-movements.jsonl`)
   and the reader's status file beside it, and, before each adapter input,
   journals every record and the current status not yet journalled in the run
   (`account.cash-movement` version 2, source `ibkr-flex`, under the reader's
   record ID; `account.flex-status` version 1: the reader's state, the time
   its reading started and, for a reading that read, the last New York day
   covered), at the next positions of the run's one input sequence, as the
   operator's instructions are. Each ledger line is checked as the reader
   writes it; a ledger with one line that is not is refused whole and said on
   the engine's output, so a transfer is never half-read. The records carry no
   account: each instance's ledger is in its own folder, named for the
   instance as the engine's state folder is, and a ledger in another
   instance's folder is refused at the start. A replay reads the journalled
   inputs, never the files.
2. **A journalled transfer explains the cash it moved.** The expected cash
   adds each journalled deposit and subtracts each withdrawal dated from the
   moment the book holds transfers until, and before the observation: a book
   stamped at its session's official close was read after the close, so it
   holds the rest of that New York day (the reader's own convention, and
   *the reading after the close counts as the close*); any other book holds
   what came before its own time. The result lists the transfers beside the
   fills in the cash component's explanations and in the detail's terms
   (`deposits and withdrawals`, stated only when one was applied, so every
   earlier journal keeps its bytes). A transfer moves no holding, so it is
   ignored by the close-snapshot check and ends no reconciliation's standing
   for a snapshot's holdings. Every cent still counts.
3. **A cash difference the reader has not yet read is a pending cash read,
   not Degraded.** When a reconciliation's only unexplained component is the
   cash, the journal holds a Flex status, and that status does not cover the
   observation's New York day (its last reading did not read, or covered only
   earlier days), the result is classified `pending-cash-read` with the
   action `alert`: it names no scope and moves no engine state; the
   reporter's reconciliation alert pages it. What it does to buys depends on
   its direction (the owner's rule of 2026-10-21: fail closed, and the
   owner's own transfers never need a manual recovery):
   - **a cash increase** (IBKR shows more than the book: deposit-like) stops
     no buy, but while it pends unexplained the buys are sized from the
     cash of the decision's snapshot less the unexplained increase, so a
     credit IBKR reverses or posted in error is never invested. The
     increase is subtracted whenever the snapshot's cash could include it:
     the reading that found it is at or before the moment the snapshot's
     cash is held until, by point 2's convention (a snapshot stamped at the
     close was read after it, with the evening's reconciliation, and holds
     the rest of that New York day; any other snapshot holds what came
     before its own time). An increase found by a reading after that
     moment, such as one on a later New York day than a close snapshot
     holds, is not subtracted, since the snapshot's cash was read before
     it; when that moment cannot be determined, every pending increase is
     subtracted. A repeat reading leaves the time it was found at the first
     reading's. The new cash is invested at
     the first decision after the reader's records explain it, usually the
     next evening;
   - **a cash decrease** (IBKR shows less: withdrawal-like) withholds every
     buy on the whole account while it pends, so no plan is sized on cash
     that may not be there (`risk.order.refused`, reason
     `pending-cash-decrease`, which moves no state); sells and exits go, as
     they do while Degraded. Every refusal is journalled; only the first
     refusal of one pending difference carries the refusal's alert flag
     and pages, as the kill switch's first refusal of its engagement does,
     so a withdrawal pages once, not once per withheld buy.
   The detail names the direction, the consequence, and the account's engine
   state as it stands (a pending cash read is no state: an account already
   Degraded or Halted stays so). The difference is checked again at each
   later reconciliation against the transfers journalled since in its own
   window, a transfer counting only in the difference's currency (one in
   another makes the difference unverifiable to sum, so it is decided
   unexplained):
   - explained to the cent: a result `explained` is journalled for it, under
     its own reconciliation ID and the reconciliation that re-checked it, and
     it is settled;
   - otherwise, once the reader's status covers its day, or once more than
     **two sessions** have closed since it (or the calendar cannot count
     them): a result `unexplained` is journalled for it, and the account goes
     Degraded on cash, as it would have before this amendment;
   - otherwise nothing is journalled: one difference, one reconciliation
     alert.
   A later reconciliation against the same book that finds the same
   difference (the same residual after the same transfers, as a reconnect's
   does; a fill between the readings is no transfer, so it does not make a
   new difference) is the same pending difference: its result is journalled
   `pending-cash-read`, naming the reading that found it (`repeat_of`), and
   it is judged against that reading's day and decided with it, each reading
   under its own result, so its increase is left out of the buy budget once.
   A result naming the reading it repeats, and its decision, does not page:
   the difference paged with its first reading and its first decision.
   A difference never pends for longer than two sessions, whatever the reader
   does: a reader set aside for a week does not keep a difference unreported.
4. **What still degrades at once.** A difference in a holding; a cash
   difference when the journal holds no Flex status (no reader set up); one
   the reader's status already covers; and one where a journalled withdrawal
   is larger than the cash on hand before it, which IBKR would refuse, so the
   record itself is in doubt: that difference is named in the detail and is
   never pending. The cash on hand is run in time order (each change's time,
   then IBKR's transaction ID for transfers of the same time, as the reader
   writes them), not journal order, since the reader may journal an earlier
   transfer after a later one. A transfer IBKR dates by day alone, which the
   reader stamps at the start of that New York day, is not timed: for this
   test such a withdrawal runs after that day's fills, as at the end of the
   session, so a withdrawal the day's sells funded is no overdraft, and such
   a deposit keeps the start of its day, since it only adds cash; a timed
   transfer keeps its time. A book the NYSE calendar cannot place is never
   pending either.
5. **The adapter's cash-drift bound subtracts journalled transfers before it
   is applied.** The IBKR adapter's post-close check (condition 2 of the
   amendment of 2026-10-18) reads the same ledger (`--cash-ledger`) and
   subtracts the transfers dated in the same window from the cash since the
   previous close before comparing the drift with 1% of net liquidation, and
   from the unexplained cash the daily summary shows. A ledger that cannot be
   read fails the cash check (the reading is stamped at its read time) rather
   than pass unchecked. The unexplained cash's basis is the latest
   reconciliation a result names as explained: a pending cash read is not,
   until a later result settles it explained.
6. **A fresh run never forgets a pending difference.** A fresh run starts
   with none pending, so `operator approve` refuses a fresh run's approval
   while the previous log holds a pending cash read no later result decided,
   naming it, and the engine refuses such an approval at its start, unless
   the approval states the starting book the owner checked in IBKR after the
   transfer (`-positions`, `-cash`, `-currency`), which supersedes it.
7. **The engine reads the reader's status before its ledger.** The reader
   writes its ledger before the status saying it read, so a ledger read
   after the status holds every transfer that status covers: a reading that
   finishes between the engine's two reads can add records, never deliver a
   coverage whose transfers the delivered ledger lacks.

**What this does not cover.** A deposit or withdrawal made during the day
that moves the cash by more than the adapter's 1% drift bound makes that
evening's reading stamp at its read time (`not_as_of_close`, the existing
rule of the amendment of 2026-10-18): the reader runs after the reading and
IBKR's statement holds a day's transfers only from the next evening, so
nothing is subtracted yet. The engine withholds that session as stale and the
reporter pages it, beside the pending cash read the same reading's
reconciliation raises; the strategy invests a deposit at the next decision
after the reader has recorded it, usually the following evening. Investing
it the same evening would need a separate decision on the drift bound. The
pending cash read clears at the first reconciliation after the reader has
covered the day, usually the next evening, sometimes the one after. A
transfer IBKR times later on a close's evening than the post-close reading is
taken as held by that close's book, as the reader takes it; the next
reconciliation then finds a difference, pending until the reader covers the
day and then Degraded. The joint account's book states no cash, so Boost
compares no cash and the journalled transfers change none of its results.
The reporter's alert for a pending cash read keeps the reconciliation alert's
title form and key, with `pending-cash-read` in the title, but builds its own
body: the difference and its direction, the New York day of the reading, that
the Flex reader has not covered that day, the state the account is in (the
state already in force, or the state the same input moved it to), what buys
do, and when it becomes Degraded. The alert moves no state.

This changes what the engine decides from journalled inputs, so it is a rules
change under ADR 0016: target-weight RulesVersion 1.21.0. New schemas:
`account.flex-status` version 1; `risk.reconciliation.result` version 1 gains
the classification `pending-cash-read`, the action `alert` and the field
`repeat_of` (the reading a repeated pending cash read names);
`risk.order.refused` version 4 adds the refusal reason
`pending-cash-decrease`.

## Amendment (2026-10-27, owner decision, "Flex"): the morning reading stands for the close with the Flex executions proof

**Why.** Massive's free plan, which the owner decided on 2026-10-27 to keep,
serves a session's grouped daily bars only on the morning after it (HTTP 403
all evening on the session's own date), so the data job writes session D's
file on the morning of D+1 (06:05, 07:05 and 08:05 New York). The adapter
reads the account when it delivers the file. Condition 1 of the amendment of
2026-10-18 required that reading to be on the close's own New York date,
since IBKR's `reqExecutions` reaches back only to midnight (ADR 0025 point
5): a reading the next morning cannot rule out an execution between the
close and midnight. On 2026-10-27 at 08:39 New York the engine therefore
withheld Monday's session (`stale-account-snapshot`, "read on a later New
York date than the close"), and with every file arriving the next morning
it would withhold every session.

**Decision (the owner, 2026-10-27, "Flex").** The adapter keeps taking its
one after-close reading when it delivers the file, the morning of D+1 (or
later), and that reading stands for D's close when every other condition of
the amendment of 2026-10-18 holds and the span from D's close to the
midnight IBKR's own execution list starts at is proven, as follows. A
reading on the close's own date is checked as before, unchanged.

1. **The Flex reader's executions proof covers the close to that midnight.**
   The Flex reader (`ti-flex@<instance>`) also writes an executions proof
   beside its cash ledger (`executions.json`): every execution IBKR's Flex
   statement lists for the account, by its execution ID (or trade ID) and
   time, the statement's period, the moment the reader asked for it, and the
   moment up to which it lists every execution (`covered_until`). The
   reading stands only when the proof was read (not set aside, not "none"),
   its statement starts on or before D, its `covered_until` is at or after
   the midnight (New York) that starts the reading's own day, and it lists
   **no execution at or after D's close** (the NYSE calendar's close, 1 p.m.
   on an early close; one at the close's own second counts, as condition 1
   already counts it).
2. **IBKR's own list since that midnight shows none** at or after the close
   (condition 1's check of IBKR's list, unchanged).
3. **The journal holds no fill stamped at or after the close** (the
   adapter's outbox, the engine's durable log, and the log of every earlier
   run its Run approvals chain back to, as the previous close's book reads
   them, so a fresh run started after the close hides no fill of the run
   before it; the walk stops only after a run whose business, every input
   but its configuration and approval, was all recorded before the close,
   and goes past a run with none; a chain that cannot be read withholds).
4. **The reading is before the next session's open** (09:30 New York on the
   next NYSE trading day), so the account has not traded since.

Anything unproven withholds the session as before: both snapshots stamped
at the read time, every failed proof named in `not_as_of_close`, the engine
withholding the session (`stale-account-snapshot`) and the reporter paging
the owner once with the reason, which names the proof that failed (no proof
written, a proof set aside and why, a statement that does not reach the
midnight, a statement starting after D, the execution IDs it lists after the
close, an execution in IBKR's own list, the journalled fill, or a reading
after the open).

**When a statement lists every execution, from IBKR's documentation.**

- IBKR's Flex Web Service documentation: "Activity Statement Flex Queries
  contain data that is only updated once daily at close of business, so
  there is no benefit to generating and retrieving these reports more than
  once per day", and "Typically a new execution will be available for
  inclusion in a newly generated Flex Query report within 5 to 10 minutes"
  of a Trade Confirmation Flex query; "The Flex Web Service is not suitable
  for active polling for newly generated reports. Rather, it is best used to
  capture the desired reports once daily, or at most intermittently
  throughout the day in the case of Trade Confirmation reports"
  (interactivebrokers.com/docs/web-api, Flex Web Service, Introduction).
- IBKR's Web API documentation of statements: "The reporting window closes
  at 5:15PM EST for commodities and 8:20PM EST for securities. Statements
  will be available around midnight (EST)" (interactivebrokers.com/docs/
  web-api, Account Management, Reporting, Activity Statements).
- IBKR's overnight session trades US stocks and ETFs from 8:00 p.m. to
  3:50 a.m. New York, Sunday evening to Friday morning, and "Trades executed
  between 8:00 pm ET and 12:00 am ET will carry a trade date of the
  following trade day" (interactivebrokers.com, Trading, "Overnight
  Trading"; a session starting on a day the NYSE is closed may trade from
  6:00 p.m.).

So an **Activity** statement read the morning of D+1 ends on D and lists
D's executions only up to the 8:20 p.m. securities cutoff: one between then
and midnight (an overnight-session trade) is in the next day's statement,
available only around the next midnight. An Activity statement can never
prove D's evening on the morning of D+1, and the owner's first plan (one
Activity query with Cash Transactions and Trades) would withhold every
session. A **Trade Confirmation** statement lists executions within minutes
and, read the morning of D+1 with a period that includes that day, lists
the whole evening. The rule the proof applies to any statement is therefore
the conservative one: a statement lists every execution **up to the start
of its last day** (`toDate`; an execution late on a day can carry the next
day's trade date) **and no later than an hour before the reader asked for
it** (six times IBKR's "5 to 10 minutes"). For a Trade Confirmation
statement read at 05:30 whose period ends today, that is midnight, which is
what the reading needs; for an Activity statement read the same morning it
is the start of D, which fails. The proof is taken from a separate **Trade
Confirmation Flex query** the owner sets up (`TI_IBKR_FLEX_TRADES_QUERY_ID`,
read with the same Flex token, asked for in the same reading after the cash
query). **Only a Trade Confirmation statement is a proof**: an Activity
statement's Trades section is never taken, and with no trades query set the
proof is "none", so sessions delivered the next morning are withheld and
the page says why. IBKR's Client Portal fixes a Trade Confirmation query's
period at "Today" (found on the owner's portal, 2026-10-27), so the reader
asks for the period itself: SendRequest's `fd` and `td` (Flex Web Service
v3: "Define the earliest date to retrieve. If fd is used, the td parameter
is required"; at most 365 days), from the 7 New York calendar days before
its own day through that day, which reaches back past any long weekend to
the session the morning reading proves. The cash query keeps its saved
period. A statement that does not cover the period asked for (starting
after the first session on or after `fd`, or ending before the last session
on or before `td`) means IBKR ignored the dates, and the proof is set aside
with that reason ("IBKR ignored the requested dates"); either way the
coverage rule below still decides what a statement proves.

**The proof is read strictly, and bound to the account.** The statement's
TradeConfirms section must hold only TradeConfirm rows, each at an
execution's or an order's level of detail, of this account, dated with its
time, with nothing inside it; a summary row (it totals executions it does
not list), any other element, a row dated by day alone or a missing section
sets the proof aside, never an empty "read". The proof records the account
its statement was checked against, and the adapter refuses a proof for any
other account. It refuses a proof whose fields, period, fetch time or
coverage are not as the reader writes them (its `covered_until` must be the
one the rule above gives for its last day and fetch time). Once a reading
holds the reader's lock it writes the proof set aside ("not finished")
first, before its status file and before it asks IBKR for anything, and
rewrites it whole when it ends, so a reading stopped part way leaves a
set-aside proof. A proof that cannot be written never stops the cash and
costs being recorded: the earlier proof is removed instead (the morning
delivery then finds none), and the reading fails so the owner sees it. A
reading leaves the earlier proof in place only when it never gets that far
(its command refuses its arguments or secrets, or it cannot open its lock)
or when the folder is so unwritable that the earlier proof cannot be
removed either; the checks above still bound such a proof to its own
account, period and fetch time. A proof that fails in a way a later firing can clear (missing, set
aside, not yet covering) is waited for until 09:00 whether it fails before
the account is read or by the end of the read (a firing that rewrites it
during the read).

**Where IBKR's own list starts.** IBKR's TWS API returns, through IB
Gateway, only the executions since midnight (ADR 0025 point 5), and gives
each execution's time in the zone of the Gateway's login. The midnight is
therefore the Gateway's: the deployment runs IB Gateway with
`TZ=America/New_York` (`ti-gateway.service`, checked by a test), so it is
meant to be New York's, the midnight the proof must reach. An explicit
`ExecutionFilter` time cannot widen the list (a filter only narrows it), so
the boundary is verified at run time on every connection, with or without
an execution: at each reconcile (every connect and reconnect) the adapter
reads the session's connection time IB Gateway gave at the handshake (TWS
API `EClient.twsConnectionTime`, "YYYYMMDD HH:MM:SS Zone" in the Gateway's
own zone; IBKR documents the call but not the format, so it is read
defensively). Its zone, everything after the date and the time, stands
only when it is a New York zone name (`US/Eastern`, `America/New_York`,
`EST5EDT`), or an abbreviation or long name (`EST` or `Eastern Standard
Time`, `EDT` or `Eastern Daylight Time`) that New York used at the date and
time stated, at either reading of the local hour repeated when daylight
saving time ends; the date and time must themselves read. A time missing,
not of that shape, or in any other zone withholds the morning reading, the
page and the adapter's journal quoting the Gateway's text exactly as it
gave it. Every execution time IBKR reports in the account on the
connection gets exactly the same check (the same shape, the same date and
time reading, the same zones, season-checked the same way), quoted as IBKR
gave it, and one that fails withholds too. Both the connection time and
the execution times seen are read afresh at each reconcile, so a Gateway
set right and reconnected is trusted again without restarting the
adapter. A fill journalled with a time that has no zone, or one
that cannot be read, cannot be placed against the close and withholds too.

**When it runs.** The Flex reader moves from 21:30 to each weekday morning
at 05:30, 06:30 and 07:30 New York, each before one of the data job's
firings. Until 09:00 New York on a later date than the close, a batch whose
proof is not yet written, is set aside or does not yet reach the midnight
waits for the reader's next firing rather than have its session withheld;
at or after 09:00, or at once when the proof lists an execution after the
close or no Flex ledger is configured, the session is withheld. The cash
ledger's own rules are unchanged (its last day is still read again by the
next statement), and a morning reading only covers more of it than an
evening one did.

**No unverified window.** From the close to the 8:20 p.m. cutoff and on to
midnight: the Trade Confirmation statement (the start of its last day being
the reading's own midnight, and the reader asking for it at least an hour
after that midnight). From midnight to the reading: IBKR's own execution
list, read with the reading under its one cutoff. Across any weekend or
holiday between them the same holds, since the statement must reach the
midnight of the reading's own day (a Monday reading of Friday's session
needs a statement ending Monday; one ending Sunday covers only to Sunday's
start and withholds). Every fill the adapter journalled is checked too, and
the holdings and cash are still compared with the previous close's book
adjusted by the fills (condition 2): a trade no list shows still changes
them.

**Orders.** Unchanged: the orders the engine releases at D's close are
released the morning of D+1, when the batch is delivered, and sent as DAY
limit orders for D+1, as before.

**What this does not cover.** For a reading the next morning, the residual
of the amendment of 2026-10-18 (a round trip by another client that IBKR's
API lists do not show this client) is covered from the close to midnight by
the Flex statement, which lists the account's executions whichever client
placed them; for a reading the same evening it stays as it was. A posting overnight (interest, a dividend) moves the cash
between the close and the morning reading; it is within the existing 1%
drift bound or withholds, as a posting between the close and an evening
reading did. A transfer IBKR posts between midnight and the morning reading
is in the reading's cash but dated after the close's day, which the cash
rules take the close's book to hold until midnight only: the next
reconciliation then finds the difference, pending until the reader covers
that day and then Degraded, as for a transfer posted late on a close's
evening (the amendment of 2026-10-21). The proof's `covered_until` assumes,
as the cash reader already does, that a Flex `dateTime` is New York time.

**What changes where.** The IBKR adapter (`loop.py`: the morning proof
replaces the same-date condition for a reading on a later date; the batch
waits for the proof until 09:00) and its Flex reader (`flex.py`: the
executions proof; `ti-flex@.timer`: the morning firings), and one secret,
`TI_IBKR_FLEX_TRADES_QUERY_ID`. The engine, its schemas and its rules are
unchanged: a snapshot stamped as of the close is the one the engine already
reads, and a withheld one is stamped as before. No RulesVersion change.

**Note (2026-10-28): IBKR's Eastern label does not follow daylight saving
time, so the Gateway's clock is checked instead.** On 2026-10-28 (New York
on EDT until 2026-11-01), IB Gateway 10.50 running with
`TZ=America/New_York`, reached through ibapi 10.51.01, gave the connection
time `20261028 09:49:19 EST` to an adapter that connected at 09:49:22 New
York time: the wall clock was New York's, the label was not. The season
check on the label described above ("an abbreviation or long name ... that
New York used at the date and time stated") therefore withheld every
morning reading in summer time, and an execution time labelled `EST` in
summer was read an hour late (`EST` is a fixed UTC-5 zone; `EDT` names no
zone at all and was refused). The intent is unchanged (fail closed unless
the Gateway's clock is New York time); the evidence is now the clock, not
the label:

- A connection or execution time's zone stands when it is a New York zone
  name (`US/Eastern`, `America/New_York`, `EST5EDT`) or an Eastern label
  (`EST`, `EDT`, `Eastern Standard Time`, `Eastern Daylight Time`), with no
  season check on the label; a local time New York skipped when the clocks
  went forward, a time not of the shape, or any other zone, withholds as
  before, and an execution reported at a skipped time is refused outright
  (the adapter stops rather than invent its instant).
- The connection time, read so, must be within 5 minutes of the adapter's
  own (NTP-synced) clock when the link's handshake completed (the time is
  recorded at the handshake, so a link Gateway restores with no new
  handshake is held to the same moment). A Gateway on a fixed `EST` all year
  is an hour off in summer, and a Gateway in another zone labelled `EST` is
  hours off: both withhold, the reason saying how far off and which way. In
  the hour repeated when daylight saving time ends, the reading within the
  tolerance is taken; with neither within it, the reading is withheld.
- The check holds only while New York is at the UTC offset it was at when
  the link connected: a Gateway on fixed EST matches New York's clock until
  the clocks go forward, so a link kept, or restored by Gateway (1101/1102)
  with no new handshake, across a change of New York's clocks is not
  trusted after it, and a morning reading on it is withheld until the link
  connects again.
- An execution time is not compared with the clock (it may be hours old):
  the connection's check is what shows the Gateway's clock, and so its
  executions' times, are New York's. While the link's check holds, an
  execution under any New York name or Eastern label is read on New York's
  clock. Until it holds (before the reconcile, after a failed check, or
  after New York's clocks changed), no reading of the Gateway's clock
  bounds the instant (a Gateway an hour slow in winter stamps a 16:30
  execution "15:30:00 EST", 20:30 UTC by any reading of its label, before
  the 21:00 UTC close), so the execution is stamped with the later of that
  reading and the adapter's own receipt time: nothing executes after the
  adapter hears of it, so the stamp is never earlier than the execution.
  That stamp is the one the same-day check, the journal (`filled_at`) and
  every later reading of the journal, on a link set right, compare with the
  close: a fill recorded on an unchecked link can never pass for one before
  the close. A same-day reading that lists such an execution names the
  Gateway's clock first as the cause. A tracker told nothing of the clock
  believes none (it stamps with the system clock's receipt time). In the
  hour repeated when daylight saving time ends, the later reading is taken
  (no session trades then, Sunday 01:00 to 02:00 New York).
- A Gateway up to the 5-minute tolerance slow passes its check, so a 16:02
  execution may be stamped 15:58: every at-or-after-close check on the
  Gateway's stamps (the same-day list and the journalled fills) takes one
  stamped within the tolerance before the close as at the close. When a
  run's business was recorded proves nothing of the stamps of the runs
  behind it: a fast Gateway's stamp on an unchecked link can be hours
  after the fill was recorded. So the journal check's walk back through the
  chain stops only after the newest run that either holds a broker
  snapshot the engine committed stamped as of a close whose reading ran
  this same check (the adapter marks every batch it records so,
  `journal_checked` in its delivery record): that reading stood only
  because the check, reading every run behind it, found no fill stamped
  from that close's window on, so every fill behind it is stamped before
  this close's window too; or was approved, no later than the close, with
  a starting book the owner stated (ADR 0027), the account at the
  approval, which every fill behind it is in. A snapshot an earlier adapter recorded carries no mark and
  bounds nothing, so the first walks after the change read to the chain's
  first run. A log the walk needs and cannot read withholds the reading,
  with any fills found before it; logs behind the bound may be archived.
  A log lost for good is passed by a fresh run approved with the starting
  book read from IBKR's statement. A same-day reading checks the
  journal's fills too, not only IBKR's re-read list: a fill journalled
  after the close on an earlier link (a fast Gateway's, before its check)
  is the stamp the engine applies on top of the close's book, though IBKR
  may now list the execution before the close. The reason names each fill
  and which side of the close it is, and says the journal keeps it, so the
  session stays withheld. The Flex
  proof's times are IBKR's statement times, not the Gateway's, and are
  compared with the close itself. The clock is compared only at the
  handshake: a Gateway whose clock jumps after a passed check stays trusted
  until the link connects again (an open residual).

What changes where: the IBKR adapter only (`loop.py`, `orders.py`,
`connection.py`, and `delivery.py`'s record, whose batches now carry
`journal_checked`; an earlier record is still read). The engine, its
schemas and its rules are unchanged; no RulesVersion change.

## Amendment (2026-11-21): Turtle and the LEAN backtest path are retired

Under [ADR 0029](0029-strategies-plug-in-through-one-interface-and-turtle-is-retired-to-history.md), Turtle is retired to history. Reconciliation stands for every
live strategy. Moot: the context's description of the Turtle reducer
(Campaign Units, `availableCash`, ADR 0005's simulator), and each clause
that says it does or does not apply to the Turtle reducer. ADR 0005, ADR
0010, ADR 0012 and ADR 0020, cited above, are retired and read as history.

## Amendment (2026-12-02): a commission is booked rounded once per order

**Evidence.** On 2026-12-01 the Traditional IRA's paper account filled 27
buy orders in 81 fills. Many partial fills carried sub-cent commissions,
from 0.000003 upward. The fills' commissions sum exactly to 42.967371.
Rounded fill by fill, half away from zero, they book 42.98; rounded order by
order they book 42.97. IBKR's TotalCashValue, reported to the cent, matched
42.97, and the fills' values, rounded fill by fill, matched IBKR exactly.
The book, rounding each fill's commission, expected a cent less cash than
IBKR showed, and the reconciliation reported a 0.01 unexplained increase
(classified pending-cash-read) that would have degraded the account once
the Flex reader covered the day. IBKR's commission minimum and ceiling
apply per order, and a fill's commission is its share of the order's (ADR
0013's model, which `internal/fills` applies per order).

**What the evidence shows, and what it does not.** Rounding once per order
reproduces IBKR's cash to the cent for 2026-12-01, which rounding fill by
fill does not; that is why it is the rule adopted. It is not proof of how
IBKR rounds. A second reading fits that day equally well: IBKR keeps each
commission's exact fraction and rounds only the cash total it reports, which
there gives the same 42.97. The two readings can part by a cent over many
orders, when the orders' sub-cent remainders add up past a half cent that
no single order's rounding reaches, or the reverse. What would tell them
apart is IBKR's own per-execution commission, `ibCommission` on a Flex
Trade Confirmation, a field the owner's saved trades query does not yet
include. Until a day separates them, a residual cent from that divergence
would show as a cash difference, classified pending-cash-read and then
unexplained like any other, never absorbed or passed silently.

**The booking rule.** "Any documented booking-rounding rule" (the decision,
"Explained means") is, for a fill:

- its value, the exact product of its quantity and its decimal price, is
  rounded to the cent, half away from zero, fill by fill (unchanged);
- its commission is rounded **once per order**: the exact commissions of the
  order's fills (by client order ID), summed, are rounded to the cent, half
  away from zero. The order's fills are booked in the order they were made,
  by their execution time to the second, and in the order applied within
  one second. Each fill books the order's rounded running total through it
  less the rounded running total before it. Each fill's cents are whole
  and, for a nonnegative commission, never negative; an order's fills
  together book its once-rounded total; and since a reconciliation counts
  the fills dated inside its window to the second, the fills of an order it
  counts are a run in that booking order, which books the difference of the
  rounded totals at the window's ends, the cents IBKR's cash moved by under
  this rule. A fill reported after one made later moves that later fill's
  cents, never the order's total. The cents depend only on the order's
  fills and the order they were applied in, so a replay or a resumed run
  that applies the same fills books the same cents.

Every cent remains accounted for and no tolerance is introduced: the
movement is derived from the identified fills and this declared rule, never
an arbitrary residual labelled rounding. No event, schema or recorded
result changes meaning: fills keep recording IBKR's exact commission, and
results journalled under the earlier rule stay as evidence. A journal
holding an order whose fills round differently fill by fill reconciles
differently, so the target-weight rules version moves to 1.32.0 (ADR 0016).
The IRA's buy budget is unchanged (ADR 0026, amendment of 2026-12-02).

## Amendment (2026-12-04): the costs the Flex reader records explain cash

**Evidence.** IBKR credits a cash account's broker interest once a month.
On 2026-12-04 the Traditional IRA's paper account showed the month's
interest credit, posted the day before, as a cash increase the book did not
hold. The Flex reader had recorded it in its costs ledger
(`interest-received`), and the morning reconciliation classified the
increase pending-cash-read. But a pending cash read was settled only by
transfers (amendment of 2026-10-21), and the engine never read the costs
ledger, so the increase would have become unexplained, and the account
Degraded on cash, once the reader covered the day: every month, on every
account whose book carries cash.

**Decision.** A cost the Flex reader journals (broker interest paid or
received, a fee, a commission adjustment: `account.cost`, version 1)
explains a cash difference to the cent, exactly as a transfer does. It
takes the transfers' path, with no parallel mechanism:

- **Delivery.** The engine reads the costs ledger beside the cash ledger
  (`costs.jsonl`) and journals each line not yet journalled in the run as
  an input, after the cash ledger's records and before the reader's status,
  each restatement as its own input under the reader's ID for it. A costs
  ledger with a line not as the reader writes it is refused whole, on its
  own, and said once; a refused costs ledger stops no transfer being
  delivered. The reader now writes its cash status after its costs, so a
  status saying a day is read, which the engine reads before both ledgers,
  is never journalled without that day's costs when the costs step
  completes. A costs step set aside, or a costs ledger the engine refuses,
  still lets the cash status say the day is read: the day is then covered
  without its costs, and a difference they would have explained goes
  Degraded (fail-closed).
- **Sign.** The amount counts as IBKR states it: money in positive, money
  out negative, whatever the kind. Interest received adds to the expected
  cash; interest paid, a fee or a commission charged takes from it; a
  refund adds.
- **Window.** A cost is applied to the expected cash alone, dated and
  windowed as a transfer: from the moment the book holds transfers until
  (a close's book holds the rest of its New York day) and before the
  observation. A cost dated before that moment is already in the book's
  cash and is not counted.
- **Restatements.** A cost IBKR restates counts at its latest value; a
  restatement to nothing is a reversal and counts as nothing. A pending
  difference that counted a cost at an earlier value is moved by the
  difference when the cost is restated; a restatement that dates the cost
  outside the difference's window leaves it worth nothing there, so the
  value it was counted at comes off. Only what was counted is taken off: a
  cost outside the window that the difference never counted adds nothing.
- **Commissions.** A commission posting whose transaction ID is a
  journalled fill's execution ID (any fill journalled in the run, not only
  one in the window), or a correction of the same execution, is
  that fill's own commission, which the fill already books (amendment of
  2026-12-02), and is not counted again: the reporter's rule for its cost
  totals. The reader's documented assumption stands, that Cash Transactions
  holds only commission adjustments under IBKR's own numeric IDs; an
  adjustment under a numeric ID is counted on top of the fill's commission,
  as the reporter counts it, until the first live statement is checked.
- **Pending cash reads.** A pending difference is settled by the transfers
  and costs journalled in its window since: explained to the cent, it is
  settled explained; a remainder still goes unexplained, Degraded on cash,
  once the reader covers its day or more than two sessions have closed.

What does not change: anything a cost does not explain is a difference
exactly as before; a cost in a currency other than the book's is
unverifiable, as a transfer is; a cost moves no holding and ends no close
snapshot's standing; a dividend the journal has not recorded remains a
difference (the reader parses dividends but does not write them). The IBKR
adapter's cash check after the close subtracts the same costs, at their
latest value, each rounded to the cent half away from zero before they are
added, and without a fill's own commission (matched, as the engine matches
it, against every fill the run has journalled and those still to be
delivered), with the transfers, before it applies its bound, so its
`cash_drift` and `unexplained_cash` agree with the engine.

A journal holding a cost input reconciles differently from one that cannot
read it, and 1.32.0 refuses the input, so the target-weight rules version
moves to 1.33.0 (ADR 0016).

### A cost dated by day alone (2026-12-04, a note to this amendment)

**Evidence.** IBKR dates broker interest and most fees by day alone, with no
time, and the Flex reader stamps such a posting at 00:00 New York on its day.
The window above treats anything stamped before the moment a book holds
transfers until as already in the book. A close's book holds the rest of its
day, so a cost of the close's day is rightly in it. But a book stamped at its
reading time during the day, a post-close reading withheld because its drift
exceeded the bound, or the starting book the owner states at an approval, was
read, as far as the evidence of 2026-12-04 shows, before IBKR's end-of-day
processing posted that day's interest (an inference, like the reader's New
York dating, not yet checked against a live statement), and yet
the cost, stamped at midnight, fell before it: it was skipped, and the next
reading found it as an unexplained cash increase: against the engine's book
(a withheld post-close reading) a false Degraded once the reader covered the
day; against a starting book, which only the adapter's bounded check after
the close compares with, false cash drift, or a halt beyond the bound.

**Decision.** A cost stamped at a New York midnight, the reader's stamp for a
posting dated by day alone, counts in a window from the start of the New York
day of the moment the book holds transfers until, not from that moment
itself. So:

- against a book stamped at its reading time on the cost's day, the cost
  counts after the book, whatever the time of the reading (IBKR posts the
  day's interest and fees after any reading during that day);
- against a book stamped at that day's close, nothing changes: the close's
  book holds the rest of its day, the window starts at the next midnight, and
  the cost is in the book;
- a cost IBKR timed, a cost dated by day alone on an earlier day, and every
  transfer keep the window as before. A transfer dated by day alone is placed
  by the reader itself against the approval (ADR 0027, amended 2026-10-18), which
  this note does not change.

The engine's reconciliation and pending cash reads, and the IBKR adapter's
cash check after the close, apply the same placement, so they still agree.
The rule fails closed: a cost IBKR timed at exactly midnight, which the
stamp cannot tell from one dated by day alone, would count after a same-day
reading-time book that already holds it, a false difference, never a missed
one. An approval stated after IBKR's end-of-day processing could likewise
already hold the day's interest. The engine never holds an approval's book
(it holds only account snapshots); the adapter's bounded check after the
close compares against it, so within that bound the difference is recorded as
cash drift and the close's reading is adopted, and beyond it the reading is
withheld and the engine, with no book, halts. Either way it shows, never
hides. The window's other end is unchanged: a cost dated by day alone on the
reading's own day would also fall inside a reading taken that day. The reader
never records it before that day ends (the saved statement query ends the
day before, or the last business day), so
this cannot arise today, and would fail closed if it did.

A journal holding such a cost against such a book reconciles differently
under 1.33.0, so the target-weight rules version moves to 1.34.0 (ADR 0016).

## Amendment (2026-12-05, owner decision): a same-evening reading's orders are retired, never sent

To the amendment of 2026-10-18 ("the reading after the close counts as the
close"). The owner decided on 2026-12-05 that orders go out only within
their session's regular hours (ADR 0026, amendment of 2026-12-05). A
reading after the close on the close's own New York date still stands for
the close when this ADR's conditions hold, and the engine still decides
from it; but any order that decision releases reaches the IBKR adapter's
sender after the close and is retired as session over, never sent. Where
the 2026-10-18 amendment and the documents built on it describe that
evening reading as one whose orders are sent the same evening, that is
superseded. An account trades from the next morning's reading (the
amendment of 2026-10-27, "Flex"), which is how both accounts run.

## Amendment (2026-12-12, owner decision): the Flex reader records dividends and withholding tax in a dividends file of their own

**Evidence.** A target-weight book that holds a stock is paid its dividends,
and a cash account such as the Traditional IRA has tax withheld from some of
them. Each reaches the account's cash as an IBKR Cash Transactions row the
Flex reader already parses (types "Dividends", "Payment In Lieu Of
Dividends" and "Withholding Tax") and, until now, did not write (the
amendment of 2026-12-04: "the reader parses dividends but does not write
them"). Nothing else records them, so every dividend day is a cash increase
the book does not hold, an unexplained difference that leaves the account
Degraded on cash and its buys stopped. Recording dividends in the costs
ledger was considered and rejected by the owner: a cost carries no symbol,
the engine, the reporter and the reader all refuse a cost kind they do not
know, and the reader is deployed on merge while the engine is installed by
hand, so the first dividend line would make the installed engine refuse the
whole costs ledger, the very incident this is meant to prevent.

**Decision.** The Flex reader records each dividend and withholding-tax row
in a **dividends file of its own** (`dividends.jsonl`, beside the cash and
costs ledgers), never in the costs ledger, which is unchanged. A record is
**the reader's own shape, not an engine event**: type `ibkr-flex.dividend`,
schema version 1, kind `dividend`, never ADR 0024's `market.corporate-action`.
It holds facts as IBKR states them, a row at a time, and so admits what ADR
0024's journalled dividend does not (a negative amount, a restatement to
zero, a symbol rather than an instrument ID, two rows at one instant on one
symbol). The amendment of 2026-12-31 below specifies the separate
engine input for these records. ADR 0024 still governs the backtest.

- **One record per IBKR row.** A dividend's credit and the tax withheld from
  it are two records, each carrying `symbol` (the ticker IBKR names, not
  ADR 0024's opaque `instrument_id`), the amount as IBKR states it
  (`cash_amount`: money in positive, money out negative, so a withholding is
  negative), its currency, when (`effective_at`, dated as the reader dates
  every posting, so a row IBKR dates by day alone is at that day's New York
  midnight) and IBKR's transaction ID, with `posting` saying which of the two
  rows it is (`dividend` or `withholding-tax`). Together the records of a day
  explain exactly its net cash change from dividends: their sum, to the cent.
  The reader never nets the rows itself.
- **ADR 0024's refusals apply to the journalled dividend, not to these
  records.** A dividend at or before the last applied to the instrument, and
  a dividend with nothing held, are refused by ADR 0024's reducer; a
  dividend and its withholding, or two dividends on one symbol and day,
  share one `effective_at` here by design. The amendment of 2026-12-31
  settles the four questions this left open.
- **A symbol the account does not hold** is recorded all the same, and the
  reader names it in what it says: the reader cannot see the book, and a
  payment for something not held is evidence for the reconciliation, never
  something to drop.
- **Re-reading** a statement records nothing new: the record's ID is IBKR's
  transaction ID, as for a transfer and a cost.
- **Reversals and corrections** use numbered restatements, the way costs do
  (amendment of 2026-12-04): a row IBKR states again with another amount,
  date, symbol or currency is recorded again as its restatement
  (`:restated:N`, with a note naming both values), never changed; the latest
  value counts, and a restatement to nothing is a reversal, so the posting
  then counts as nothing. A reversal IBKR posts as a row of its own, under
  its own transaction ID, is recorded as one more record, and the two net to
  zero by their sum.
- **A dividend dated before the New York day of the first run's approval**
  is not written: it belongs to the account before the book was stated, as a
  cost of that day is not.
- **Its own period, checked as the costs ledger's.** The dividends file keeps
  its own coverage (`dividends.jsonl.coverage.json`), checked as the cash and
  costs ledgers' are: its first reading must start on or before the first
  run's approval day, and each later one on or before the day after the last
  it covered; otherwise the reading is refused as a coverage gap, nothing
  written. So a switch turned on long after the approval day, or dividends
  set aside past the statement's window, are refused until a statement
  reaches back, never read with a hole.
- **A new row with no symbol** is handled by what it is. A new dividend or
  payment-in-lieu row with no symbol is refused: the reading raises a
  refusal naming its transaction ID, nothing is written, the dividends are
  set aside, and their period is kept, never marked covered. A new
  withholding row with no symbol (tax withheld on broker interest names no
  security) cannot be attributed to a symbol, so it is not written; its
  transaction ID is listed in the dividends status (`unattributed`) and said
  on every reading while it is in the statement, and the reading goes on
  with the other rows. Its cash is left the unexplained difference it is,
  bounded to that row, and the list empties when the row leaves the
  statement's window. The refusal rests on one assumption: a dividend always
  names its security, so a dividend with no symbol means the saved query
  does not export Symbol, and the withholding list cannot hide a dividend.
  If IBKR ever states a dividend with no symbol while the query already
  exports Symbol, the reading refuses on every run until the owner tells the
  developer. A restatement that cannot be written still sets the dividends
  aside.
- **The dividends step is its own**, after the costs and before the cash
  status, with its own status file: a refused dividends file, a coverage gap
  or no statement read sets aside the dividends alone, and never stops a
  transfer or a cost being recorded.

**Deploy order: behind a switch, off by default.** The installed engine
never reads the dividends file, and refuses nothing it does not read. The
reader writes the file, and its status, only when it is run with the
dividends switch on (`flex --dividends`). The switch stays off on the server
until an engine that reads the file is installed by hand (ADR 0019's
recovery, an engine fresh run). With it off the reader writes exactly what it
wrote before this amendment, byte for byte, in every file the installed
engine reads. Until the switch is on, a dividend remains a difference
exactly as the amendment of 2026-12-04 states.

What does not change: the costs ledger, its kinds and its readers; the cash
ledger; the engine, its reconciliation and the target-weight rules version
(no journal yet holds a dividend from the reader). The new input is
specified below.

## Amendment (2026-12-31, owner decision of 2026-12-17) — signed Flex dividend postings

**One input per IBKR row.** The engine shape is `account.dividend`, schema
version 1, from `ibkr-flex`. A dividend (including a payment in lieu) and
its withholding are separate signed postings. Once counting is enabled,
the day's change is simply the sum of the latest values of its rows in
the account currency, including a zero or negative total. The symbol needs
no mapping to an instrument. Cash counts even if the account no longer
holds that symbol. A posting affects cash alone.

**The recorded contract.** The payload is one UTF-8 JSON object with
exactly six fields, each present once, spelled as shown and never null.
Reject malformed text, including unpaired surrogate escapes, and any
trailing data.

- `posting` is `dividend` or `withholding-tax`. `symbol` and
  `transaction_id` are nonempty, unpadded strings from the row.
  The transaction ID cannot contain `:restated:`.
- `amount` is the signed JSON number from `cash_amount`. `currency` is
  three uppercase ASCII letters. The sign comes from the row. A valid
  currency code authorizes no currency conversion.
- `as_of` preserves `effective_at`. It is a nonzero RFC 3339 timestamp
  with a valid offset and at most nine fractional digits. The envelope's
  event time must name that same instant.
- The first ID is `ibkr-flex:<transaction_id>` and its amount is nonzero.
  Append `:restated:N` for a correction, with N a positive decimal integer
  starting at 1, without leading zeros. Each successive correction replaces
  that row's value. An explicit zero reverses it. Decoding checks the ID
  spelling and binding. Checking the sequence requires a history of
  accepted rows and belongs to the counting change.

**Precision.** Both Go decoders require the exact rational value of the
number token to equal the shortest round-trip decimal of its finite
float64 value. Refuse an unparseable value or any loss of precision,
including underflow to zero. This admits fractional cents and equivalent
spellings such as `1.00` and `1e0`. The handler also checks that the
amount fits a signed 64-bit count of cents under the existing rounding
rule. Before delivery, check the Python writer's conversion from the
statement decimal to float. A file cannot reveal digits lost before it
was written. Verify precision against the first real Flex dividend row
at installation.

**Built, disconnected and still refused.** In slice 1 both Boost and
Momentum strictly decode the input on dispatch and refuse it even if
valid. Both leave the gate untouched, emit no refusal mark and count no
cash. The normal approval checks still apply. No production path
reads the file or delivers these inputs. The switch stays off.

Under ADR 0016 neither rules version moves in slice 1. The diagnostic
changes, but durable groups and decisions are byte-identical. Batch replay
still stops at the dividend. With the same rules, shadow replay of a
synthetic log containing one still fails for an unmatched refusal.
Slice 2 must bump both versions when it first accepts dividends. An
overflowing correction must never leave the old figure available as a
complete explanation of either a direct or a pending cash difference.
Follow the full [Boost rules-change installation procedure](../manual/restart.md#what-the-approval-says)
for that upgrade.

## Amendment (2026-12-14, owner decision): an incomplete start-up or reconnect read waits and retries when no order is due

**Status: accepted by the owner on 2026-12-14; an owner decision.** The owner ratified it as
proposed. A 30-minute alert and a 6-hour stop were considered and not chosen. It is the
counterpart of the same-dated amendment in
[ADR 0025](0025-live-brokerage-is-an-ibkr-adapter-not-lean.md).

To the amendment of 2026-10-18 (the reading after the close counts as the
close), which says that the reconciliation of a start or a reconnect is
"tried again at most three times in a row, as the batch's reading is, and
then the adapter stops for a person rather than hold the day's stream behind
it in silence."

**Why.** The stop needs a person to restart the adapter, and the restart
window in the server runbook (D15) can cost a whole session: the weekend
outage of 2026-12-12 was such a case. The concern the stop answered, holding
the stream "in silence", is answered instead by a page, below.

**The change, for one case only.** When no order is due, a start-up or
reconnect read whose positions or cash IBKR does not give no longer stops the
adapter after three tries. The adapter keeps its link, sends nothing, and
reads again with a back-off of 1, 5 and 15 minutes, then every 30 minutes. It
pages once through the existing alert path when the read has stayed
incomplete for 60 minutes, or at once when a delivery is waiting for it, and
not on every try.

**What does not change.** The reconciliation is classified as above, and it
fails closed: nothing reaches the engine, and no market data is sent, before a
complete, reconciled read. An unavailable balance is not zero, and a read
missing its positions or cash is never read as an empty book or a zero
balance. When an order is due, the adapter stops for a person as today.

**Effect on earlier text.** This supersedes the "at most three
times in a row ... stops for a person" sentence of the 2026-10-18 amendment
for the case of no order due only, and ADR 0025's amendment of the same date
is superseded to the same extent. The earlier text is not edited, so the
evidence stays.

**Clarifications (2026-12-14, supervisor, within the ratified policy).** These
explain the ratified text above; they do not change it.

1. **Order due.** "Order due" is at least as broad as condition 1 of the
   2026-10-18 amendment. An order is due when any of these holds: an order
   is working or pending at IBKR for the account, from any client,
   cancel-pending included (PendingSubmit, PreSubmitted and PendingCancel
   count), in the account read or in the last open-order list IBKR returned;
   the adapter sent an order that is not yet acknowledged or terminal; the
   adapter holds a released decision it has not sent; or the engine
   committed an input whose reply the adapter does not hold, since that reply
   may carry a released order. Anything the adapter cannot tell about
   whether any of these four conditions holds counts as an order due,
   including an open-order list not completed, its own sent orders, held
   replies or unsent released decisions unreadable, or not knowing which
   inputs the engine committed. Whenever an order is due under this item,
   the 2026-10-18 rule applies: the read is tried at most three times in a
   row, then the adapter stops for a person. Positions or cash missing from
   the account read do not by themselves make an order due.
2. **A waiting delivery is not an order due.** A delivery (market data or
   inputs waiting for the engine) is not an order, and it already waits for
   a complete, reconciled read under the fail-closed rule, so the adapter
   keeps retrying and pages at once. Only the engine decides whether a
   delivery releases an order, and it sees the delivery only after a
   complete, reconciled read, so the adapter does not guess (from the
   calendar or anything else) whether it would. Instead item 1 is judged
   afresh at every read, from what the adapter then holds and IBKR then
   shows; whenever item 1 holds, the adapter stops for a person after three
   tries. An order the delivery releases after the complete read is sent
   under the ordinary sender rules.
3. **Episode.** An episode starts at the first incomplete start-up or
   reconnect read and ends at a complete, reconciled read. Its start time and
   what it has paged are kept on disk, so they survive reconnects and adapter
   restarts. There are two pages, and neither cancels the other:
   - **The 60-minute page** is sent at most once per episode.
   - **A waiting-delivery page** is sent at once whenever a delivery starts
     waiting behind the read, whether or not the 60-minute page has been
     sent, once for each waiting delivery.
4. **The episode record.** The record on disk follows these rules, each
   failing toward a page:
   - A missing, partly written or unreadable record is treated as a new
     episode that has not paged, starting no later than now, so it pages.
   - The record is written atomically (written whole, then put in place),
     and a page is marked sent only after the alert path has accepted it, so
     a crash between the two sends the page again rather than never.
   - The record is cleared when the read completes and is reconciled, and
     when the adapter stops for a person, so a later start never resumes an
     old episode that has already paged.
   - A wall-clock step back never extends the 60 minutes beyond the
     record's start: the adapter pages when either the wall clock or the
     time it has itself measured since the start says 60 minutes have
     passed.
5. **Restore deadline and healer.** The 2026-10-31 (restore deadline) and
   2026-11-01 (bounded Gateway healer) amendments of [ADR 0025](0025-live-brokerage-is-an-ibkr-adapter-not-lean.md) apply unchanged
   during the wait. A connectivity loss (1100/2110) not restored by its
   deadline closes the adapter with exit 3; the healer then restarts the
   Gateway and starts that failed adapter again, under its bounds. The
   restarted adapter resumes the same episode. The healer acts only on a
   failed adapter, so a Gateway that stays connected but never gives
   positions or cash is not restarted automatically; the page is the remedy.
6. Not yet built; until it is installed, the adapter stops after three tries
   as the 2026-10-18 amendment says.

## Amendment (2026-12-15, owner decision): a reading after the next open can stand for the close

**Status: accepted by the owner on 2026-12-15; not built yet.** Nothing
changes until it is built and installed.

To condition 4 of the amendment of 2026-10-27 ("Flex"), "The reading is
before the next session's open", and to the amendment of 2026-10-18, where it
says the reading is taken "before the next open". The same-dated amendment of
[ADR 0026](0026-target-weight-strategies-decide-targets-and-limits-are-checked-outside-them.md)
decides that, for every account, a reading taken after that open still
stands for the close when all five conditions it lists hold. The rule is
stated there once, and that text governs. It supersedes those two statements
for that case only; every other condition of this ADR stays, and the
earlier text is not edited.

## Amendment (2026-12-15, owner decision): a margin-alarm sale withheld as stale waits for a snapshot read at or after the alarm's reading

**Status: accepted by the owner on 2026-12-15; built in rules version
1.40.0.** Nothing changes on the server until an engine with those rules is
installed.

To reading 1 of the amendment of 2026-10-17, "Retry", which says that "while
the condition that produced the withheld sale is still in force, the next
latest snapshot that is readable, fresh and strictly positive re-evaluates
the sale."

**Decision.** A margin-alarm sale withheld as stale
(`stale-broker-snapshot`) is released only from a full broker snapshot read
at or after the reading that raised the alarm.

The rule can only delay a sale: it adds one condition to that retry and
removes none. It supersedes, for a margin-alarm sale withheld as stale only,
the statement in the note of 2026-12-15 in
[ADR 0026](0026-target-weight-strategies-decide-targets-and-limits-are-checked-outside-them.md)
("Order") that a snapshot read before the latest margin reading also decides
a withheld sale again, "with no condition on when the alarm's own evidence
was read". Everything else in reading 1 and in that note stays, and the
earlier text is not edited.

**Build choice, not part of the owner's wording.** The decision speaks of
the reading that raised the alarm. When a full broker snapshot raised it,
that snapshot's read time is the alarm's time: its `read_at`, or its `as_of`
where it states none.

**Note (2026-12-25, ratified by the supervisor under the owner's standing
permission for stricter, alert-only notes): no incident sale beside any
listed sell.** From Boost rules 1.49.0:

1. When an incident's or a kill-switch engagement's sale back to 98% would
   be decided, and the broker snapshot it is decided from lists any working,
   pending or cancel-pending sell of that instrument, whoever placed it and
   whether or not the risk gate released or recognises it, the engine decides
   **no sale**. This check comes before every sizing check (flat, short,
   unmarked, net liquidation or mark not strictly positive, nothing to sell),
   so a listed sell always withholds. It comes after the checks that the
   snapshot can be read and is fresh: a snapshot whose open orders cannot be
   read lists nothing, one whose holding or net liquidation cannot be read is
   already withheld as an attempt with an urgent page, and a stale snapshot
   is not decided from at all; each keeps its own reason.
2. That withhold (`unknown-working-sell`) spends the incident's one attempt
   (this ADR's one-attempt rule) and pages urgently: CONTAINMENT REQUIRED,
   naming the instrument and the listed sell quantity, with the advice to
   check IBKR and decide by hand. This holds even where earlier rules sent no
   page (the flat and short cases): one more page, never one less.
3. The spent attempt stays spent across every restart: same-rules resume,
   recovery fresh run, and first run carrying the incident. No later
   automatic attempt happens after the listing clears; the way on is the
   owner, by this ADR's one-attempt rule. That is intended, not a gap. An
   engagement's spent attempt does not spend an incident that follows it:
   that tag decides once from its own latest snapshot.
4. Out of scope: a sale already sent before a restart is not recalled by
   this rule. Its delivery or stop is the adapter's, as before.

The margin alarm's own sale with the switch off is unchanged (ADR 0026,
point 4), and a released sell that the snapshot does not list yet is still
netted. The rule only withholds, so it is stricter.

### Note (2026-12-25, #1739): a fresh run's approval reads every reconciliation group whole

**Status.** Fail-closed note, ratified by the supervisor under the
standing permission of 2026-12-16 (stricter notes). It narrows point 6 of
the amendment of 2026-10-21 ("a journalled deposit or withdrawal explains
the cash difference"); that text is not edited.

A fresh run's approval, in `operator approve` and at the engine's start,
reads the pending cash difference from the approved log only through
whole groups. A group is one committed input and the decisions recorded
after it whose causation is that input. Three shapes hold a
reconciliation result: (i) an `account.reconciliation` input, with any
settlements of earlier pending differences first and then exactly one
result of its own, naming the input and its reconciliation ID; (ii) a
broker snapshot read under the settled-cash rule without settled cash,
whose own result is named `snapshot-cash:` and the snapshot's ID, is
never pending, and never shares its group with a shape (iii) result, with
settlements allowed before it under the same rules; (iii) a broker
snapshot whose holdings check records a result named `close-snapshot:`
and its anchor, with no settlement and never pending.

The approval is refused, **whether or not it states the starting book**,
when any such group fails: a reconciliation with no result of its own or
more than one; a result outside its group (causation, account, result ID,
input or reconciliation ID); a `snapshot-cash:` result whose snapshot
states settled cash, or that is pending, or that shares its group with a
`close-snapshot:` result; a settlement without its group's own result,
after it, in the same group as its pending, not later in time than the
original pending reading (for a repeat too, the family's original), not
`explained` or `unexplained`, or naming no open
earlier pending in this log; a repeat that names no open original, or a
family not settled as one in the same group; an input of another type
under the latest snapshot's paired ID (the snapshot ID with its final
`:account.snapshot` replaced by `:account.reconciliation`), which is no
group but a log whose IDs and types disagree, so it is never read as cash
evidence; or an input that must be read and cannot be read at its
recorded version (ADR 0015). Point 6's
rule that a stated book supersedes a pending difference still holds when
every group is whole: a broken group means the log's record cannot be
trusted for the latch, the incident or the scope either, so a book stated
beside it does not make it safe. The refusal is for a person: keep the
log and the adapter's pending input unchanged; no built route exists.

This is read-back of recorded state (ADR 0027), never recomputation: the
check does not verify that a settlement's evidence (the anchor, the Flex
coverage, the transfers, the session count) would decide the same way.
That rule is deliberately left to a later note. No engine decision,
emission or replay byte changes, so the rules version does not change.

### Note (2026-12-26, owner decision): a fill's own commission covers the restart chain's fills

**Status.** Owner's yes of 2026-12-26 (it loosens a false stop, so it is
not a stricter note the supervisor may ratify). It clarifies the
"Commissions" point of the amendment of 2026-12-04; that text is not
edited.

**Evidence.** IBKR can post a fill's commission a day after the fill, under
the execution's ID or a correction of it. When the fill was journalled by an
earlier run of the restart chain (ADR 0027), the IBKR adapter's cash check
after the close matched the posting only against this run's fills and those
still to be delivered. It found no fill for it and counted it as a cost on
top of the commission the fill already books, or the basis's cash already
holds: a false difference of the commission in both the daily drift and the
unexplained cash.

**Decision.** In the "Commissions" point, "a journalled fill" means a fill
journalled in the run *or in an earlier run of its restart chain*. The
adapter's cash check after the close matches a commission posting against
one set of fills, used for both comparisons: every fill this run has
journalled, those still to be delivered, and the fills of both its bases
(the previous close and the last explained cash), an earlier run's among
them. Each window's own fills alone move its cash, as before. A posting
that names no fill in the set still counts as a cost.

What this note does not do, both failing closed (a false difference of the
commission; where the engine compares cash to the cent it is an unexplained
cash difference, Degraded on cash, for a person to explain):

- **A fill before both bases.** An earlier run's fill stamped before both
  bases' cutoffs is in neither basis's fills, so the adapter does not match
  a late posting of its commission; it is still counted as a cost.
- **The engine after a fresh run.** A fresh run does not replay the earlier
  run's log, so the engine's matching (`reconcile.fillCommissions`) sees
  only the fills its own run has journalled. After a fresh run, a late
  posting for an earlier run's fill, dated after the engine's book, is a
  cost to the engine's reconciliation while the adapter does not count it,
  so the two figures can differ by that commission. The amendment's
  statement that the adapter's `cash_drift` and `unexplained_cash` agree
  with the engine holds except in this case.

No engine decision, emission or replay byte changes, so the rules version
does not change.

### Note (2027-01-01): a discarded cost or dividend batch holds coverage back

**Status.** Ratified by the supervisor under the standing permission of
2026-12-16 for stricter notes. This adds to the amendments of 2026-12-04
(costs) and 2026-12-12 (dividends). This clarification loosens no check.

**Clarification (2027-01-01).** A late posting or a restatement can fall
on a day that Flex already covered. Any refusal that discards the batch
holds coverage back for the affected costs or dividends ledger, including
withholding tax. This includes a coverage gap, a malformed statement
period and a refusal while validating a pending posting for an inexact
amount, a reserved transaction ID or a missing required symbol. A new
cost whose transaction ID contains `restated` is checked before a new row
of amount 0 is skipped, and a new dividend with no symbol before both that
skip and the skip of a row dated before the approval day. Each is refused
whatever its amount. A new cost dated before the approval day is skipped
before that check and never written, so the costs rule covers the new
costs the reader would write and every correction of a recorded cost. The costs rule is wider than the engine's
`FlexCostID` split so that no new cost record, first or corrected, can be
one the engine refuses; recorded lines are read as before. A new
withholding without a symbol remains unattributed only if its amount is
exact. A malformed amount still refuses the whole statement.

Each affected ledger keeps the earlier of its previous `covered_to` and
the day before its earliest discarded posting, by New York date. This
includes valid new or changed rows discarded with the refusal. A later
statement must start no later than the day after the reduced bound or
the existing coverage gap check refuses it. The check tests the period.
It does not catch a later statement that omits the refused row.
Catching that would need the reader to remember the refused
transaction IDs, which is left to a later owner decision.

If the day is unknown, has no representable predecessor or the reader
cannot save the reduced coverage, it removes stale coverage and refuses
the reading. With no coverage, the first reading must reach the approval
day. That fallback can miss a restatement dated before approval. No
ledger entry changes. The last accepted value still counts and there
is no new way to clear a refusal.

**Clarification (2027-01-02).** Ratified by the supervisor under the same
standing permission; it only refuses more and loosens no check. It adds to
the clarification above, whose text stands. A new dividend without a
symbol is refused whatever its amount or day, even before the approval
day. For other new costs, dividends and withholdings dated before the
approval day, the reader skips the row before checking for a reserved ID.
From the approval day on, the reader refuses a new cost whose transaction
ID contains `restated`, or a new dividend or withholding whose ID contains
`:restated:`, even at zero. The check comes before skipping a zero or
listing a withholding as unattributed. For a new withholding without a
symbol in this period, an ordinary ID and an exact amount (including
zero) mean the reader lists the ID as unattributed on every successful
dividends reading that includes it. The reader never writes a withholding
without a symbol. When a refusal discards a correction, the correction
counts on its newly reported day for the coverage bound above.

**Clarification (2027-01-02, an unreadable ledger).** Ratified by the supervisor under the same standing
permission; it only refuses more and loosens no check. It adds to the clarifications above, whose text stands.
When the costs or dividends coverage file was read but that ledger cannot be read, the reader refuses the step,
writes no ledger entry and reduces no coverage from the statement's rows. If the day after the file's
`covered_to` is earlier than the approval day, the reader leaves the coverage file as it is; otherwise it
removes it as above. After such a refusal, the day the next statement must start on or before is never later
than it would be after removal, and never later than the day after the `covered_to` last written. A coverage
file that cannot be read, for any reason, is still removed: the reader neither keeps nor replaces a bound it
did not read, so an earlier hold is then lost and the next reading must reach the approval day. Without the
ledger the reader cannot see a correction that the refused batch moved to a day on or before the kept
`covered_to`, so the next reading need not reach back to it. Removal misses it as well, as the fallback above
can miss a restatement dated before approval.
