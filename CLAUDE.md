# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

`api-key-rotator` is a Go reverse proxy that provides key rotation for
multiple API providers, currently **Firecrawl**, **Tavily**, **Apify**, and **Exa**.
Each provider is a "profile" with its own key pool, upstream base URL, route
prefix, and rotation policy.

- **Firecrawl**: requests under `/firecrawl` (or, while
  `FIRECRAWL_LEGACY_FALLBACK=true`, any path no other profile claims) go to
  `api.firecrawl.dev`, with keys selected by remaining credits. Crawl `next`
  pagination URLs are rewritten so pagination stays under rotation.
- **Tavily**: requests with `/tavily` prefix are routed to `api.tavily.com`
  (prefix stripped). Rotation is purely status-code-driven (no body denylist).
- **Exa**: requests with `/exa` prefix are routed to `api.exa.ai` (prefix
  stripped). Auth is the **`x-api-key` header** (not `Authorization: Bearer`).
  Rotation is status-code-only: 401/429 rotate, 402 disables, 403 stays
  transient. **Exa exposes no balance endpoint**, so balances are *accounted*:
  each key starts at `EXA_BUDGET_USD` (default $10, the free tier) and is
  decremented by every response's `costDollars.total`, tracked in **micro-USD**.
- **Apify**: requests with `/apify` prefix are routed to `api.apify.com`
  with the prefix **stripped** (like every other profile; callers hit
  `/apify/v2/acts/...` and the upstream receives `/v2/acts/...`). Auth is the
  `?token=` **query param** (rotator replaces/adds it per attempt, drops any
  client `Authorization` header). Own HTTP client with `APIFY_TIMEOUT_SEC`
  (default 180s) because sync actor runs take 30-120s. Balance comes from
  `GET /v2/users/me/limits`: `remaining = APIFY_FREE_CREDIT_USD −
  current.monthlyUsageUsd` in **cents**, with the real reset at
  `monthlyUsageCycle.endAt` (billing anniversary, not the 1st). Thresholds:
  selection is credit-maximizing (richest usable token wins, so a low token
  is naturally avoided); `APIFY_LOW_CREDIT_USD` ($0.10) only triggers more
  frequent balance re-checks; `APIFY_STOP_CREDIT_USD` ($0.05) is the hard
  floor - 503 when every token is below it. Success is a bare dataset-items
  array - body is never scanned.

The whole point: point firecrawl-mcp's `FIRECRAWL_API_URL` at this proxy and
get key rotation with **zero changes** to firecrawl-mcp. Tavily works by
sed-replacing the Tavily API URL inside OpenWebUI at container startup.

Stdlib-only (`go.mod` has no dependencies), single binary, no external state.

## Commands

```bash
go test ./...                      # run all tests (no Go on host: use docker)
go test -run TestRotator_RotatesOn402 ./...   # single test
go test -run TestRotator ./...      # all tests matching a pattern
go vet ./...
go build -o api-key-rotator .       # build binary

FIRECRAWL_API_KEYS=fc-x ./api-key-rotator   # run locally (firecrawl only)
./api-key-rotator -healthcheck     # GET /healthz on 127.0.0.1:PORT, exit 0/1 (Docker healthcheck)

# Docker-based test (no Go on host):
docker run --rm -v "$PWD":/src -w /src golang:1.26-alpine sh -c "go test ./... && go vet ./... && go build -o /tmp/api-key-rotator ."
docker build -t api-key-rotator:test .

docker compose up -d --build        # run via compose (rotator + reference mcpo+firecrawl-mcp)
```

CI (`.github/workflows/build-docker.yml`) builds and pushes `ghcr.io/<repo>:latest` + `:sha` on push to main when `Dockerfile`, `*.go`, `go.mod`, or the workflow change.

## Architecture

Request flow lives in `proxy.go`'s `rotator.ServeHTTP`. Everything else exists to support it:

1. **Profile routing** (`profile.go`): `ServeHTTP` checks the request path
   against each profile's `RoutePrefix`. A path that no profile claims falls
   through to the firecrawl profile if either firecrawl has no prefix (the
   historic default) or `FIRECRAWL_LEGACY_FALLBACK=true` (the migration-period
   default); with both off the request is `404`. The matched profile's key
   pool, upstream, and rotation policy are used for the request.
2. **Buffer request body once** (`io.ReadAll`), then replay it across retry
   attempts - requests are not idempotent-safe to re-send, so the body must
   be re-readable.
3. **Rotation loop** (`maxRotations = MaxPasses * poolSize`): pick the best
   key via `pool.Current()` (highest `remainingCredits` above the stop
   threshold, skipping cooled-down keys). Call `tryKey`:
   - `tryKey` sends the request and, on a **transient** error
     (`shouldRetry`: network error, 403, 408, 5xx), retries the **same key**
     with exponential backoff `500ms/1s/2s/4s/8s` before returning. It only
     signals "give up on this key" (`netErr=true`) after backoff is exhausted.
   - **Over `MAX_BODY_BYTES`** -> forward untouched, break (no rotate, no rewrite).
   - **`shouldRotate`** (provider-dependent) -> record rejection, disable if
     `isCreditExhausted`, `Advance` (cools the key down ~30s), retry next key.
   - **Otherwise** -> record success, `Decrement` predicted credits by
     `creditsUsed` (or 1), trigger `MaybeRefreshLow`, break.
4. **After loop**: if no usable key, return `503`; if JSON and Firecrawl
   profile, rewrite `next` URLs (`rewrite.go`).

Key files and their roles:

| File | Responsibility |
|------|----------------|
| `main.go` | `buildServer` wires `Config` -> `[]Profile` -> transports -> clients (per-profile client when `UpstreamTimeout` > 0, e.g. apify's 180s) -> `Refresher` per profile -> `rotator`. Routes `/healthz`, `/status`, `/`. `--healthcheck` flag. Starts goroutines: `RefreshAll` warm-up, `resetLoop`, `dailyRefreshLoop`. |
| `config.go` | `LoadConfig` parses all env vars; `buildProfiles` constructs Firecrawl + (optional) Tavily/Apify profiles. Validates thresholds (stop <= low). |
| `keys.go` | `KeyPool` - per-key `stats`, `disabled`/`disabledUntil`, `remainingCredits` (MaxInt64 = unmeasured), `cooldownUntil`. `Current`/`currentLocked` pick highest-credit usable key, skipping cooled-down keys (fallback to them if all cooled). `Advance` cools the current key ~30s so equal-credit keys actually rotate. `Decrement`/`SetCredits` adjust predicted/real balances. `AnyUsable` checks >= stop threshold. `Snapshot` masks keys + reports `remainingCredits` (-1 = unmeasured). |
| `profile.go` | `Profile` struct (pool, upstream, route prefix, `KeepPrefix`, `AuthHeader`/`AuthQueryParam`, `UpstreamTimeout`, rotation policy funcs). `matchProfile` routes requests (strips prefix unless `KeepPrefix`). |
| `proxy.go` | The rotator: profile routing, rotation loop + `tryKey` (backoff retries on transient), header copying, body cap, disable-on-credit-exhaustion, credit decrement on success, rewrite+guard, 503 when no usable key. `backoffSchedule`, `extractCreditsUsed`, `readCapped`, `writeRawResponse`, `isHopByHop`. |
| `rotate.go` | `shouldRotate` / `shouldRetry` / `isCreditExhausted` — now profile-aware wrappers that dispatch to Firecrawl-specific or Tavily-specific logic. |
| `refresh.go` | `Refresher` per profile: `OnSwitch`, `MaybeRefreshLow`, `DailyRefresh`, `RefreshAll`. All refreshes run in background goroutines. |
| `rewrite.go` | `rewriteNext` rewrites **only** `"next"` keys with absolute URLs on `upstreamHost`. `paginationGuard` warns on non-terminal crawl status with no `next`. Other host occurrences are never rewritten. |
| `transport.go` | `buildTransport` - `UPSTREAM_PROXY` wins; else `http.ProxyFromEnvironment` (curl-style). `ForceAttemptHTTP2: true`. |
| `creditusage.go` | Firecrawl: `fetchUsage` reads key's `remainingCredits` + `billingPeriodEnd` from `GET /v2/team/credit-usage` (read-only, no credit cost). Tavily: `fetchTavilyUsage` reads `key.usage`/`key.limit`, `account.plan_usage`/`plan_limit`, `account.paygo_usage`/`paygo_limit` from `GET /usage` (per-key); effective remaining = min over layers of (limit - usage), skipping unlimited layers. |
| `server.go` | `logger` (stderr, key=value; `LOG_LEVEL=debug`), `healthzHandler` (503 when no usable key), `statusHandler`. |

### Non-obvious design decisions (respect these when editing)

- **Selection is credit-based, not round-robin.** `Current()` picks the highest-`remainingCredits` usable key. To make rotation actually rotate when credits are equal (e.g. all unmeasured at startup, or all 1000), a rotated-off key gets a ~30s **cooldown** (`Advance` sets it; `RecordSuccess` clears it). Don't "simplify" this away or equal-credit keys will thrash on the same index.
- **Per-key concurrency is capped (firecrawl only).** `KeyPool.maxConcurrent` (default 1) limits in-flight requests per key; `currentLocked` is 3-tiered (free-slot+no-cooldown → free-slot → any-usable) so selection skips busy keys but still returns a key when ALL are saturated (tier 3 distinguishes "saturated/busy" from "exhausted/503"). Slots are acquired in `serveOnce` (`proxy.go`) and released via `defer` on every path. Saturation waits via `WaitForSlot` (a buffered-1 wakeup channel; never holds `mu` while waiting) or rejects per `FIRECRAWL_CONCURRENCY_SATURATION`. tavily/apify pools keep `maxConcurrent=0` (unlimited → legacy behavior).
- **403 is transient, not a key rejection.** A 403 is usually an edge/WAF/network-layer issue, so `tryKey` retries it with backoff on the **same key** (`shouldRetry`), and only rotates after backoff is exhausted. It is NOT in `shouldRotate` and never disables. Both Firecrawl and Tavily cap these retries via `FIRECRAWL_403_RETRIES` (default 1, = 2 hits/key) to cut churn; `Max403Retries == 0` (the zero value used by test helpers and by the apify profile) keeps the legacy full backoff. Never disable on 403 - that would reintroduce the production storm where every key 403s and all get disabled. Tavily's 403 specifically comes from its AWS edge (`server: awselb/2.0`, bare HTML body) and blocks the **egress IP**, so an uncapped budget hit all keys at once from one IP; see the 2026-08-28 incident note below.
- **A `success:true` response NEVER rotates.** The denylist is checked only against failure envelopes (`success:false` or 4xx), never the whole body. Scraped content routinely contains "rate limit"/"payment required"/"credits"; scanning the whole body (the original bug) misclassified good responses and burned credits.
- **Credit-exhausted keys are disabled, not retried.** A genuine 402 / `success:false`+credits envelope disables the key until its reset instant (queried per-key via `/v2/team/credit-usage`); 429/401 rotate-but-keep. Disabling on rate-limit/auth would take a good key offline.
- **`CREDIT_RESET_DAY` is evaluated in a late timezone (`CREDIT_RESET_UTC_OFFSET_HOURS`, default -12).** Tavily does not roll its monthly counters over at 00:00 UTC: on 2026-12-01 the pool was re-enabled at 00:00:02Z and still got 432 at 01:12:59Z, and direct probes showed full quota hours later. A UTC-boundary guess concludes "this month's reset already passed" and returns NEXT MONTH - the actual root cause of the month-long lock. -12 (Baker Island) is the last place on Earth to enter a new day, so the assumption can only fire once the rollover has happened everywhere. Being late costs one capped re-probe; being early costs a month.
- **`/usage` lags by HOURS, not forever, and it lags in BOTH directions.** Measured 2026-12-01: the morning's usage first appeared at 16:5xZ, and the six keys then read `plan_usage` 62/5/10/4/66/9 (distinct) - so they are six INDEPENDENT accounts, and the earlier all-zero reading was the lag coincidence, not a shared plan. Two consequences: (1) a positive balance can never veto a 432 (it is stale); (2) a stale ZERO can be written over a healthy key after a monthly rollover, pinning it below `stopThreshold` with nobody to re-measure it - which is why `RecordSuccess` clears a below-stop measured balance (a 200 from upstream proves the reading wrong). `SetMeasured(true)` opts a pool in (firecrawl/tavily/apify); locally-accounted pools (exa, finance) keep local accounting authoritative.
- **A GUESSED reset instant is capped; a provider-reported one is not.** `disableUntilReset` distinguishes `period_end` (authoritative: Firecrawl `billingPeriodEnd`, Apify `monthlyUsageCycle.endAt` - never shortened) from `fallback` (nobody told us, we guessed `CREDIT_RESET_DAY`). Only the guess is capped by `CREDIT_DISABLE_MAX_SEC` (default 2h, `0` = legacy). The 2026-12-01 incident: a 432 at 01:12Z, 72 minutes after the monthly re-enable, computed `fallbackReset` = next month and locked all four Tavily keys until 2027-01-01 while they were answering 200. Do not "simplify" this into one unconditional `min(reset, now+cap)` - that would re-probe genuinely exhausted Firecrawl keys hourly (each probe = 2 `/usage` calls) and break the disable-don't-retry rule.
- **A guessed reset is re-probed on a doubling backoff, not at a fixed rate.** `KeyPool.exhaustedStreak[i]` counts consecutive credit rejections since the last success; the first re-probe is `CREDIT_DISABLE_RECHECK_SEC` (15m - a reset-boundary lag clears in minutes), then 30m, 1h, 2h, capped by `CREDIT_DISABLE_MAX_SEC`. A success resets the streak. Note the +1 in `disableUntilReset`: the streak counts PAST rejections, so the window must account for the current one, otherwise the first two windows are both 15m.
- **`/usage` counters are not real-time and can never veto a 432.** Measured 2026-12-01: after 10 and then 60 real searches, `account.plan_usage` stayed 0 for over 20 minutes; during the incident the endpoint also reported `plan_usage: 0 / plan_limit: 1000` while `/search` returned 432. So "432 but `/usage` says there's balance" is NOT evidence of a bogus rejection. Only a subsequent successful real request proves a key healthy.
- **Key state has a generation counter.** `Disable`, `DisableWithReason` and `ReenableDue*` bump `gen[i]`; async refreshes capture `Generation(i)` before fetching and publish via `SetCreditsIfGeneration`, which drops stale writes. Without it a refresh in flight across a disable either makes a disabled key look rich (`healthz` fine, every request 432s) or resurrects a just-re-disabled key with a pre-disable balance - both self-heal only at the 24h daily refresh. `SetCredits` remains as the unfenced startup-seeding form.
- **Re-enabling is canaried: one key per minute (`ReenableDueAtMost(now, 1)`).** Each re-enabled key is measured on its next use (`EnsureMeasured`) and, if still capped, triggers up to two more `/usage` fetches via `OnSwitchReason`; releasing a whole pool in one tick fires ~3N calls into Tavily's 10-per-10-minutes `/usage` budget (the 2026-08-28 storm). `refreshBoth` (used by both `OnSwitch` and `OnSwitchReason`) skips keys that are already disabled, since Disable pins their balance and `SetCreditsIfGeneration` would discard the write. The guard originally landed in `OnSwitch`, which has no callers - a documented, dead optimisation while the storm it prevented stayed live, so the test `TestRefresher_OnSwitchReason_SkipsDisabledKey` asserts the hit count, not just that something was fetched.
- **Tavily rotates purely on status codes, never body text.** The Firecrawl denylist (body scanning on failure envelopes) is firecrawl-only. Tavily rejects are detected by status code (401/429 rotate, 432/433 disable), matching Tavily's documented behavior. Apify likewise: 401/429 rotate, 402 disables, status only - a success is a bare dataset-items array with no envelope to scan.
- **Apify authenticates via `?token=` query param, not a header.** `tryKey` replaces/adds the param per attempt (`AuthQueryParam`) and drops any client `Authorization` header; the rest of the query string is preserved. Its route prefix `/apify` is **stripped** (callers hit `/apify/v2/acts/...`, the upstream receives `/v2/acts/...`), and it gets its own `http.Client` with `APIFY_TIMEOUT_SEC` (default 180s) since sync actor runs take 30-120s.
- **Apify balances are tracked in CENTS.** `fetchApifyUsage` reads `/v2/users/me/limits`: `remaining = (includedCredit − current.monthlyUsageUsd) × 100`, and the reset instant is `monthlyUsageCycle.endAt` (the billing anniversary). The included credit is the account's own `limits.maxMonthlyUsageUsd` read fresh each fetch (plan changes picked up automatically); `APIFY_FREE_CREDIT_USD` only overrides it when > 0. The pool's low/stop thresholds for apify are cents (`APIFY_LOW/STOP_CREDIT_USD` → cents), so sub-dollar auto-stop is exact.
- **`EnsureMeasured` fetches a key's balance synchronously on the request path when it's still unmeasured** (`remainingCredits == MaxInt64`). This makes a real balance gate selection from the first request (so a near-empty apify token 503s immediately instead of serving blind at "unmeasured = plenty" until warm-up lands). No-op once measured; a failed fetch fails open (stays unmeasured).
- **Predicted credits decrement between refreshes.** `Decrement` subtracts `creditsUsed` (or 1) on success so selection stays roughly correct without a refresh per request. Unmeasured keys (MaxInt64) are never decremented. `Refresher` corrects drift: on switch, when predicted < 100 (throttled), and daily.
- **`Current()`/`Advance()` lock independently.** Concurrent requests can pick the same key; a per-request lock would serialize all upstream calls. This is deliberate. A good key is found within `MaxPasses` sweeps.
- **`next`-URL rewriting is intentionally narrow.** Only `"next"` keys with absolute URLs on the upstream host are rewritten. Never broaden this - scraped content can legitimately contain the upstream host.
- **Rotation only refreshes a key's balance when the rotation reason could have changed it.** `OnSwitchReason` (not `OnSwitch`) is called from the rotation loop, and it skips the `/usage` fetch unless the status was a credit/limit rejection (402/432/433). A 429/401/403/network error proves the request was refused *before* it was billed, so the cached balance is still accurate. This matters because Tavily rate-limits `/usage` to **10 requests per 10 minutes**, far tighter than `/search`: in the 2026-08-28 incident 32 rotations x 2 keys = 64 usage calls blew that budget, and the resulting `usage fetch failed reason=status:429` warnings looked like a second bug but were collateral. The key rotated *onto* is not refreshed here either - its first-ever measurement is already handled synchronously by `EnsureMeasured` on the request path, so skipping it cannot leave a key at "unmeasured = plenty".
- **`Retry-After` lengthens the rotation cooldown instead of sleeping on the request path.** Tavily sends `retry-after: 60` on 429s. Because each Tavily key is its own account (verified: using one key does not move another key's `plan_usage`), rotating to the next key is the correct response - so `AdvanceAfter` cools the rejected key for `max(rotateCooldown, retry-after)` rather than blocking the caller. Cooldown is only a deprioritization (`currentLocked` tier 3 still returns a key), so a long `Retry-After` can never cause a 503. Absent/short header = legacy ~30s, so firecrawl and every non-429 rotation are unaffected.
- **Exa balances are accounted in MICRO-USD, and cents would silently break them.** A search costs $0.007, and `int(0.007 * 100) == 0` — so a cents-denominated balance would **never decrement**, leaving every key pinned at a full budget that never auto-stops. Micro-USD keeps $0.007 exact (7000) and still fits int64 ($10 = 10_000_000). The env vars (`EXA_BUDGET_USD` etc.) stay in USD; convert at the boundary. Related: `Decrement` coerces `cost <= 0` to 1, which is the intended "1 credit" estimate for firecrawl/tavily but meaningless as 1 micro-USD, so exa skips the decrement when the response reports no cost (`costOf` returns 0 for it).
- **A profile with no balance endpoint must be guarded in `fetchUsageFor`, not just left to fall through.** `fetchUsageFor` dispatches on `p.Name` and defaults to the **Firecrawl** endpoint, so an unrecognized profile name silently GETs `{upstream}/v2/team/credit-usage`. For exa that 404s forever while `warmupLoop` retries every minute waiting for "unmeasured == 0", which never arrives. Two guards: an explicit `exa` branch returning `usage{}`, **and** seeding every key's balance in `buildProfiles` so `EnsureMeasured` is a no-op from the first request. `hasPeriodEnd` likewise excludes exa (and tavily) from the disable-time usage query.
- **`proxyBase` is derived from `req.Host`** when `PROXY_BASE_URL` is unset.
- **Firecrawl has an explicit `/firecrawl` prefix; the legacy fallback is opt-out.**
  Callers should use `FIRECRAWL_API_URL=http://...:8788/firecrawl`. The
  `FIRECRAWL_LEGACY_FALLBACK=true` default keeps a bare-path caller (e.g. one
  configured as `http://...:8788` with no prefix) routing to firecrawl during
  migration. Setting it to `false` makes any unmatched path return 404 — turn
  it off once every caller is on the prefix. Falling back is a safety net,
  not semantics; do not build new behaviour that depends on it.
- **Access log**: every completed request emits one `req` info line with
  `profile matched method path key status dur_ms cost` — this is the forensic
  trail for "who called firecrawl with what path" questions and the evidence
  needed before flipping `FIRECRAWL_LEGACY_FALLBACK=false`.
- **Body cap (`MAX_BODY_BYTES`) is a hard boundary.** Above it, forwarded untouched, no rotate/rewrite. `0` = no cap.
- **No external dependencies.** Stdlib only. Keep it that way.
- **Package is `main`**; tests use `httptest` fakes. When testing the rotator, override `backoffSchedule` to short durations (see `testRotator` + `cfgFor` helpers in `proxy_test.go`) so backoff tests don't sleep ~15s.
Design rationale: `docs/superpowers/specs/2026-07-09-firecrawl-token-rotation-design.md`; implementation plan: `docs/superpowers/plans/2026-07-09-firecrawl-token-rotation-plan.md`.

## CodeGraph

This repo is indexed by CodeGraph (`.codegraph/` exists). Prefer `codegraph_explore` (MCP) or `codegraph explore "<symbol>"` (shell) over grep/Read when locating or understanding code.
