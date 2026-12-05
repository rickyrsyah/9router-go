# Design Spec: Guarded Model Testing and Token/Day Limits

## Status

implemented

## Overview

"Test All Models" currently drives one dashboard request per model. The browser receives a response for every probe, so a slow or rate-limited provider produces a stream of per-model failures, and the client cannot tell "the provider is throttled" from "the model ids are dead."

This spec adds one guarded batch endpoint response, plus per-key token/day protection and pacing. It also adds a token/day limit alongside the existing RPM and RPD limits.

## Response Contract

The batch endpoint returns one final JSON payload. It does not stream per-model results.

| Condition | HTTP status |
|---|---|
| At least one model returned `ok:true` | `200` |
| No model succeeded; every observed failure is transient (`429`, `5xx`, timeout, transport) | `429` |
| No model succeeded; the token/day or RPM budget aborted the run | `429` |
| No model succeeded; at least one failure is a permanent model rejection (`4xx` except `429`) | `502` |

A `429` response carries `Retry-After`. The JSON body is returned on both success and error statuses so the dashboard can paint per-model results and auto-disable decisions.

## Quorum

`successQuorum` controls early stop. The dashboard sends `1`, meaning:

- Stop scheduling as soon as one model passes.
- If no model passes, test every candidate.
- Return only after one of those terminal conditions, or after a rate-limit/budget abort.

Skipped models are reported in `summary.skipped`; they are not failures and must not be auto-disabled.

## Pacing

Each probe start passes through a shared schedule:

- `delayMs` sets the minimum gap between starts.
- When the active API key has `maxRpm`, the effective interval is at least `60s / maxRpm`.
- On HTTP 429 the batch observes `Retry-After`. If the run cannot continue, it aborts remaining probes with `abortedReason: "rate_limited"`.

## Token/Day Limit

`apiKeys` gains `maxTokensPerDay`, alongside `maxRpm` and `maxRpd`.

- The auth middleware checks the daily token budget before serving a request.
- Completed usage is charged back to the limiter after `logUsage` computes token counts.
- The counter resets on UTC day rollover.
- Over-budget requests return `429` with `Retry-After` until the next UTC midnight.
- The counter is in memory, like RPM/RPD, so a restart clears it. Concurrent in-flight requests may overshoot by their own token counts.

## Testing

- Batch tests for `200` on one success, `429` on all-transient failure, `502` on permanent failure, and `429` on token-budget abort.
- Scheduler tests for `delayMs` and the `60s / maxRpm` floor.
- Limiter tests for charging tokens and rejecting the next request after the daily cap.
- Dashboard test that Test All Models calls the batch endpoint with `successQuorum:1` and parses an error body.
