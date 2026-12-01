# Tavily 432 月度锁死 — 设计（Disable 时长与 432 判定）

**Date:** 2026-12-01
**Status:** Approved (Kimi + Gemini Pro + GLM 三方复核后修订，v2 时区化)

> **v2 修订（重要）**：用户指出月度刷新可能按美国时间而非 UTC。核查后确认——
> 2026-12-01T00:00:02Z 月度 re-enable，01:12:59Z 仍 432，而 09:01:54Z 直连
> `/search` 已经 200。即真实翻月发生在 01:13Z 之后，**UTC 0 点这个假设本身就是错的**，
> 这才是"锁一个月"的直接原因（不是 432 判定的问题）。v2 因此增加
> `CREDIT_RESET_UTC_OFFSET_HOURS`（默认 -12）与递增复核退避，见下方 S6/S7。
**Repo:** `api-key-rotator`
**Prior specs:** `2026-07-21-tavily-key-rotation-design.md`, `2026-08-29-exa-key-rotation-design.md`

## Problem

2026-12-01 起 OpenWebUI 的内置 `search_web` 全量 503：

```
{"error": "503 Server Error: Service Unavailable for url: http://api-key-rotator:8788/tavily/search"}
```

rotator 侧（`docker logs api-key-rotator`）：

```
2026-12-01T00:00:02Z re-enabled credit-disabled keys count=4          ← 月度重置，正常恢复
2026-12-01T01:12:59Z rotating key profile=tavily from=0 reason=status 432 masked=JuMe
2026-12-01T01:12:59Z key credit-disabled until reset profile=tavily key=0
…（4 把 key 在 5 秒内逐个被 432 禁用）
2026-12-01T01:13:04Z 503: no usable key, all credit-exhausted profile=tavily keys=[{0 JuMe … 2027-01-01 00:00:00 +0000 UTC}]
```

`disabledUntil = 2027-01-01T00:00:00Z`：一次重置边界附近的 432 把四把 key 锁了整整一个月。

根因是 `fallbackReset(now, CreditResetDay)`（`config.go:749`）：它算的是"now 之后的下一个 reset 日"。`now = 12-01T01:13Z` 已过当月的 `12-01T00:00Z`，于是滚到 `2027-01-01`。

## 现场实测（2026-12-01，dockerno1）

全部用 `TAVILY_API_KEYS` 里现有的 6 把 key 直连 `https://api.tavily.com` 得到，绕开 rotator。

| # | 探测 | 结果 |
|---|---|---|
| E1 | `POST /search`（key0） | **200**，返回真实结果。额度没有耗尽 |
| E2 | `GET /usage`（6 把全查） | 每把都是 `plan_usage=0 / plan_limit=1000`，`key.limit=null` |
| E3 | `POST /search` × 10（key0）后立刻、+2/+5/+10/+15/+20 分钟再查 `/usage` | `plan_usage` **恒为 0**，`search_usage` 恒为 0 |
| E4 | 重置后总量：key4 连打 60 次 search 后再查 `/usage` | 仍 `plan_usage=0` |
| E5 | `GET /account` `/billing` `/plan` `/v2/team/credit-usage` `/v2/usage` | 全部 **404**（无账单周期端点） |
| E6 | 连续 `GET /usage` | 触发 **429** `Retry-After: 60`，body `{"detail":{"error":"Your request has been blocked due to excessive requests…"}}` |
| E7 | `POST /search` 带 `include_usage:true` | 响应多出 `"usage":{"credits":1}`；不带该字段时响应**没有** `usage` |
| E8 | `POST /extract`（basic / advanced×2） | 响应**没有** `usage` 字段，无成本信息 |
| E9 | 6 把 key 的 `/usage` | `plan_usage`/`plan_limit`/`search_usage` 完全相同，疑似同一账户的共享额度 |
| E10 | 重启容器后 `/status` | 6 把全部 `remainingCredits=1000, disabled=false` —— 重启即恢复 |

结论：

1. **E1/E2 → 额度没耗尽**，12-01T01:12Z 的 432 是**重置边界上的滞后拒绝**（上游计数尚未翻月），不是真实余额为 0。
2. **E3/E4 → `/usage` 的计数器不是实时的**，测了 20 分钟、70+ 次请求都不动。因此 `tavilyRemaining()` 算出的 1000 不可作为"还有多少"的依据。
3. **E5 → Tavily 没有可用的真实账单周期端点**，`hasPeriodEnd("tavily")=false` 是正确判断；问题不在"没取到真实周期"，而在 fallback 的语义。
4. **E6 → `/usage` 自身有 429+`Retry-After: 60` 限流**，所以"每次 432 都去查 `/usage` 复核"要受此约束（现有 `OnSwitchReason` 已按状态码门控，普通 429/403 不查）。

## 目标 / 非目标

**目标**

- 一次边界 432 不得造成跨月停机；最坏情况下的不可用窗口有明确上界（可配置，默认 ≤ 1 小时量级）。
- 真正的额度耗尽仍然"禁用而不是每次重试"（这是本仓库的非协商设计），但禁用要**周期性复核**，而不是一次判定锁到重置日。
- 不改变 429/401/403/5xx 的既有语义。

**非目标**

- 不再试图用 `/usage` 做实时余额核算（E3/E4 已证伪）。`remainingCredits` 对 tavily 仍只是"上次 `/usage` 看到的粗值"。
- 不引入 `include_usage:true` 改写请求体（E7 可行，但它只会让"预测余额"更准，而 `refreshOne` 每次都会被 stale 的 `/usage` 覆盖回 1000，收益抵不过改动面；留作后续）。
- 不改 OpenWebUI 侧；不改 6 把 key 的池子结构。

## 方案（三方复核后定稿）

三个模型分别独立复核，结论一致：**只做 S1，删除 S2/S3**，并额外修两个被 S1 放大的既有 bug。

### S1（采纳，核心）上界只作用于 fallback

`disableUntilReset` 区分两种 reset 来源，返回 `(until, source)`：

| source | 来源 | 是否封顶 |
|---|---|---|
| `period_end` | Firecrawl `billingPeriodEnd` / Apify `monthlyUsageCycle.endAt` | **否**（权威值，改了就会每小时探测真耗尽的 key） |
| `fallback` | 没人告诉我们，只有 `CREDIT_RESET_DAY` 的猜测 | **是**，`min(guess, now+CREDIT_DISABLE_MAX_SEC)` |
| `fallback_capped` | 上界生效 | — |

配置：`CREDIT_DISABLE_MAX_SEC`，默认 `3600`，`0` = 旧行为（回滚开关）；`1..59` 拒绝（`resetLoop` 只有 1 分钟粒度，更小等于每请求重试）。`Profile.CreditDisableMax time.Duration` 由 `buildProfiles` 复制到全部 7 个 profile。

### S2（删除）日历宽限

删掉。理由（Gemini/GLM 各自独立提出）：
- 押注"上游在 UTC 00:00 后 2h 内恢复"，但事故里 01:12:59Z 的 432 说明滞后 >72 分钟，且美企常见 PST/EST 重置（05–08Z）或注册周年日，日历启发式本身就是猜测；
- 月末归一化盲区：`resetDay=31`、`now=10-01T00:30` 时 `thisMonth` 算成 10-31，宽限期完全检测不到真实重置（GLM 实测）；
- 有上界后 S2 每月最多省 30 分钟，却要多 2 个 env + 三态函数 + 校验，收益不抵复杂度。

### S3（删除）432 后查 `/usage` 否决禁用

删掉，且是**危险**的。E3/E4 已证伪前提：`/usage` 计数滞后 ≥20 分钟、70+ 次请求不动。真耗尽时 S3 会看到 `remaining=1000 ≥ stop` → 永不禁用 → 每个客户端请求把 6 把 key 各打一次 432，直接违反"真耗尽禁用而非重试"。Kimi 进一步指出：Tavily 无并发 slot 限制，`currentLocked` 的 tier-2（忽略 cooldown）会在同一请求内反复选中刚 432 的 key，直到 `MaxPasses × key 数` 耗尽。另外把 `fetchTavilyUsage`（最多 4×5s + 3.5s 退避）放进请求路径会加最多 23.5s 延迟。

### S4（新增，复核发现）代际保护

`Disable` 当年把 credits 写 0，后台 `refreshOne` 写 1000，两者无同步。Gemini 指出在 S1 的每小时复核下这会形成两种僵尸态：
- `disabled=true && credits=1000`：`/healthz` 报健康，实际每请求 432；
- `ReenableDue` 之后被在途旧刷新写回 0：`disabled=false && credits=0`，直到 24h 的 daily refresh 才自愈。

修法：`KeyPool.gen []uint64`，`Disable/DisableWithReason/ReenableDue*` 自增；异步刷新在 fetch **前**捕获 `Generation(i)`，用 `SetCreditsIfGeneration` 发布，代际不符或 key 已禁用则丢弃。保留无围栏的 `SetCredits` 供启动播种与测试。

### S5（新增，复核发现）canary 重放开

`ReenableDue` 一次性放开全部到期 key，每把会触发 `EnsureMeasured`（1 次 `/usage`）+ 432 后 `OnSwitchReason` 的 2 次，6 把 ≈ 18 次，必撞 Tavily 的 10 次/10 分钟限流（2026-08-28 事故同型）。改为 `ReenableDueAtMost(now, 1)`：每 tick 只放最老的一把；同时 `OnSwitchReason` 跳过已禁用的 key（其 credits 已被 pin 到 0、写入也会被代际拒绝，刷新纯属浪费）。

## 影响面

| 文件 | 改动 |
|---|---|
| `config.go` | `CreditDisableMaxSec` / `CreditDisableMax` 字段 + env 解析与校验（`0` 或 `>=60`） |
| `profile.go` | `Profile.CreditDisableMax`；`buildProfiles` 7 处复制 |
| `creditusage.go` | `disableUntilReset` 返回 `(until, source)`，上界只封 fallback；`refreshKey` 代际捕获 + `SetCreditsIfGeneration` |
| `keys.go` | `gen` / `disabledReason` / `disabledAt`；`DisableWithReason`、`Generation`、`SetCreditsIfGeneration`、`ReenableDueAtMost`；`Snapshot` 增加 `disabledReason`/`disabledAt`/`nextReenable` |
| `refresh.go` | `OnSwitchReason` 跳过已禁用 key；`disabledNow` 辅助 |
| `proxy.go` | `key credit-disabled` 日志加 `until`/`source`/`exhausted`；503 带 `nextReenable` 与 `Retry-After` |
| `main.go` | `resetLoop` 用 canary；启动日志加 `creditDisableMaxSec` |
| 测试 | 新增 `disable_cap_test.go`（7 个用例）；修 `TestApifyDisable_UsesBillingPeriodEnd` 时间炸弹 + `TestLoadConfig_defaults` |
| CI | 新增 `test` job（`go vet` + `go test` + 针对性 `-race`），`build` 依赖它 |
| 文档 | README env 表与 Credit disabling 段落、CLAUDE.md 设计决策 |

## 验证结果

```
go vet ./...            → 干净
go test -count=1 ./...  → ok  api-key-rotator
go test -race -run 'TestKeyPool|TestReenableDue|TestDisableUntilReset|TestRotator_Tavily432' ./... → ok
go build                → ok
```

事故回归：`TestDisableUntilReset_IncidentBoundary432` 用日志真实时刻
`2026-12-01T01:12:59Z` 断言三种组合——`cap=0,offset=0` → `2027-01-01`（复现 bug）、
`cap=0,offset=-12` → `2026-12-01T12:00Z`（仅时区就够）、`offset=-12+15m` →
`01:27:59Z`。`TestDisableUntilReset_RecheckBackoff` 断言 15m→30m→1h→2h→2h 的
递增与"成功后回到 15m"。`TestFallbackReset_TimezoneOffset` 断言
`-12` 下 01:12:59Z 得到 `Dec 1 12:00Z` 而非 `Jan 1`。

## v2 新增的两条（S6/S7）

### S6 时区化的重置日（`CREDIT_RESET_UTC_OFFSET_HOURS`，默认 -12）

`CREDIT_RESET_DAY` 的 00:00 在哪个时区求值。-12 = 地球上最后一个进入新一天的
地方（Baker Island），因此"本月重置已经过去"只会在全星球都翻月之后才成立。

方向性很关键：**猜晚是安全的**（多等一个受上界约束的复核窗口），**猜早是致命的**
（跳到下个月）。用户提的"美国西部/日期变更线"方向正确；取 -12 而不是 -8，是因为
实测 01:12Z→09:02Z 之间的具体小时无法进一步收窄，取最保守值不需要额外的概率假设。

### S7 递增复核退避（`CREDIT_DISABLE_RECHECK_SEC` 900 → 上限 7200）

猜测出来的 reset 不再"一次判定"，而是 `base * 2^(streak-1)`：
15m → 30m → 1h → 2h（封顶）。成功一次清零。这样：
- 边界滞后（连续 1 次）→ 15 分钟后就能恢复，不用等一个小时；
- 真耗尽 → 退避到 2 小时一次，一天最多 12 次探针，而不是每小时一次；
- 每次探针都是一次真实 432（不计费），代价可忽略。

`streak` 用 `ExhaustedStreak(i)`（成功清零），取用时 `+1`——计的是"过去"的拒绝次数，
当前这次也要算进去，否则前两个窗口都是 15m（这个 off-by-one 被测试抓到过）。

## 遗留（本次不做，已记录）

- 真耗尽 + 并发时仍可能出现"退避窗口到期后被并发请求同时打穿"（无 per-key 单探针租约）。
  要彻底解决需要 `probePending` 状态机。
- Tavily 实际翻月的精确时刻仍未确定（只确定在 `01:13Z`–`09:02Z` 之间）。若将来
  `/usage` 的 `plan_usage` 恢复实时性，可以用它来精确判定而不是靠时区假设。
