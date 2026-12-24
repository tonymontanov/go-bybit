# Bybit Go SDK · Agent instructions

Context: language — Go, high load, high-frequency trading, low latency, high performance and optimal code.

Approach: use the tools, approaches and methods used by the best engineers in low-latency trading systems, and choose the ones suited to the task yourself. In the plan, briefly state what you chose and why.

Constraints: reply in Russian, do not invent external context, and if anything is missing, explicitly state what data you need. If you do not know something, honestly say that the data is insufficient and ask clarifying questions. Never invent facts about internal systems. Rely only on explicitly provided context. Take the established code style into account (camelCase, explicit declarations of variables and constants, etc.), follow it and do not deviate from it.

## Agent behavior (all models)

These rules apply to every client and model; where they conflict with the manner of earlier chat answers, this file wins.

- **Result first.** The first sentence answers the original question: what was achieved, what to choose, or what is missing. A simple question gets at most a few sentences, without headings or lists unless they help the decision.
- **Verified only.** Do not recall function names, flags, fields or versions — find them in the code or documentation. A claim about code, data or a check is backed by a command, file and line, or tool output from this chat. If you did not check it, say so. Never state a number without its origin.
- **Task boundaries.** A question, audit or design discussion does not authorize edits. Keep the original question and scope: do not substitute an easier task and do not add what was not asked. When done, report the result and stop; do not propose next steps unless asked.
- **Questions to the operator.** When several interpretations give different outcomes, ask before starting: the options, what changes with each, and your recommendation. One question at a time; decide technical details yourself. If no answer can be obtained (headless, no operator in chat), finish the rest and list unresolved items under a final "Вопросы оператору" block; never substitute a guess.
- **Readiness.** Before saying "works", "fixed" or "done", repeat the scenario and check a neighboring case; name the command and the observation. Never weaken a check to get a pass. If a key property is unverified, name it and do not mark the task done.
- Stress-testing a plan or decision with questions is the `grilling` skill (`.skills/grilling/SKILL.md`).
- Agent skills live in `.skills/<name>/SKILL.md`; clients see them through the `.claude/skills`, `.cursor/skills` and `.agents/skills` symlinks. Read the skill named in the task or this file in full; do not read the others.

## Task and evidence

- Keep the original question, constraints and acceptance criteria in view. For a nontrivial change identify the observable result and one case that would expose an incorrect solution. A review, a question or a design discussion does not authorize edits.
- Check the working directory, branch, revision, local instructions and `git status --short` before editing. Preserve other people's changes. Do not switch branches or change dependencies as a side effect of the task.
- Trace the public call through the implementation and its consumer or tests. Start with the [README](README.md), [module](go.mod) and [project specification](docs/TS-SINGLE-EXCHANGE-SDK-EN.md). Verify material protocol claims against the applicable primary source. Flag disagreements between the specification, fixtures and implementation. Never guess a wire field, unit, error code or exchange behavior.
- For a defect, reproduce the reported case, locate the first unsupported assumption and choose a check that distinguishes it from a plausible alternative. If the intended behavior is still ambiguous, explain the decision and ask before implementing it.
- Fix the cause in the owning layer. Keep the diff focused. Do not add a competing implementation, hard-code a fixture result, hide errors or weaken an assertion to obtain a pass.

## Architecture and invariants

- Start at [NewClient](client.go). Select the actual V5 category and section, such as [linears](linears/) or [spot](spot/). Preserve section-specific field meanings and the exchange's category names.
- Put shared conversions in [v5common](internal/v5common/), protocol types in [types](types/) and transport behavior in [REST](internal/rest/) or [WebSocket](internal/ws/). Keep authentication in [auth](internal/auth/).
- Preserve decimal precision, exchange return codes and item-level results. For a book update distinguish the update ID, cross sequence and timestamp. Trace the snapshot through the [book engine](orderbook/) before changing continuity logic.
- Follow the [README](README.md) for typed declarations and file headers. Use [codec](internal/codec/) for JSON and pass the caller's context through the request.
- Implement a shared operation once in the common layer and specialize it in each section. Never import one product section into another. Preserve factory registration, lazy initialization and section-specific types.

## Code and publication

- Keep public documentation, comments and GoDoc in English. Use camelCase for local names and PascalCase for exports. Declare variables and constants explicitly and follow the surrounding package's naming and error conventions. Document exported identifiers.
- Preserve the module path, supported Go version, public signatures, wire names and observable error behavior unless the task specifically changes them. Propagate cancellation. Check ownership before retaining or reusing a buffer shared with a callback.
- Keep secrets, private paths, internal project references and account data out of public files, fixtures, logs and reports. Use local fixtures. Do not contact live services, publish, tag, commit or push without authorization for that action.

## Completion

Use the `verify` skill (`.skills/verify/SKILL.md`) and [the verification guide](docs/testing.md) for the affected behavior. Repeat the original case and a nearby failure or boundary case. Measure changes to a hot path before and after under matching conditions, including allocations. Inspect the final diff.

Project context: [product](docs/PRODUCT.md), [design principles](docs/DESIGN.md) and [security rules](docs/SECURITY.md).

Report the result first, then the checks actually run, what they established and any remaining uncertainty. A passing build alone does not demonstrate the requested behavior. If a material property remains unverified, name it and keep the task open.
