# Design Spec: Combo Routing Strategies

## Status

implemented

## Overview

The combo router currently supports `fallback`, `round-robin`, `sticky`, `capacity`, and `fusion`. That set cannot express several routing ideas borrowed from OmniRoute: random selection, load-aware selection, last-known-good affinity, or prompt-size-aware model fit.

This spec adds a bounded subset that is implementable with the data 9router-go already holds. It deliberately excludes strategies that require durable quota snapshots, per-target weights, or request-rewriting pipelines.

## Goals

- Make every advertised combo strategy change which upstream serves a request.
- Preserve the existing strategy behavior and combo storage format.
- Keep all new routing state in memory; no database migration.
- Keep combo ordering decisions testable as pure functions.

## Strategies

| Strategy | Behavior |
|---|---|
| `fallback` / `priority` | Stable configured order. |
| `round-robin` | Existing per-combo rotation. |
| `sticky` | Existing legacy rotation with a consecutive-use limit. |
| `capacity` | Existing >200K context promotion. |
| `random` | Deduplicate entries, then uniform shuffle. |
| `strict-random` | Uniform shuffle without deduplication. |
| `least-used` | Lowest current in-flight count, then lowest total attempts, then configured order. |
| `p2c` | Sample two entries; put the one with lower in-flight/attempt load first. |
| `lkgp` | Put the combo's last successful entry first while it is still present. |
| `context-optimized` | Put the smallest context window that fits the estimated prompt first; unknown windows next; too-small windows last. |
| `fusion` | Existing panel and judge flow. |

## State

`ChatHandler` owns a `comboRuntime`:

- `inflight[combo][entry]` increments while an entry attempt is running.
- `attempts[combo][entry]` counts entry attempts.
- `lastGood[combo]` records the last entry that returned a successful upstream response and is cleared when that entry fails.

The state is process-local. A restart resets it, matching the existing in-memory sticky rotation. The persisted `stickyState` remains for backward compatibility.

## Prompt Size

`context-optimized` estimates prompt tokens as `len(request body) / 4`, with a floor of 1. It compares that estimate with `providers.GetModelTokenLimitsFor(provider, model)`. An unmeasured entry never displaces a measured adequate one.

## Exclusions

- `weighted` needs per-target weights, which the current string-array `models` format cannot carry.
- `headroom`, `quota-weighted`, `reset-window`, `reset-aware`, and `expiry-first` need durable quota snapshots. The existing quota tracker serves live dashboard requests only.
- `cost-optimized` needs pricing coverage the repository does not have.
- `auto` needs a larger scoring engine than local signals justify.
- `pipeline`, `context-relay`, and `cache-optimized` change request semantics; they need separate designs.

## Testing

- Unit tests for each ranking function: entry-set preservation, no caller-slice mutation, single-entry handling, deterministic RNG behavior.
- `newComboRig` live tests proving the selected mock upstream changes for `least-used`, `p2c`, `lkgp`, `random`, and `context-optimized`.
- Dashboard parity test that the UI option list and the server whitelist contain the same strategy names.
