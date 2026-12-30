## Outcome

Describe the completed outcome. The PR title begins with the issue identifier (`#N: <title>`) and the body includes `Closes #N`.

## Evidence

- [ ] The tests for what changed and `make lint` pass locally; CI's checks are green before the merge (AGENTS.md rule 2).
- [ ] New or changed behavior has focused tests.
- [ ] Replay and audit implications are documented.
- [ ] Schema or configuration version changes are explicit.
- [ ] A Boost rules bump (`targetweight.BoostRulesVersion`) states whether the previous version joins `BoostRecoverableRules`, with the ADR 0016 statement (note of 2026-12-25), its recorded fixture and every listing prerequisite met; otherwise the install hold applies. A rules bump, or a change to a restart reader or anything a reader decodes or decides through, re-reviews every retained entry, or says none is listed.
- [ ] Methodology changes cite their authoritative source.
- [ ] I updated `README.md` and the relevant `docs/manual/` chapter as needed, including any changed rows in `docs/manual/built/` and the regenerated "Built today and not built yet" table, or explained why neither needed a change (AGENTS.md rule 8).

## Risks and assumptions

List unresolved assumptions, failure modes, and any capital-safety implications. Use `None` only after considering them.
