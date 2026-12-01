package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The 2026-12-01 incident: a 432 that arrived just after the monthly reset was
// treated as "out until next month", taking the whole Tavily pool offline.
//
// Timeline reproduced verbatim from the production log:
//
//	2026-12-01T00:00:02Z re-enabled credit-disabled keys count=4
//	2026-12-01T01:12:59Z rotating key profile=tavily from=0 reason=status 432
//	2026-12-01T01:12:59Z key credit-disabled until reset profile=tavily key=0
//
// With the cap the same event disables for one hour, and the keys were in fact
// healthy the whole time.
func TestDisableUntilReset_IncidentBoundary432(t *testing.T) {
	now := time.Date(2026, 12, 1, 1, 12, 59, 0, time.UTC)

	cases := []struct {
		name    string
		cap     time.Duration
		recheck time.Duration
		offset  int
		want    time.Time
		wantSrc string
	}{
		{
			name:    "legacy: 0 + UTC trusts the guessed reset (reproduces the bug)",
			cap:     0,
			offset:  0,
			want:    time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC),
			wantSrc: "fallback",
		},
		{
			name:    "legacy offset alone already avoids the month lock",
			cap:     0,
			offset:  -12,
			want:    time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
			wantSrc: "fallback",
		},
		{
			name:    "UTC-12 + 15m first re-probe",
			cap:     2 * time.Hour,
			recheck: 15 * time.Minute,
			offset:  -12,
			want:    now.Add(15 * time.Minute),
			wantSrc: "fallback_capped",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pool := NewKeyPool([]string{"tv-a"})
			pool.SetThresholds(10, 2)
			p := &Profile{
				Name: "tavily", CreditResetDay: 1, CreditDisableMax: tc.cap,
				CreditRecheckBase: tc.recheck, CreditResetUTCOffset: tc.offset, pool: pool,
			}

			until, source := disableUntilReset(p, nil, 0, "tv-a", now, newLogger("error"))
			if !until.Equal(tc.want) {
				t.Fatalf("until = %v, want %v", until, tc.want)
			}
			if source != tc.wantSrc {
				t.Fatalf("source = %q, want %q", source, tc.wantSrc)
			}
			k := pool.Snapshot().Keys[0]
			if !k.Disabled {
				t.Fatal("key should be disabled")
			}
			if !k.DisabledUntil.Equal(tc.want) {
				t.Fatalf("pool DisabledUntil = %v, want %v", k.DisabledUntil, tc.want)
			}
			if k.DisabledReason != "credit:"+tc.wantSrc {
				t.Fatalf("DisabledReason = %q, want %q", k.DisabledReason, "credit:"+tc.wantSrc)
			}
		})
	}
}

// A real billing-period end is authoritative and must never be capped; a stale
// one (already in the past) must fall back to the capped guess instead of
// disabling a key with an expired deadline.
func TestDisableUntilReset_PeriodEndNotCapped_PastEndCapped(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	future := now.AddDate(0, 0, 20)
	periodEnd := future.Format(time.RFC3339)

	var serveStale bool
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		end := periodEnd
		if serveStale {
			end = now.AddDate(0, 0, -3).Format(time.RFC3339)
		}
		_, _ = w.Write([]byte(`{"success":true,"data":{"remainingCredits":0,"billingPeriodEnd":"` + end + `"}}`))
	}))
	defer fake.Close()

	newFC := func() *Profile {
		pool := NewKeyPool([]string{"fc-a"})
		pool.SetThresholds(10, 2)
		return &Profile{
			Name: "firecrawl", Upstream: fake.URL, CreditResetDay: 1,
			CreditDisableMax: time.Hour, CreditRecheckBase: 15 * time.Minute,
			CreditResetUTCOffset: -12, pool: pool,
		}
	}

	p := newFC()
	until, source := disableUntilReset(p, fake.Client(), 0, "fc-a", now, newLogger("error"))
	if source != "period_end" {
		t.Fatalf("source = %q, want period_end", source)
	}
	if !until.Equal(future) {
		t.Fatalf("real periodEnd was altered: got %v, want %v", until, future)
	}

	serveStale = true
	p = newFC()
	until, source = disableUntilReset(p, fake.Client(), 0, "fc-a", now, newLogger("error"))
	if source != "fallback_capped" {
		t.Fatalf("stale periodEnd should fall back to the capped guess, got source %q", source)
	}
	// A stale period end must not be trusted, but it also must not fall through
	// to the uncapped monthly guess: the first re-probe is the backoff base.
	if d := until.Sub(now); d < 14*time.Minute || d > 16*time.Minute {
		t.Fatalf("stale periodEnd produced a %v window, want the 15m re-probe base", d)
	}
	if fallbackReset(now, 1, 0).Equal(until) {
		t.Fatal("stale periodEnd fell through to the uncapped monthly guess")
	}
}

// End-to-end: every key 432s just after the monthly reset. The pool must 503
// with a near-future re-check, not a month-long lock, and must recover on its
// own once the window elapses.
func TestRotator_Tavily432BoundaryNotMonthLocked(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/usage" {
			_, _ = w.Write([]byte(`{"key":{"usage":0,"limit":null},"account":{"plan_usage":0,"plan_limit":1000}}`))
			return
		}
		w.WriteHeader(432)
		_, _ = w.Write([]byte(`{"detail":{"error":"This request exceeds your plan's set usage limit."}}`))
	}))
	defer fake.Close()

	cfg := cfgFor(fake)
	cfg.CreditResetDay = 1
	cfg.CreditDisableMax = 2 * time.Hour
	cfg.CreditDisableMaxSec = 7200
	cfg.CreditRecheckBase = 15 * time.Minute
	cfg.CreditResetUTCOffset = -12
	tavPool := NewKeyPool([]string{"tv-a", "tv-b", "tv-c"})
	tavPool.SetThresholds(10, 2)
	tv := &Profile{
		Name: "tavily", RoutePrefix: "/tavily", Upstream: fake.URL,
		UpstreamHost: httptestURLHost(fake.URL), CreditResetDay: 1,
		CreditDisableMax: 2 * time.Hour, CreditRecheckBase: 15 * time.Minute,
		CreditResetUTCOffset: -12, pool: tavPool,
	}
	r := newRotator(cfg, []*Profile{tv}, fake.Client(), newLogger("error"))

	before := time.Now().UTC()
	w := post(t, r, "/tavily/search", `{"query":"x"}`)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	if ra := w.Header().Get("Retry-After"); ra == "" {
		t.Error("503 should carry a Retry-After hint")
	}

	snap := tavPool.Snapshot()
	for _, k := range snap.Keys {
		if !k.Disabled {
			t.Fatalf("key%d should be disabled", k.Index)
		}
		d := k.DisabledUntil.Sub(before)
		if d > 16*time.Minute {
			t.Fatalf("key%d locked for %v (month-lock / backoff regressed), want ~15m", k.Index, d)
		}
		if k.DisabledReason != "credit:fallback_capped" {
			t.Fatalf("key%d reason = %q, want credit:fallback_capped", k.Index, k.DisabledReason)
		}
	}
	if !snap.NextReenable.After(before) {
		t.Fatalf("NextReenable = %v, want a future instant", snap.NextReenable)
	}

	// The first re-probe window expires: keys come back without a restart.
	if n := tavPool.ReenableDueAtMost(before.Add(16*time.Minute), 1); n != 1 {
		t.Fatalf("first canary tick re-enabled %d keys, want exactly 1", n)
	}
	if n := tavPool.ReenableDueAtMost(before.Add(17*time.Minute), 0); n != 2 {
		t.Fatalf("second tick re-enabled %d keys, want the remaining 2", n)
	}
	if idx, _ := tavPool.Current(); idx < 0 {
		t.Fatal("pool should report a usable key after the cap expires")
	}
}

// buildProfiles has seven otherwise-identical Profile literals. A missed copy
// silently gives one provider the legacy month-long behaviour, so assert the
// knob actually reaches every profile.
func TestBuildProfiles_CreditDisableMaxPropagates(t *testing.T) {
	cases := []struct {
		env  string
		want time.Duration
	}{
		{"", 2 * time.Hour},
		{"0", 0},
		{"900", 15 * time.Minute},
	}
	for _, tc := range cases {
		t.Setenv("FIRECRAWL_API_KEYS", "fc-a")
		t.Setenv("TAVILY_API_KEYS", "tv-a")
		t.Setenv("APIFY_API_KEYS", "ap-a")
		t.Setenv("EXA_API_KEYS", "ex-a")
		t.Setenv("FMP_API_KEYS", "fmp-a")
		t.Setenv("ALPHAVANTAGE_API_KEYS", "av-a")
		t.Setenv("MARKETAUX_API_KEYS", "mx-a")
		t.Setenv("CREDIT_DISABLE_MAX_SEC", tc.env)

		cfg, err := LoadConfig()
		if err != nil {
			t.Fatalf("env=%q: %v", tc.env, err)
		}
		profiles := buildProfiles(cfg)
		if len(profiles) != 7 {
			t.Fatalf("env=%q: got %d profiles, want 7", tc.env, len(profiles))
		}
		for _, p := range profiles {
			if p.CreditDisableMax != tc.want {
				t.Fatalf("env=%q: profile %q CreditDisableMax = %v, want %v", tc.env, p.Name, p.CreditDisableMax, tc.want)
			}
		}
	}
}

func TestLoadConfig_creditDisableMaxValidation(t *testing.T) {
	bad := map[string]string{
		"-1":  "must be 0 (legacy",
		"30":  "must be 0 (legacy",
		"abc": "not an integer",
	}
	for env, wantSub := range bad {
		t.Setenv("FIRECRAWL_API_KEYS", "fc-a")
		t.Setenv("CREDIT_DISABLE_MAX_SEC", env)
		_, err := LoadConfig()
		if err == nil {
			t.Fatalf("CREDIT_DISABLE_MAX_SEC=%q should be rejected", env)
		}
		if !contains(err.Error(), wantSub) {
			t.Fatalf("CREDIT_DISABLE_MAX_SEC=%q error = %q, want it to contain %q", env, err.Error(), wantSub)
		}
	}
}

// A background /usage refresh that started before the key was disabled must not
// publish its balance afterwards. Before the generation guard this produced a
// "disabled but rich" key (healthz says fine, every request 432s) and, in the
// opposite order, "enabled but 0 credits" until the 24h daily refresh.
func TestKeyPool_SetCreditsGenerationGuard(t *testing.T) {
	p := NewKeyPool([]string{"tv-a"})
	p.SetThresholds(10, 2)

	gen := p.Generation(0)
	p.DisableWithReason(0, time.Now().Add(time.Hour), "credit:432")
	if p.SetCreditsIfGeneration(0, 1000, gen) {
		t.Fatal("stale refresh landed on a disabled key")
	}
	if got := p.Snapshot().Keys[0].RemainingCredits; got != 0 {
		t.Fatalf("disabled key credits = %d, want 0", got)
	}

	// After a re-enable the generation moves again: a refresh captured before
	// the re-enable must not publish either.
	p.ReenableDueAtMost(time.Now().Add(2*time.Hour), 0)
	gen = p.Generation(0)
	p.DisableWithReason(0, time.Now().Add(time.Hour), "credit:432")
	if p.SetCreditsIfGeneration(0, 500, gen) {
		t.Fatal("refresh captured before the re-disable resurrected the key")
	}

	// A fresh generation still applies.
	p.ReenableDueAtMost(time.Now().Add(3*time.Hour), 0)
	if !p.SetCreditsIfGeneration(0, 1234, p.Generation(0)) {
		t.Fatal("current-generation refresh should apply")
	}
	if got := p.Snapshot().Keys[0].RemainingCredits; got != 1234 {
		t.Fatalf("credits = %d, want 1234", got)
	}
}

// Releasing a whole pool in one tick is what blows Tavily's /usage budget.
func TestReenableDueAtMost_CanaryOrder(t *testing.T) {
	p := NewKeyPool([]string{"a", "b", "c"})
	p.SetThresholds(10, 2)
	now := time.Now().UTC()
	p.Disable(0, now.Add(3*time.Minute))
	p.Disable(1, now.Add(time.Minute))
	p.Disable(2, now.Add(2*time.Minute))

	if n := p.ReenableDueAtMost(now.Add(5*time.Minute), 1); n != 1 {
		t.Fatalf("first tick released %d, want 1", n)
	}
	if k := p.Snapshot().Keys[1]; k.Disabled {
		t.Fatal("earliest deadline (key1) should be released first")
	}
	if n := p.ReenableDueAtMost(now.Add(6*time.Minute), 1); n != 1 {
		t.Fatalf("second tick released %d, want 1", n)
	}
	if k := p.Snapshot().Keys[2]; k.Disabled {
		t.Fatal("key2 should be released second")
	}
	if n := p.ReenableDueAtMost(now.Add(7*time.Minute), 0); n != 1 {
		t.Fatalf("final uncapped tick released %d, want 1", n)
	}
}

// /status must answer "why and until when", which the incident lacked.
func TestStatus_ShowsDisableReasonAndNextReenable(t *testing.T) {
	pool := NewKeyPool([]string{"tv-abcd"})
	pool.SetThresholds(10, 2)
	until := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)
	pool.DisableWithReason(0, until, "credit:fallback_capped")
	fc := NewKeyPool([]string{"fc-efgh"})
	fc.SetThresholds(10, 2)
	profiles := []*Profile{
		{Name: "firecrawl", pool: fc},
		{Name: "tavily", pool: pool},
	}
	w := httptest.NewRecorder()
	statusHandler(profiles)(w, httptest.NewRequest("GET", "/status", nil))
	body := w.Body.String()
	for _, want := range []string{`"disabledReason":"credit:fallback_capped"`, `"nextReenable"`, `"disabledAt"`} {
		if !contains(body, want) {
			t.Fatalf("/status body missing %s: %s", want, body)
		}
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// The re-probe backoff: a first rejection retries in minutes (a reset-boundary
// lag clears fast), and each consecutive rejection without a success backs off
// geometrically up to the ceiling, so a genuinely dead key stops costing
// requests instead of being probed forever at the same rate.
func TestDisableUntilReset_RecheckBackoff(t *testing.T) {
	now := time.Date(2026, 12, 1, 1, 12, 59, 0, time.UTC)
	pool := NewKeyPool([]string{"tv-a"})
	pool.SetThresholds(10, 2)
	p := &Profile{
		Name: "tavily", CreditResetDay: 1, CreditResetUTCOffset: -12,
		CreditRecheckBase: 15 * time.Minute, CreditDisableMax: 2 * time.Hour, pool: pool,
	}

	want := []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 2 * time.Hour}
	for i, w := range want {
		until, source := disableUntilReset(p, nil, 0, "tv-a", now, newLogger("error"))
		if source != "fallback_capped" {
			t.Fatalf("step %d: source = %q, want fallback_capped", i, source)
		}
		if d := until.Sub(now); d != w {
			t.Fatalf("step %d: window = %v, want %v (streak=%d)", i, d, w, pool.ExhaustedStreak(0))
		}
		// Simulate the key coming back and being rejected again.
		pool.ReenableDueAtMost(until.Add(time.Second), 0)
	}

	// A success resets the streak, so the next rejection is fast again.
	pool.ReenableDueAtMost(now.Add(24*time.Hour), 0)
	pool.RecordSuccess(0)
	if got := pool.ExhaustedStreak(0); got != 0 {
		t.Fatalf("streak after success = %d, want 0", got)
	}
	until, _ := disableUntilReset(p, nil, 0, "tv-a", now, newLogger("error"))
	if d := until.Sub(now); d != 15*time.Minute {
		t.Fatalf("window after success = %v, want the 15m base", d)
	}
}

// A guessed reset must never be trusted for a month even with the legacy
// ceiling of 0, as long as the timezone offset is in play.
func TestDisableUntilReset_TimezoneAlonePreventsMonthLock(t *testing.T) {
	now := time.Date(2026, 12, 1, 1, 12, 59, 0, time.UTC)
	for _, cap := range []time.Duration{0, 2 * time.Hour} {
		pool := NewKeyPool([]string{"tv-a"})
		pool.SetThresholds(10, 2)
		p := &Profile{
			Name: "tavily", CreditResetDay: 1, CreditResetUTCOffset: -12,
			CreditRecheckBase: 15 * time.Minute, CreditDisableMax: cap, pool: pool,
		}
		until, _ := disableUntilReset(p, nil, 0, "tv-a", now, newLogger("error"))
		if until.Sub(now) > 24*time.Hour {
			t.Fatalf("cap=%v: locked for %v, want out within a day", cap, until.Sub(now))
		}
	}
}
