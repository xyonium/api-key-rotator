package main

import (
	"context"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type keyStat struct {
	Success     int `json:"success"`
	Exhausted   int `json:"exhausted"`
	RateLimited int `json:"rateLimited"`
	Auth        int `json:"auth"`
	Retries     int `json:"retries"`
}

type keySnapshot struct {
	Index            int       `json:"index"`
	Last4            string    `json:"last4"`
	Stats            keyStat   `json:"stats"`
	Disabled         bool      `json:"disabled"`
	// omitzero, not omitempty: time.Time is a struct, and encoding/json's
	// omitempty does NOT drop struct zero values. With omitempty a healthy key
	// serialised as "0001-01-01T00:00:00Z", which reads as a real instant to
	// every consumer (jq, Python, Prometheus) and produced a month-long
	// "next re-enable" in the past.
	DisabledUntil    time.Time `json:"disabledUntil,omitzero"`
	DisabledReason   string    `json:"disabledReason,omitempty"`
	DisabledAt       time.Time `json:"disabledAt,omitzero"`
	RemainingCredits int64     `json:"remainingCredits"`
	// ExhaustedStreak is how many consecutive credit rejections this key has had
	// since its last success; it drives the re-probe backoff, so exposing it is
	// what lets an operator tell "first retry" apart from "hourly dead key".
	ExhaustedStreak int `json:"exhaustedStreak"`
}

type PoolSnapshot struct {
	PoolSize     int           `json:"poolSize"`
	CurrentIndex int           `json:"currentIndex"`
	// NextReenable is the earliest disabledUntil across the pool (zero when no
	// key is disabled). Clients use it to answer "when does this come back?"
	// without walking the key list.
	NextReenable time.Time     `json:"nextReenable,omitzero"`
	Keys         []keySnapshot `json:"keys"`
}

type KeyPool struct {
	mu     sync.Mutex
	keys   []string
	cursor int
	stats  []keyStat
	// disabled[i] is true when key i is credit-exhausted until resetDay.
	// Rate-limit (429) and auth (401/403) do NOT disable - they are transient
	// or global and disabling would take a good key offline.
	disabled       []bool
	disabledUntil  []time.Time
	disabledReason []string
	disabledAt     []time.Time
	// gen[i] increments whenever key i is disabled or re-enabled. A background
	// /usage refresh captures gen before it starts and SetCredits refuses to
	// apply a stale generation: without it, a refresh started before Disable
	// can land after ReenableDue and write the pre-disable balance back, and a
	// refresh started before ReenableDue can resurrect a key that was just
	// re-disabled. Either way the pool ends up in a state that only the 24h
	// daily refresh could correct.
	gen []uint64
	// exhaustedStreak[i] counts CONSECUTIVE credit rejections of key i with no
	// success in between. It drives the re-probe backoff: a reset-boundary lag
	// (streak 1) retries in minutes, a genuinely dead key backs off to the cap.
	exhaustedStreak []int
	// measured[i] is true when this pool's balance comes from an upstream read
	// (tavily/firecrawl/apify) rather than local accounting (exa, finance daily
	// budgets). Only measured balances can be stale-low, so only they get the
	// "a 200 proves you usable" correction in RecordSuccess.
	measured []bool
	// remainingCredits[i] is the last known credit balance for key i. Unknown
	// until the first refresh; math.MaxInt64 means "unmeasured, assume plenty".
	remainingCredits []int64
	lowThreshold     int64 // switch off a key at/below this
	stopThreshold    int64 // stop the pool when every key is below this
	// cooldownUntil[i] is set when key i is rotated off, so the next selection
	// prefers a different key even when credits are equal. A key past its
	// cooldown is eligible again.
	cooldownUntil []time.Time
	// maxConcurrent caps how many requests may be in-flight on a single key at
	// once (0 = unlimited). inFlight[i] is the current count for key i. slotFree
	// is a buffered size-1 wakeup token for WaitForSlot; it is only a hint -
	// correctness comes from re-checking state under mu, never from the token.
	maxConcurrent int
	inFlight      []int
	slotFree      chan struct{}
}

func NewKeyPool(keys []string) *KeyPool {
	p := &KeyPool{
		keys:             keys,
		stats:            make([]keyStat, len(keys)),
		disabled:         make([]bool, len(keys)),
		disabledUntil:    make([]time.Time, len(keys)),
		disabledReason:   make([]string, len(keys)),
		disabledAt:       make([]time.Time, len(keys)),
		gen:              make([]uint64, len(keys)),
		exhaustedStreak:  make([]int, len(keys)),
		measured:         make([]bool, len(keys)),
		remainingCredits: make([]int64, len(keys)),
		cooldownUntil:    make([]time.Time, len(keys)),
		inFlight:         make([]int, len(keys)),
		slotFree:         make(chan struct{}, 1),
	}
	for i := range keys {
		p.remainingCredits[i] = math.MaxInt64 // unmeasured
	}
	return p
}

// SetMeasured declares that this pool's balances are READ from upstream (not
// accounted locally), enabling the stale-low correction in RecordSuccess.
func (p *KeyPool) SetMeasured(on bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.measured {
		p.measured[i] = on
	}
}

// SetThresholds configures the low (switch-off) and stop (refuse-requests)
// credit thresholds. Must be called once at startup.
func (p *KeyPool) SetThresholds(low, stop int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lowThreshold = low
	p.stopThreshold = stop
}

// SetMaxConcurrent caps in-flight requests per key. n <= 0 means unlimited
// (the default for pools that never call this, e.g. tavily/apify).
func (p *KeyPool) SetMaxConcurrent(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if n < 0 {
		n = 0
	}
	p.maxConcurrent = n
}

// hasSlotLocked reports whether key i has a free in-flight slot. Unlimited
// pools always have a slot. Caller must hold mu.
func (p *KeyPool) hasSlotLocked(i int) bool {
	return p.maxConcurrent <= 0 || p.inFlight[i] < p.maxConcurrent
}

// anySlotFreeLocked reports whether any key has a free slot. Caller must hold mu.
func (p *KeyPool) anySlotFreeLocked() bool {
	for i := range p.keys {
		if p.hasSlotLocked(i) {
			return true
		}
	}
	return false
}

// TryAcquire takes an in-flight slot on key index without blocking. Returns
// false if the key is at its concurrency cap (nothing acquired). Unlimited
// pools always succeed and do not count.
func (p *KeyPool) TryAcquire(index int) bool {
	if p.maxConcurrent <= 0 {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.keys) || p.inFlight[index] >= p.maxConcurrent {
		return false
	}
	p.inFlight[index]++
	return true
}

// Release returns an in-flight slot on key index and wakes any WaitForSlot
// waiters. Safe to call on invalid indexes and on over-release (guarded).
func (p *KeyPool) Release(index int) {
	if p.maxConcurrent <= 0 {
		return
	}
	p.mu.Lock()
	if index >= 0 && index < len(p.keys) && p.inFlight[index] > 0 {
		p.inFlight[index]--
	}
	p.mu.Unlock()
	// Wake one waiter (non-blocking; stale tokens are harmless).
	select {
	case p.slotFree <- struct{}{}:
	default:
	}
}

// WaitForSlot blocks until any key has a free in-flight slot, the timeout
// elapses, or ctx is canceled. It never holds the pool mutex while waiting;
// each wake re-checks state under mu so no wakeup is lost. Unlimited pools
// return true immediately.
func (p *KeyPool) WaitForSlot(ctx context.Context, timeout time.Duration) bool {
	if p.maxConcurrent <= 0 {
		return true
	}
	if timeout <= 0 {
		p.mu.Lock()
		ok := p.anySlotFreeLocked()
		p.mu.Unlock()
		return ok
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		p.mu.Lock()
		if p.anySlotFreeLocked() {
			p.mu.Unlock()
			return true
		}
		ch := p.slotFree
		p.mu.Unlock()
		select {
		case <-ch:
			continue // re-check; another goroutine may have taken the slot
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// rotateCooldown is how long a just-rotated-off key is deprioritized, so equal-
// credit keys actually take turns instead of the same one being re-picked.
const rotateCooldown = 30 * time.Second

// currentLocked picks the best usable key in three tiers:
//  1. has a free in-flight slot AND not in cooldown -> highest credits
//  2. has a free slot, ignoring cooldown -> highest credits (existing fallback)
//  3. any usable key, ignoring slot AND cooldown -> so that when EVERY usable
//     key is saturated Current still returns a key (>= 0), letting the caller
//     distinguish SATURATED (busy -> queue/reject) from EXHAUSTED (below stop
//     or disabled -> -1 -> 503). With maxConcurrent == 0 (unlimited), tiers
//     1-2 cover every usable key and the behavior is byte-for-byte the legacy
//     two-tier selection.
func (p *KeyPool) currentLocked() (int, string) {
	now := time.Now()
	best := -1
	var bestCredits int64 = -1
	fallbackSlot := -1
	var fbSlotCredits int64 = -1
	fallbackAny := -1
	var fbAnyCredits int64 = -1
	for i := range p.keys {
		if p.disabled[i] {
			continue
		}
		rc := p.remainingCredits[i]
		if rc < p.stopThreshold {
			continue
		}
		// Tier 3: any usable key, ignoring slot and cooldown.
		if rc > fbAnyCredits {
			fbAnyCredits = rc
			fallbackAny = i
		}
		if !p.hasSlotLocked(i) {
			continue
		}
		// Tier 2: free slot, ignoring cooldown.
		if rc > fbSlotCredits {
			fbSlotCredits = rc
			fallbackSlot = i
		}
		if !p.cooldownUntil[i].IsZero() && now.Before(p.cooldownUntil[i]) {
			continue
		}
		// Tier 1: free slot AND not in cooldown.
		if rc > bestCredits {
			bestCredits = rc
			best = i
		}
	}
	if best < 0 {
		best = fallbackSlot
	}
	if best < 0 {
		best = fallbackAny
	}
	if best >= 0 {
		p.cursor = best
		return best, p.keys[best]
	}
	return -1, ""
}

// Current returns the best usable key (highest remainingCredits >= stop
// threshold, preferring keys not in cooldown). Returns (-1,"") if none usable.
func (p *KeyPool) Current() (int, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.currentLocked()
}

// Advance marks the current key as in cooldown (so it is deprioritized) and
// returns the next best key. Returns (-1,"") if none usable.
func (p *KeyPool) Advance() (int, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cursor >= 0 && p.cursor < len(p.cooldownUntil) {
		p.cooldownUntil[p.cursor] = time.Now().Add(rotateCooldown)
	}
	return p.currentLocked()
}

// AdvanceAfter is Advance, but a response that carries Retry-After cools the
// key down for as long as upstream asked (when that is longer than
// rotateCooldown). Tavily sends "retry-after: 60" on its 429s, and since each
// key is its own account, rotating to the next key IS the right response --
// but the rejected key would otherwise come straight back after 30s and burn
// another request against a limit that is still in force.
//
// The header is honored whatever the status: no supported provider sends it
// outside a throttling response, and keying off the status would only add a
// branch that has to be kept in sync with each provider's behavior.
//
// The cooldown is only a DEPRIORITIZATION: currentLocked's tier-3 fallback
// still returns a key when every key is cooling down, so a long Retry-After
// can never turn a working pool into a 503. rotateCooldown remains a FLOOR, so
// a short (or absent) Retry-After leaves legacy behavior untouched.
func (p *KeyPool) AdvanceAfter(header http.Header) (int, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cursor >= 0 && p.cursor < len(p.cooldownUntil) {
		d := rotateCooldown
		if s := retryAfterSeconds(header); s > 0 {
			if want := time.Duration(s) * time.Second; want > d {
				d = want
			}
		}
		p.cooldownUntil[p.cursor] = time.Now().Add(d)
	}
	return p.currentLocked()
}

// retryAfterSeconds reads a Retry-After header in delta-seconds form (the only
// form Tavily sends, e.g. "retry-after: 60"). HTTP-date form is ignored: no
// supported provider sends it, and parsing it would add a timezone dependency
// for no benefit. Returns 0 when the header is absent, non-numeric, or not
// positive -- callers then fall back to the built-in cooldown.
func retryAfterSeconds(h http.Header) int {
	if h == nil {
		return 0
	}
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	// Guard against an absurd value stranding a key: cap at 1 hour.
	if n > 3600 {
		n = 3600
	}
	return n
}

func (p *KeyPool) RecordSuccess(index int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index >= 0 && index < len(p.stats) {
		p.stats[index].Success++
		// A successful key is proven good: clear its cooldown so it is
		// preferred again next time (it likely still has the most credits).
		if index < len(p.cooldownUntil) {
			p.cooldownUntil[index] = time.Time{}
		}
		// Proven good: the next credit rejection starts the backoff over.
		if index < len(p.exhaustedStreak) {
			p.exhaustedStreak[index] = 0
		}
		// A 200 from upstream proves the key is usable RIGHT NOW, so a measured
		// balance below the stop threshold is a stale /usage reading (they lag
		// by hours). Without this, the stale value pins the key below
		// stopThreshold in currentLocked and only the 24h daily refresh can
		// bring it back - a full-day outage of keys that are actually fine.
		if p.measured[index] && index < len(p.remainingCredits) &&
			p.remainingCredits[index] != math.MaxInt64 && p.remainingCredits[index] < p.stopThreshold {
			p.remainingCredits[index] = math.MaxInt64 // unmeasured, assume plenty
		}
	}
}

func (p *KeyPool) RecordRejection(index int, kind string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch kind {
	case "exhausted":
		p.stats[index].Exhausted++
	case "rate":
		p.stats[index].RateLimited++
	case "auth":
		p.stats[index].Auth++
	case "retry":
		p.stats[index].Retries++
	default:
		panic("unknown rejection kind: " + kind)
	}
}

// Decrement subtracts cost from a key's remainingCredits (local estimate
// between refreshes). cost <= 0 is treated as 1 (a best-effort estimate when
// the response does not report creditsUsed). Never drops below 0.
func (p *KeyPool) Decrement(index int, cost int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.keys) {
		return
	}
	if cost <= 0 {
		cost = 1
	}
	rc := p.remainingCredits[index]
	if rc == math.MaxInt64 {
		return // unmeasured: don't estimate down from "infinite"
	}
	rc -= cost
	if rc < 0 {
		rc = 0
	}
	p.remainingCredits[index] = rc
}

// PredictedRemaining returns the pool's current predicted remaining credits
// for a key (or -1 for unmeasured). Keys never expose this on the wire; tests
// use it to verify stop-threshold enforcement for daily-capped providers.
func (p *KeyPool) PredictedRemaining(index int) int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.remainingCredits) {
		return -1
	}
	rc := p.remainingCredits[index]
	if rc == math.MaxInt64 {
		return -1
	}
	return rc
}

// StopThreshold returns the pool's hard floor (a key below this never serves).
func (p *KeyPool) StopThreshold() int64 { return p.stopThreshold }

// SetCredits records a real remainingCredits value from /v2/team/credit-usage.
//
// A refresh may only publish the balance it observed: callers that started an
// async /usage fetch must capture Generation first and pass it back here. A
// mismatch (the key was disabled or re-enabled while the fetch was in flight)
// drops the write, because the value belongs to an older state of the key. A
// disabled key additionally never receives a balance - Disable pins it to 0 so
// healthz/currentLocked cannot see "disabled but rich".
func (p *KeyPool) SetCredits(index int, credits int64) {
	p.SetCreditsIfGeneration(index, credits, p.Generation(index))
}

// SetCreditsIfGeneration is SetCredits guarded by the generation captured
// before the fetch started. gen == Generation(index) means the key state did
// not change in between. The unfenced SetCredits above reads the generation
// itself, which keeps startup seeding (buildProfiles) and tests working.
func (p *KeyPool) SetCreditsIfGeneration(index int, credits int64, gen uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.keys) {
		return false
	}
	if gen != p.gen[index] || p.disabled[index] {
		return false
	}
	if credits < 0 {
		credits = 0
	}
	p.remainingCredits[index] = credits
	return true
}

// ExhaustedStreak returns how many consecutive credit rejections key index has
// had since its last success (0 = last request succeeded or never failed).
func (p *KeyPool) ExhaustedStreak(index int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.exhaustedStreak) {
		return 0
	}
	return p.exhaustedStreak[index]
}

// Generation returns key index's current state generation. Capture it before
// an async balance fetch and pass it to SetCreditsIfGeneration.
func (p *KeyPool) Generation(index int) uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.gen) {
		return 0
	}
	return p.gen[index]
}

// Disable marks a key as credit-exhausted until t. A disabled key is skipped by
// Current/Advance. Use only for genuine credit exhaustion; never for 429/401/403.
func (p *KeyPool) Disable(index int, until time.Time) {
	p.DisableWithReason(index, until, "")
}

// DisableWithReason is Disable plus the reason surfaced on /status
// ("credit:432", "credit:fallback_capped", ...). Keeping the reason on the key
// is what lets an operator tell "capped to 1h for a re-check" apart from
// "locked until next month" without grepping the logs.
func (p *KeyPool) DisableWithReason(index int, until time.Time, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if index < 0 || index >= len(p.keys) {
		return
	}
	// Idempotent: a concurrent burst of requests can all get 432 for the same
	// key (Tavily has no per-key concurrency slot), and each one calling
	// disableUntilReset would ratchet exhaustedStreak several times inside one
	// second, jumping the 15m first re-probe straight to the 2h ceiling and
	// defeating the backoff it is supposed to drive. Only a real transition
	// into "disabled" counts as a new consecutive rejection, and a shorter
	// deadline never overwrites a longer one.
	if p.disabled[index] {
		if until.After(p.disabledUntil[index]) {
			p.disabledUntil[index] = until
			p.disabledReason[index] = reason
		}
		return
	}
	p.disabled[index] = true
	p.disabledUntil[index] = until
	p.disabledReason[index] = reason
	p.disabledAt[index] = time.Now().UTC()
	p.gen[index]++
	p.exhaustedStreak[index]++
	// A disabled key never carries a balance: leaving the old value would let
	// healthz report "rich but unusable" and mask an exhausted pool.
	p.remainingCredits[index] = 0
}

// AnyUsable reports whether at least one key can serve a request: non-disabled
// AND remainingCredits >= stopThreshold. /healthz uses this to return 503.
func (p *KeyPool) AnyUsable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.keys {
		if !p.disabled[i] && p.remainingCredits[i] >= p.stopThreshold {
			return true
		}
	}
	return false
}

// ReenableDue re-enables every disabled key whose disabledUntil is at or before
// now. Returns the count re-enabled. Because each key stores its own reset
// instant (fetched from that account's billing period), keys on different
// billing anniversaries come back online independently.
func (p *KeyPool) ReenableDue(now time.Time) int {
	return p.ReenableDueAtMost(now, 0)
}

// ReenableDueAtMost is ReenableDue with a per-tick cap (max <= 0 = unlimited).
//
// Why a cap: every re-enabled key becomes "unmeasured = plenty", so the very
// next client request measures it (EnsureMeasured) and, if the account is
// still capped, the 432 triggers two more /usage fetches (OnSwitchReason).
// Re-enabling a whole pool at once therefore fires up to 3N /usage calls
// within seconds, and Tavily rate-limits /usage to 10 per 10 minutes (the
// 2026-08-28 incident). Releasing one key per minute spreads that burst over
// minutes at the cost of a slower (but still bounded) recovery.
func (p *KeyPool) ReenableDueAtMost(now time.Time, max int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	// Oldest deadline first, so the per-tick cap cannot starve a key.
	order := make([]int, 0, len(p.disabled))
	for i := range p.disabled {
		if p.disabled[i] && !p.disabledUntil[i].IsZero() && !p.disabledUntil[i].After(now) {
			order = append(order, i)
		}
	}
	sort.Slice(order, func(a, b int) bool {
		return p.disabledUntil[order[a]].Before(p.disabledUntil[order[b]])
	})
	for _, i := range order {
		if max > 0 && n >= max {
			break
		}
		p.disabled[i] = false
		p.disabledUntil[i] = time.Time{}
		p.disabledReason[i] = ""
		p.disabledAt[i] = time.Time{}
		p.gen[i]++
		// credits will be corrected by the next refresh; mark unmeasured so
		// the key is immediately considered usable again.
		p.remainingCredits[i] = math.MaxInt64
		n++
	}
	return n
}

func maskKey(k string) string {
	if len(k) <= 4 {
		return k
	}
	return k[len(k)-4:]
}

func (p *KeyPool) Snapshot() PoolSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	keys := make([]keySnapshot, len(p.keys))
	var next time.Time
	for i, k := range p.keys {
		ks := keySnapshot{
			Index:    i,
			Last4:    maskKey(k),
			Stats:    p.stats[i],
			Disabled: p.disabled[i],
		}
		if p.disabled[i] {
			ks.DisabledUntil = p.disabledUntil[i]
			ks.DisabledReason = p.disabledReason[i]
			ks.DisabledAt = p.disabledAt[i]
			if !p.disabledUntil[i].IsZero() && (next.IsZero() || p.disabledUntil[i].Before(next)) {
				next = p.disabledUntil[i]
			}
		}
		ks.ExhaustedStreak = p.exhaustedStreak[i]
		rc := p.remainingCredits[i]
		if rc == math.MaxInt64 {
			ks.RemainingCredits = -1 // signal "unmeasured" to clients
		} else {
			ks.RemainingCredits = rc
		}
		keys[i] = ks
	}
	return PoolSnapshot{PoolSize: len(p.keys), CurrentIndex: p.cursor, NextReenable: next, Keys: keys}
}
