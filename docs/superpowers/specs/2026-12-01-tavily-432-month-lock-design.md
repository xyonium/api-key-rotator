# Tavily 432 月度锁死 — 设计（Disable 时长与 432 判定）

**Date:** 2026-12-01
**Status:** Draft (待三模型复核)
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

## 方案

### S1（核心）credit-disable 增加上界 + 递进复核

新增配置 `CreditDisableMaxSec`（默认 `3600`，env `CREDIT_DISABLE_MAX_SEC`，`0` = 关闭上界 = 旧行为）。

`disableUntilReset` 计算出的 `reset` 与 `now + CreditDisableMaxSec` 取较早者：

```go
until := reset
if p.CreditDisableMaxSec > 0 {
    if capT := now.Add(p.CreditDisableMaxSec); capT.Before(until) {
        until = capT
    }
}
p.pool.Disable(index, until)
```

到期由已有的 `resetLoop`（每分钟 `ReenableDue`）把 key 标回 unmeasured 并重新可用。如果额度确实耗尽，下一次请求会再次 432 → 再禁用一小时。代价是每把 key 每小时最多触发 1 次真实上游请求（而不是每次请求都打），满足"禁用而非重试"，同时给出明确上界。

### S2（针对性）重置边界宽限

`fallbackReset` 语义修正：若 `now` 落在当月 reset 时刻之后的宽限窗口内（`ResetGraceSec`，默认 `7200`），判定为"刚翻月、上游计数可能未生效"，此时返回 `now + ResetRecheckSec`（默认 `1800`）而不是下个月。

```go
// config.go
func fallbackReset(now time.Time, resetDay int) time.Time   // 保持不变（月度语义）
func resetWithGrace(now time.Time, resetDay int, grace time.Duration, recheck time.Duration) time.Time
```

`resetWithGrace`：

```
thisMonth := time.Date(y, m, resetDay, 0,0,0,0, UTC)
if now.Before(thisMonth)                     → thisMonth           （本月还没到）
if now.Sub(thisMonth) <= grace               → now + recheck       （刚过界，短复核）
                                              → thisMonth + 1 month （确实过了很久，下个月）
```

`disableUntilReset` 改用 `resetWithGrace`，S1 的上界仍然叠加（两者取早）。

### S3（可选复核）432 先看 `/usage`

在 `isCreditExhausted` 判定为 true 之后、`disableUntilReset` 之前，对 tavily 额外做一次 `/usage`（受 E6 限流约束）：
- 若 `remaining >= stopThreshold` → 判定为滞后拒绝：**不禁用**，只按 rotate 处理（30s cooldown），并 warn 一条 `credit rejection contradicted by /usage`；
- 若 `/usage` 拿不到（429/网络）或 `remaining < stopThreshold` → 走 S1+S2 的禁用路径。

这一条能把"边界误判"直接消灭在源头，但会多一次 `/usage` 调用。考虑到 E6 的 60s 限流，只在 432/433 时触发（`OnSwitchReason` 已经是这个门控），量级可控。

> 三模型复核点：S3 是否应与 S1+S2 同时上，还是先只上 S1+S2（更小改动、无额外 api 调用）观察。

## 影响面

| 文件 | 改动 |
|---|---|
| `config.go` | `CreditDisableMaxSec`、`ResetGraceSec`、`ResetRecheckSec` 解析 + 校验；`resetWithGrace` |
| `creditusage.go` | `disableUntilReset` 用 `resetWithGrace` + 上界；S3 的 `/usage` 复核 |
| `proxy.go` | S3 命中"矛盾"时的 rotate 分支（不禁用） |
| 测试 | 新增：边界 432 不跨月；真实耗尽按上界复核；`resetWithGrace` 三态；S3 两种结果 |

## 兼容性

- 三个新 env 都有默认值，行为变化只发生在"本次 reset 计算结果是远期"的场景（正是要修的 bug）。
- 断言旧行为的既有测试需要机械更新（若它们依赖"锁到重置日"）。
- 基线已有一个**与本次无关的既有失败**：`TestApifyDisable_UsesBillingPeriodEnd`（fake 的 `monthlyUsageCycle.endAt = 2026-10-15` 已过期，`disableUntilReset` 拒收过去的时间戳 → 回落到 2027-01-01）。属时间炸弹，需一并修（把 fake 的 endAt 改成相对 now 的未来时间），否则 CI 不可能绿。

## 待复核问题

1. S1 的上界默认值（3600s）是否合适？会不会让"真耗尽"的 key 每小时白打一次上游、反而触发 Tavily 的 429？
2. S2 的宽限窗口 2h / 复核 30min 是否合理？
3. S3 是否该上（多一次 `/usage` vs. 直接消灭误判）？
4. 是否应把"上界"做成 provider 可配（tavily 一小时后复核、firecrawl 用真实 billingPeriodEnd 就不需要上界）？
