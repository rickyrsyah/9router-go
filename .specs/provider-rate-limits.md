---
title: provider-rate-limits
status: done
date: 2026-12-06
---

## Objective
- Let an operator set `maxRpm`, `maxRpd`, and `maxTokensPerDay` for each provider.
- Treat an unset, empty, zero, or absent limit as unlimited.
- Reject a limited provider's request with `429` and `Retry-After` before any upstream call.
- Let a combo continue with another provider when one provider is limited.
- Charge completed prompt and completion tokens against the provider that served the request.

## Constraints & Edge Cases
- Limits are provider-wide and aggregate every account of that provider.
- Configuration lives in `settings.providerStrategies`, keyed by the provider ID already used by the dashboard.
- A negative limit is invalid. `0` and an absent field both mean unlimited.
- Unlimited providers create no rate-limit bucket and are never charged tokens. Usage accrued while unlimited does not count after a limit is enabled.
- Counters are process-local, use a sliding one-minute RPM window and a UTC-day RPD/token window, and reset on restart.
- A provider-limit rejection must not lock a connection or mark an account unhealthy.
- Media requests enforce RPM/RPD. Token/day accounting for media remains zero while those paths pass no usage counts.
- Existing API-key limits and their behaviour must not change.

## Execution Checklist
- [x] Add provider limit fields to `ProviderStrategy` and preserve settings round-trips.
- [x] Generalise the limiter with a labelled subject and prove unlimited creates no bucket.
- [x] Add the chat provider limiter, config lookup, and token charging.
- [x] Enforce provider limits in chat, combo, and fusion without connection locks.
- [x] Enforce provider limits in media forwarding paths.
- [x] Add Provider Limits controls to the provider dashboard.
- [x] Pass `go vet` and `go test` with Go 1.26 and the `jsonv2` experiment.
