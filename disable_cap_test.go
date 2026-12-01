package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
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
// /status must describe a HEALTHY pool without inventing instants, and a
// disabled one with exact ones.
//
// The previous version of this test only asserted the substrings existed, so it
// passed while every healthy key serialised "disabledUntil":"0001-01-01T00...Z"
// and every healthy pool reported a nextReenable in year 1 - because Go's
// omitempty does not drop struct zero values. A "field is present" assertion is
// not a contract assertion; these are parsed values.
func TestStatus_OmitsDisableFieldsWhenHealthy(t *testing.T) {
	fc := NewKeyPool([]string{"fc-efgh"})
	fc.SetThresholds(10, 2)
	profiles := []*Profile{{Name: "firecrawl", pool: fc}}

	w := httptest.NewRecorder()
	statusHandler(profiles)(w, httptest.NewRequest("GET", "/status", nil))
	body := w.Body.String()

	if contains(body, "0001-01-01") {
		t.Fatalf("/status leaked a zero time for a healthy pool: %s", body)
	}
	for _, banned := range []string{`"nextReenable"`, `"disabledUntil"`, `"disabledAt"`} {
		if contains(body, banned) {
			t.Fatalf("/status included %s for a healthy pool: %s", banned, body)
		}
	}
}

func TestStatus_ShowsExactDisableValues(t *testing.T) {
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

	var got struct {
		Profiles map[string]struct {
			NextReenable string `json:"nextReenable"`
			Keys         []struct {
				Disabled       bool   `json:"disabled"`
				DisabledUntil  string `json:"disabledUntil"`
				DisabledAt     string `json:"disabledAt"`
				DisabledReason string `json:"disabledReason"`
				Exhausted      int    `json:"exhaustedStreak"`
			} `json:"keys"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("bad JSON: %v (%s)", err, w.Body.String())
	}
	tv := got.Profiles["tavily"]
	if want := until.Format(time.RFC3339); tv.NextReenable != want {
		t.Fatalf("nextReenable = %q, want %q", tv.NextReenable, want)
	}
	k := tv.Keys[0]
	if !k.Disabled || k.DisabledUntil != until.Format(time.RFC3339) || k.DisabledReason != "credit:fallback_capped" {
		t.Fatalf("disabled key = %+v, want until=%v reason=credit:fallback_capped", k, until)
	}
	if _, err := time.Parse(time.RFC3339, k.DisabledAt); err != nil {
		t.Fatalf("disabledAt = %q, want a parseable timestamp: %v", k.DisabledAt, err)
	}
	if k.Exhausted != 1 {
		t.Fatalf("exhaustedStreak = %d, want 1", k.Exhausted)
	}
	// The healthy profile must still carry no disable fields.
	if fcProfile := got.Profiles["firecrawl"]; fcProfile.NextReenable != "" {
		t.Fatalf("healthy pool nextReenable = %q, want empty", fcProfile.NextReenable)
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

// A stale /usage reading must not strand a key that upstream just served.
//
// /usage lags by hours (measured 2026-12-01: usage from ~09:00Z only appeared at
// ~16:5xZ). After a monthly rollover the lagging counter can still report the
// PREVIOUS month's exhausted balance, so a freshly re-enabled key measures as
// "0 remaining" while /search happily returns 200. Without a correction the key
// sits below stopThreshold in currentLocked and nobody re-measures it - the
// daily refresh that would fix it is itself postponed by the measurement - so a
// pool of perfectly healthy keys stays dark for up to 24h.
func TestKeyPool_SuccessClearsStaleLowBalance(t *testing.T) {
	for _, measured := range []bool{true, false} {
		p := NewKeyPool([]string{"tv-a"})
		p.SetThresholds(10, 2)
		p.SetMeasured(measured)
		p.SetCredits(0, 0) // stale reading: previous month's exhaustion

		if idx, _ := p.Current(); idx >= 0 {
			t.Fatalf("measured=%v: key below stop threshold must not be selected", measured)
		}
		p.RecordSuccess(0)
		idx, _ := p.Current()
		if measured {
			if idx != 0 {
				t.Fatalf("measured=true: a 200 must clear the stale balance, Current() = %d", idx)
			}
		} else if idx >= 0 {
			// Locally-accounted balances (exa/finance) are authoritative: a
			// success must NOT resurrect a key whose budget is spent.
			t.Fatalf("measured=false: local accounting must stay authoritative, got idx %d", idx)
		}
	}
}

// CREDIT_DISABLE_MAX_SEC=0 is documented as the rollback switch ("trust the
// guessed reset day"). It must actually restore that behaviour: an accidental
// `if window > 0` kept the capped path alive, so setting 0 produced a
// 64*base window instead of the legacy month.
func TestDisableUntilReset_LegacyZeroCapTrustsGuess(t *testing.T) {
	now := time.Date(2026, 12, 1, 1, 12, 59, 0, time.UTC)
	pool := NewKeyPool([]string{"tv-a"})
	pool.SetThresholds(10, 2)
	p := &Profile{
		Name: "tavily", CreditResetDay: 1, CreditResetUTCOffset: 0,
		CreditRecheckBase: 15 * time.Minute, CreditDisableMax: 0, pool: pool,
	}
	until, source := disableUntilReset(p, nil, 0, "tv-a", now, newLogger("error"))
	if source != "fallback" {
		t.Fatalf("source = %q, want fallback (legacy must not cap)", source)
	}
	if want := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC); !until.Equal(want) {
		t.Fatalf("until = %v, want %v (legacy trusts the guessed reset day)", until, want)
	}
}

// CREDIT_RESET_DAY=31 in a short month must clamp to the last day instead of
// normalising forward into the NEXT month (Go's time.Date turns Feb 31 into
// Mar 3), which would silently skip a reset window.
func TestFallbackReset_ClampsToMonthEnd(t *testing.T) {
	loc := time.UTC
	// Non-leap February, evaluated from Jan 31 -> the February reset is Feb 28.
	now := time.Date(2027, 1, 31, 13, 0, 0, 0, loc)
	got := fallbackReset(now, 31, 0)
	if want := time.Date(2027, 2, 28, 0, 0, 0, 0, loc); !got.Equal(want) {
		t.Fatalf("fallbackReset(31) = %v, want %v (clamped to Feb 28)", got, want)
	}
	// From Feb 1 the same day-31 request must land on Feb 28, not Mar 3.
	got = fallbackReset(time.Date(2027, 2, 1, 0, 0, 0, 0, loc), 31, 0)
	if want := time.Date(2027, 2, 28, 0, 0, 0, 0, loc); !got.Equal(want) {
		t.Fatalf("fallbackReset(31) from Feb 1 = %v, want %v", got, want)
	}
}

// A concurrent burst of 432s on the SAME key must not ratchet the backoff: the
// pool has no per-key concurrency slot, so several requests can be rejected at
// once, and each one must not count as a new consecutive exhaustion.
func TestKeyPool_DisableIsIdempotent(t *testing.T) {
	p := NewKeyPool([]string{"tv-a"})
	p.SetThresholds(10, 2)
	first := time.Now().Add(15 * time.Minute)
	p.DisableWithReason(0, first, "credit:fallback_capped")
	for i := 0; i < 5; i++ {
		p.DisableWithReason(0, time.Now().Add(time.Minute), "credit:fallback_capped")
	}
	if got := p.ExhaustedStreak(0); got != 1 {
		t.Fatalf("streak = %d, want 1 (a burst is one rejection, not six)", got)
	}
	if k := p.Snapshot().Keys[0]; !k.DisabledUntil.Equal(first) {
		t.Fatalf("disabledUntil = %v, want the longer deadline %v", k.DisabledUntil, first)
	}
}

// Both new knobs must reach every profile: a missed copy silently falls back to
// zero values, which disables the ceiling (month-long lock) or the timezone fix.
func TestBuildProfiles_AllCreditKnobsPropagate(t *testing.T) {
	t.Setenv("FIRECRAWL_API_KEYS", "fc-a")
	t.Setenv("TAVILY_API_KEYS", "tv-a")
	t.Setenv("APIFY_API_KEYS", "ap-a")
	t.Setenv("EXA_API_KEYS", "ex-a")
	t.Setenv("FMP_API_KEYS", "fmp-a")
	t.Setenv("ALPHAVANTAGE_API_KEYS", "av-a")
	t.Setenv("MARKETAUX_API_KEYS", "mx-a")
	t.Setenv("CREDIT_RESET_UTC_OFFSET_HOURS", "5")
	t.Setenv("CREDIT_DISABLE_RECHECK_SEC", "300")
	t.Setenv("CREDIT_DISABLE_MAX_SEC", "600")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("%v", err)
	}
	profiles := buildProfiles(cfg)
	if len(profiles) != 7 {
		t.Fatalf("got %d profiles, want 7", len(profiles))
	}
	for _, p := range profiles {
		if p.CreditResetUTCOffset != 5 {
			t.Fatalf("profile %q offset = %d, want 5", p.Name, p.CreditResetUTCOffset)
		}
		if p.CreditRecheckBase != 5*time.Minute {
			t.Fatalf("profile %q recheck = %v, want 5m", p.Name, p.CreditRecheckBase)
		}
		if p.CreditDisableMax != 10*time.Minute {
			t.Fatalf("profile %q max = %v, want 10m", p.Name, p.CreditDisableMax)
		}
	}
}

func TestLoadConfig_newCreditKnobValidation(t *testing.T) {
	cases := []struct{ env, val string }{
		{"CREDIT_RESET_UTC_OFFSET_HOURS", "-13"},
		{"CREDIT_RESET_UTC_OFFSET_HOURS", "15"},
		{"CREDIT_DISABLE_RECHECK_SEC", "59"},
		{"CREDIT_DISABLE_MAX_SEC", "9999999999"},
	}
	for _, tc := range cases {
		t.Setenv("FIRECRAWL_API_KEYS", "fc-a")
		t.Setenv(tc.env, tc.val)
		if _, err := LoadConfig(); err == nil {
			t.Fatalf("%s=%s should be rejected", tc.env, tc.val)
		}
	}
	// recheck above the ceiling must be rejected too.
	t.Setenv("FIRECRAWL_API_KEYS", "fc-a")
	t.Setenv("CREDIT_DISABLE_MAX_SEC", "600")
	t.Setenv("CREDIT_DISABLE_RECHECK_SEC", "601")
	if _, err := LoadConfig(); err == nil {
		t.Fatal("recheck > max should be rejected")
	}
}

// A 432 on a key disables it, so by the time OnSwitchReason runs, the
// rotated-OFF side is already disabled and re-reading its balance buys nothing
// while spending Tavily's /usage budget (10 requests / 10 minutes). The guard
// used to live in OnSwitch, which no caller invokes - i.e. the optimisation was
// documented, dead, and the storm it was meant to prevent was still live.
func TestRefresher_OnSwitchReason_SkipsDisabledKey(t *testing.T) {
	var usageHits int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&usageHits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"key":{"usage":0,"limit":null},"account":{"plan_usage":0,"plan_limit":1000}}`))
	}))
	defer fake.Close()

	pool := NewKeyPool([]string{"tv-a", "tv-b"})
	pool.SetThresholds(10, 2)
	p := &Profile{
		Name: "tavily", RoutePrefix: "/tavily", Upstream: fake.URL,
		UpstreamHost: httptestURLHost(fake.URL), CreditResetDay: 1, pool: pool,
	}
	r := NewRefresher(p, fake.Client(), Config{}, newLogger("error"))

	pool.DisableWithReason(0, time.Now().Add(time.Hour), "credit:fallback_capped")
	r.OnSwitchReason(0, 1, 432)

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) && atomic.LoadInt32(&usageHits) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond)

	// Only the enabled key (index 1) may be refreshed: exactly one /usage call.
	if got := atomic.LoadInt32(&usageHits); got != 1 {
		t.Fatalf("/usage hits = %d, want 1 (the disabled key must not be refreshed)", got)
	}
}
