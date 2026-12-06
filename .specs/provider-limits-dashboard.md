---
title: provider-limits-dashboard
status: done
date: 2026-12-06
---

## Objective
- Move the Provider Limits card out of Proxy Routing into its own provider detail tab, ordered Connections, Capabilities, Available Models, Provider Limits, Proxy Routing.
- Show live usage for each configured budget: requests in the sliding minute (RPM), requests today (RPD), and tokens today, each with a used/limit percentage.
- Keep the existing limit inputs and their persistence contract unchanged.

## Constraints & Edge Cases
- Counters are process-local and in-memory; a restart clears them. The card says so rather than implying persistence.
- Usage is only accumulated for a dimension that has a positive limit, matching the enforcement path. A provider with no limits shows configured zeros and creates no limiter bucket when read.
- An unlimited dimension renders its count with no bar and no percentage: there is no ceiling to divide by.
- The dashboard must read the limiter of the same `chat.ChatHandler` instance the engine enforces with. A second handler would always report zero. When it is not wired, the endpoint reports `live: false` and the card labels the counters unavailable.
- Aliases resolve to the canonical provider, so a limit stored under `antigravity` is visible at `ag`.
- Reading usage must never mutate the limiter: no bucket creation, no timestamp append.
- Percentages clamp to 0..100; day counters report zero when the stored day key is not the current UTC day, matching the rollover `Allow` applies.

## Execution Checklist
- [x] Add `SubjectUsage` and a read-only `Usage(keyID, now)` to the limiter.
- [x] Add `ProviderLimitSnapshot` to the chat handler, alias-aware and nil-safe.
- [x] Add `GET /api/dashboard/providers/{id}/limits` returning limits, usage, percent, resetAt, and live.
- [x] Return the chat handler from `SetupRoutes` and wire it into the dashboard handler.
- [x] Extract `renderProviderLimitsCard`, add the `dt-limits` tab between Available Models and Proxy Routing, and render live rows with percentages.
- [x] Fetch the snapshot on tab open, on render when the tab is active, and on Refresh.
- [x] Tests: limiter snapshot invariants, chat snapshot, endpoint shape, tab placement and order.
