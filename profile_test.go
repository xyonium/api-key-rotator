package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func profilesForTest() []*Profile {
	fc := &Profile{Name: "firecrawl", RoutePrefix: "", pool: NewKeyPool([]string{"fc-a"})}
	tv := &Profile{Name: "tavily", RoutePrefix: "/tavily", pool: NewKeyPool([]string{"tvly-a"})}
	ap := &Profile{Name: "apify", RoutePrefix: "/apify", KeepPrefix: false, AuthQueryParam: "token", pool: NewKeyPool([]string{"apify-a"})}
	ex := &Profile{Name: "exa", RoutePrefix: "/exa", AuthHeader: "x-api-key", pool: NewKeyPool([]string{"exa-a"})}
	return []*Profile{fc, tv, ap, ex}
}

func TestMatchProfile(t *testing.T) {
	profiles := profilesForTest()
	cases := []struct {
		path         string
		wantName     string
		wantStripped string
		wantOK       bool
	}{
		{"/v2/scrape", "firecrawl", "/v2/scrape", true},
		{"/tavily/search", "tavily", "/search", true},
		{"/tavily/extract", "tavily", "/extract", true},
		{"/tavily", "tavily", "/", true},
		{"/tavilyfoo/search", "firecrawl", "/tavilyfoo/search", true},                                         // no segment boundary -> default
		{"/apify/v2/acts/u~a/run-sync-get-dataset-items", "apify", "/v2/acts/u~a/run-sync-get-dataset-items", true}, // stripped
		{"/apify", "apify", "/", true},                                                                              // exact match -> bare root
		{"/apifyfoo/x", "firecrawl", "/apifyfoo/x", true},                                                           // no segment boundary -> default
		{"/v2/acts/u~a/run-sync-get-dataset-items", "firecrawl", "/v2/acts/u~a/run-sync-get-dataset-items", true},   // old bare path no longer routes to apify
		{"/exa/search", "exa", "/search", true},
		{"/exa", "exa", "/", true},
		{"/exafoo/search", "firecrawl", "/exafoo/search", true}, // no segment boundary -> default
		{"/", "firecrawl", "/", true},
	}
	for _, c := range cases {
		p, stripped, ok := matchProfile(profiles, c.path, true)
		if !ok || p.Name != c.wantName || stripped != c.wantStripped {
			t.Errorf("matchProfile(%q) = (%v, %q, %v), want (%s, %q, true)",
				c.path, p, stripped, ok, c.wantName, c.wantStripped)
		}
	}
}

func TestMatchProfile_unconfiguredPrefixFallsToDefault(t *testing.T) {
	// Only the firecrawl profile configured: /tavily/... falls through to the
	// default profile (byte-compat: single-profile deployments change nothing).
	profiles := []*Profile{{Name: "firecrawl", RoutePrefix: "", pool: NewKeyPool([]string{"fc-a"})}}
	p, stripped, ok := matchProfile(profiles, "/tavily/search", true)
	if !ok || p.Name != "firecrawl" || stripped != "/tavily/search" {
		t.Fatalf("matchProfile = (%v, %q, %v), want firecrawl default fallthrough", p, stripped, ok)
	}
}

func profilesForPrefixTest() []*Profile {
	fc := &Profile{Name: "firecrawl", RoutePrefix: "/firecrawl", pool: NewKeyPool([]string{"fc-a"})}
	tv := &Profile{Name: "tavily", RoutePrefix: "/tavily", pool: NewKeyPool([]string{"tvly-a"})}
	return []*Profile{fc, tv}
}

func TestMatchProfile_firecrawlPrefixStripped(t *testing.T) {
	// The /firecrawl prefix routes to the firecrawl profile and is stripped.
	profiles := profilesForPrefixTest()
	cases := []struct {
		path         string
		wantStripped string
	}{
		{"/firecrawl", "/"},
		{"/firecrawl/v2/scrape", "/v2/scrape"},
		{"/firecrawl/v2/search", "/v2/search"},
		{"/firecrawl/v2/crawl/abc", "/v2/crawl/abc"},
		{"/firecrawl/v1/scrape", "/v1/scrape"},
	}
	for _, c := range cases {
		p, stripped, ok := matchProfile(profiles, c.path, true)
		if !ok || p.Name != "firecrawl" || stripped != c.wantStripped {
			t.Errorf("matchProfile(%q) = (%v, %q, %v), want (firecrawl, %q, true)",
				c.path, p, stripped, ok, c.wantStripped)
		}
	}
}

func TestMatchProfile_firecrawlLegacyFallbackOn(t *testing.T) {
	// Legacy fallback kept on: unrecognized paths still go to firecrawl
	// (unstripped), exactly the historic behaviour while callers migrate.
	profiles := profilesForPrefixTest()
	cases := []string{"/v2/scrape", "/v1/scrape", "/tav/foo", "/"}
	for _, path := range cases {
		p, stripped, ok := matchProfile(profiles, path, true)
		if !ok || p.Name != "firecrawl" || stripped != path {
			t.Errorf("matchProfile(%q, legacy=true) = (%v, %q, %v), want (firecrawl, %q, true)",
				path, p, stripped, ok, path)
		}
	}
	// Explicit-prefixed profiles still match first.
	p, stripped, ok := matchProfile(profiles, "/tavily/search", true)
	if !ok || p.Name != "tavily" || stripped != "/search" {
		t.Errorf("matchProfile /tavily/search = (%v, %q, %v), want (tavily, /search, true)", p, stripped, ok)
	}
}

func TestMatchProfile_firecrawlLegacyFallbackOff(t *testing.T) {
	// Legacy fallback off: unrecognized paths return ok=false.
	profiles := profilesForPrefixTest()
	for _, path := range []string{"/v2/scrape", "/v1/scrape", "/tav/foo", "/"} {
		p, _, ok := matchProfile(profiles, path, false)
		if ok || p != nil {
			t.Errorf("matchProfile(%q, legacy=false) = (%v,_,%v), want (nil,_,false)", path, p, ok)
		}
	}
	// Explicit prefixes still work.
	p, stripped, ok := matchProfile(profiles, "/tavily/search", false)
	if !ok || p.Name != "tavily" || stripped != "/search" {
		t.Errorf("matchProfile /tavily/search = (%v, %q, %v), want (tavily, /search, true)", p, stripped, ok)
	}
	p, stripped, ok = matchProfile(profiles, "/firecrawl/v2/scrape", false)
	if !ok || p.Name != "firecrawl" || stripped != "/v2/scrape" {
		t.Errorf("matchProfile /firecrawl/v2/scrape = (%v, %q, %v), want (firecrawl, /v2/scrape, true)", p, stripped, ok)
	}
}

func TestProfile_shouldRotate_firecrawl(t *testing.T) {
	p := &Profile{Name: "firecrawl"}
	for _, st := range []int{401, 402, 429} {
		if rotate, _ := p.shouldRotate(st, nil); !rotate {
			t.Errorf("firecrawl shouldRotate(%d) = false, want true", st)
		}
	}
	if rotate, _ := p.shouldRotate(403, nil); rotate {
		t.Error("firecrawl shouldRotate(403) = true, want false (transient)")
	}
	// Failure envelope with denylist phrase still rotates on 200.
	body := []byte(`{"success":false,"error":"rate limit exceeded"}`)
	if rotate, _ := p.shouldRotate(200, body); !rotate {
		t.Error("firecrawl shouldRotate(200, failure envelope) = false, want true")
	}
	// success:true NEVER rotates, even with denylist words in content.
	ok := []byte(`{"success":true,"data":[{"markdown":"payment required here"}]}`)
	if rotate, _ := p.shouldRotate(200, ok); rotate {
		t.Error("firecrawl shouldRotate(200, success:true) = true, want false")
	}
}

func TestProfile_shouldRotate_tavily(t *testing.T) {
	p := &Profile{Name: "tavily"}
	for _, st := range []int{401, 429, 432, 433} {
		if rotate, _ := p.shouldRotate(st, nil); !rotate {
			t.Errorf("tavily shouldRotate(%d) = false, want true", st)
		}
	}
	for _, st := range []int{200, 400, 403, 402} {
		if rotate, _ := p.shouldRotate(st, nil); rotate {
			t.Errorf("tavily shouldRotate(%d) = true, want false", st)
		}
	}
	// Body text never triggers rotation for tavily (status codes suffice).
	body := []byte(`{"detail":{"error":"payment required"}}`)
	if rotate, _ := p.shouldRotate(200, body); rotate {
		t.Error("tavily shouldRotate(200, denylist-ish body) = true, want false")
	}
}

func TestProfile_shouldRotate_apify(t *testing.T) {
	p := &Profile{Name: "apify"}
	for _, st := range []int{401, 402, 429} {
		if rotate, _ := p.shouldRotate(st, nil); !rotate {
			t.Errorf("apify shouldRotate(%d) = false, want true", st)
		}
	}
	// 403 is NOT here: it stays transient (retried on the same key) like the
	// other profiles - only backoff-exhausted 403s rotate via the netErr path.
	for _, st := range []int{200, 400, 403, 404} {
		if rotate, _ := p.shouldRotate(st, nil); rotate {
			t.Errorf("apify shouldRotate(%d) = true, want false", st)
		}
	}
	// Body text never triggers rotation: a 200 dataset-items array containing
	// denylist words is content, not a rejection.
	body := []byte(`[{"text":"rate limit exceeded"}]`)
	if rotate, _ := p.shouldRotate(200, body); rotate {
		t.Error("apify shouldRotate(200, denylist-ish array body) = true, want false")
	}
}

func TestProfile_isCreditExhausted(t *testing.T) {
	fc := &Profile{Name: "firecrawl"}
	if !fc.isCreditExhausted(402, nil) {
		t.Error("firecrawl isCreditExhausted(402) = false, want true")
	}
	if !fc.isCreditExhausted(200, []byte(`{"success":false,"error":"insufficient credits"}`)) {
		t.Error("firecrawl isCreditExhausted(credits envelope) = false, want true")
	}
	if fc.isCreditExhausted(429, nil) {
		t.Error("firecrawl isCreditExhausted(429) = true, want false")
	}
	// 429 with "exceeded" in body must NOT be treated as credit exhaustion.
	// (The word "exceeded" in a rate-limit message like "rate limit exceeded"
	// should not match the creditExhaustedPattern — it's a rate-limit, not
	// a credit balance of zero.)
	if fc.isCreditExhausted(429, []byte(`{"success":false,"error":"rate limit exceeded"}`)) {
		t.Error("firecrawl isCreditExhausted(429 with 'exceeded' body) = true, want false")
	}

	tv := &Profile{Name: "tavily"}
	if !tv.isCreditExhausted(432, nil) || !tv.isCreditExhausted(433, nil) {
		t.Error("tavily isCreditExhausted(432/433) = false, want true")
	}
	for _, st := range []int{401, 402, 429} {
		if tv.isCreditExhausted(st, nil) {
			t.Errorf("tavily isCreditExhausted(%d) = true, want false", st)
		}
	}
	// Tavily never disables on body text.
	if tv.isCreditExhausted(200, []byte(`{"detail":{"error":"insufficient credits"}}`)) {
		t.Error("tavily isCreditExhausted(200 body) = true, want false")
	}

	ap := &Profile{Name: "apify"}
	if !ap.isCreditExhausted(402, nil) {
		t.Error("apify isCreditExhausted(402) = false, want true")
	}
	for _, st := range []int{401, 429} {
		if ap.isCreditExhausted(st, nil) {
			t.Errorf("apify isCreditExhausted(%d) = true, want false", st)
		}
	}
	// Apify never disables on body text, whatever it says.
	if ap.isCreditExhausted(200, []byte(`{"error":{"type":"insufficient-credits"}}`)) {
		t.Error("apify isCreditExhausted(200 body) = true, want false")
	}
}

func TestTavilyRemaining(t *testing.T) {
	cases := []struct {
		name                                 string
		keyU, keyL, planU, planL, payU, payL *int64
		want                                 int64
		wantOK                               bool
	}{
		{"all layers", ptr(150), ptr(1000), ptr(500), ptr(15000), ptr(25), ptr(100), 75, true},      // min(850, 14500, 75)
		{"key layer smallest", ptr(990), ptr(1000), ptr(0), ptr(15000), ptr(0), ptr(100), 10, true}, // min(10, 15000, 100)
		{"plan layer smallest", ptr(0), ptr(1000), ptr(14990), ptr(15000), ptr(0), ptr(100), 10, true},
		{"no key limit (null)", ptr(100), nil, ptr(500), ptr(15000), ptr(25), ptr(100), 75, true},
		{"no paygo limit (null)", ptr(100), ptr(1000), ptr(500), ptr(15000), ptr(0), nil, 900, true},
		{"key null + paygo null (researcher plan shape)", ptr(2), nil, ptr(2), ptr(1000), ptr(0), nil, 998, true},
		{"all unlimited (null)", ptr(100), nil, ptr(500), nil, ptr(25), nil, 0, false},
		{"exhausted key", ptr(1000), ptr(1000), ptr(500), ptr(15000), ptr(25), ptr(100), 0, true},
		{"explicit zero limit = no credits", ptr(0), ptr(0), ptr(500), ptr(15000), ptr(0), ptr(100), 0, true},
	}
	for _, c := range cases {
		got, ok := tavilyRemaining(c.keyU, c.keyL, c.planU, c.planL, c.payU, c.payL)
		if got != c.want || ok != c.wantOK {
			t.Errorf("%s: tavilyRemaining = (%d, %v), want (%d, %v)", c.name, got, ok, c.want, c.wantOK)
		}
	}
}

func ptr(v int64) *int64 { return &v }

func TestFetchTavilyUsage(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/usage" {
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tvly-a" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"key": {"usage": 150, "limit": 1000},
			"account": {"plan_usage": 500, "plan_limit": 15000, "paygo_usage": 25, "paygo_limit": 100}
		}`))
	}))
	defer fake.Close()

	u := fetchTavilyUsage(fake.Client(), fake.URL, "tvly-a", nil)
	if !u.ok {
		t.Fatal("fetchTavilyUsage failed")
	}
	if u.remaining != 75 {
		t.Fatalf("remaining = %d, want 75 (min of 850/14500/75)", u.remaining)
	}
	if !u.periodEnd.IsZero() {
		t.Fatalf("periodEnd = %v, want zero (tavily returns no period end)", u.periodEnd)
	}
}

func TestBuildProfiles_firecrawlOnly(t *testing.T) {
	cfg := Config{
		APIKeys:             []string{"fc-a", "fc-b"},
		Upstream:            "https://api.firecrawl.dev",
		UpstreamHost:        "api.firecrawl.dev",
		CreditResetDay:      3,
		LowCreditThreshold:  10,
		StopCreditThreshold: 2,
	}
	profiles := buildProfiles(cfg)
	if len(profiles) != 1 {
		t.Fatalf("len = %d, want 1 (tavily disabled)", len(profiles))
	}
	p := profiles[0]
	if p.Name != "firecrawl" || p.RoutePrefix != "" || !p.RewriteNext {
		t.Fatalf("firecrawl profile = %+v", p)
	}
	if p.CreditResetDay != 3 || p.UpstreamHost != "api.firecrawl.dev" {
		t.Fatalf("firecrawl profile fields wrong: %+v", p)
	}
	snap := p.pool.Snapshot()
	if snap.PoolSize != 2 {
		t.Fatalf("pool size = %d, want 2", snap.PoolSize)
	}
}

// TestBuildProfiles_firecrawlConcurrencyConfigured: the firecrawl pool gets
// maxConcurrent from cfg and the Profile carries the saturation/403 settings;
// tavily/apify pools stay unlimited (maxConcurrent 0).
func TestBuildProfiles_firecrawlConcurrencyConfigured(t *testing.T) {
	cfg := Config{
		APIKeys:                        []string{"fc-a"},
		Upstream:                       "https://api.firecrawl.dev",
		UpstreamHost:                   "api.firecrawl.dev",
		LowCreditThreshold:             10,
		StopCreditThreshold:            2,
		FirecrawlMaxConcurrentPerKey:   2,
		FirecrawlConcurrencySaturation: "reject",
		FirecrawlConcurrencyQueueMs:    8000,
		Firecrawl403Retries:            1,
		Tavily: TavilyConfig{
			APIKeys:     []string{"tvly-a"},
			Upstream:    "https://api.tavily.com",
			RoutePrefix: "/tavily",
			LowCredit:   10,
			StopCredit:  2,
		},
	}
	profiles := buildProfiles(cfg)
	if len(profiles) != 2 {
		t.Fatalf("len = %d, want 2", len(profiles))
	}
	fc := profiles[0]
	fc.pool.mu.Lock()
	mc := fc.pool.maxConcurrent
	fc.pool.mu.Unlock()
	if mc != 2 {
		t.Fatalf("firecrawl pool maxConcurrent = %d, want 2", mc)
	}
	if fc.ConcurrencySaturation != "reject" {
		t.Fatalf("firecrawl ConcurrencySaturation = %q, want reject", fc.ConcurrencySaturation)
	}
	if fc.ConcurrencyQueue != 8000*time.Millisecond {
		t.Fatalf("firecrawl ConcurrencyQueue = %v, want 8s", fc.ConcurrencyQueue)
	}
	if fc.Max403Retries != 1 {
		t.Fatalf("firecrawl Max403Retries = %d, want 1", fc.Max403Retries)
	}
	// Tavily pool must remain unlimited (no behavior change).
	tv := profiles[1]
	tv.pool.mu.Lock()
	tvmc := tv.pool.maxConcurrent
	tv.pool.mu.Unlock()
	if tvmc != 0 {
		t.Fatalf("tavily pool maxConcurrent = %d, want 0 (unlimited)", tvmc)
	}
}

func TestBuildProfiles_withTavily(t *testing.T) {
	cfg := Config{
		APIKeys:             []string{"fc-a"},
		Upstream:            "https://api.firecrawl.dev",
		UpstreamHost:        "api.firecrawl.dev",
		LowCreditThreshold:  10,
		StopCreditThreshold: 2,
		Tavily: TavilyConfig{
			APIKeys:     []string{"tvly-a", "tvly-b"},
			Upstream:    "https://api.tavily.com",
			RoutePrefix: "/tavily",
			LowCredit:   5,
			StopCredit:  1,
		},
	}
	profiles := buildProfiles(cfg)
	if len(profiles) != 2 {
		t.Fatalf("len = %d, want 2", len(profiles))
	}
	tv := profiles[1]
	if tv.Name != "tavily" || tv.RoutePrefix != "/tavily" || tv.RewriteNext {
		t.Fatalf("tavily profile = %+v", tv)
	}
	if tv.UpstreamHost != "api.tavily.com" {
		t.Fatalf("tavily UpstreamHost = %q", tv.UpstreamHost)
	}
	// Thresholds are per-profile: tavily pool uses its own 5/1.
	tv.pool.mu.Lock()
	low, stop := tv.pool.lowThreshold, tv.pool.stopThreshold
	tv.pool.mu.Unlock()
	if low != 5 || stop != 1 {
		t.Fatalf("tavily pool thresholds = %d/%d, want 5/1", low, stop)
	}
	if tv.pool.Snapshot().PoolSize != 2 {
		t.Fatalf("tavily pool size = %d, want 2", tv.pool.Snapshot().PoolSize)
	}
}

func TestBuildProfiles_withApify(t *testing.T) {
	cfg := Config{
		APIKeys:             []string{"fc-a"},
		Upstream:            "https://api.firecrawl.dev",
		UpstreamHost:        "api.firecrawl.dev",
		LowCreditThreshold:  10,
		StopCreditThreshold: 2,
		Apify: ApifyConfig{
			APIKeys:         []string{"apify-a", "apify-b"},
			Upstream:        "https://api.apify.com",
			RoutePrefix:     "/apify",
			TimeoutSec:      180,
			FreeCreditUsd:   7.5, // explicit override flows through to the profile
			LowCreditCents:  10,
			StopCreditCents: 5,
		},
	}
	profiles := buildProfiles(cfg)
	if len(profiles) != 2 {
		t.Fatalf("len = %d, want 2", len(profiles))
	}
	ap := profiles[1]
	if ap.Name != "apify" || ap.RoutePrefix != "/apify" || ap.RewriteNext {
		t.Fatalf("apify profile = %+v", ap)
	}
	if ap.UpstreamHost != "api.apify.com" {
		t.Fatalf("apify UpstreamHost = %q", ap.UpstreamHost)
	}
	if ap.AuthQueryParam != "token" {
		t.Fatalf("apify AuthQueryParam = %q, want token", ap.AuthQueryParam)
	}
	if ap.UpstreamTimeout != 180*time.Second {
		t.Fatalf("apify UpstreamTimeout = %v, want 180s", ap.UpstreamTimeout)
	}
	if ap.ApifyFreeCreditUsd != 7.5 {
		t.Fatalf("apify ApifyFreeCreditUsd = %v, want 7.5 (override passthrough)", ap.ApifyFreeCreditUsd)
	}
	// Thresholds in cents flow into the pool: low 10, stop 5.
	ap.pool.mu.Lock()
	low, stop := ap.pool.lowThreshold, ap.pool.stopThreshold
	ap.pool.mu.Unlock()
	if low != 10 || stop != 5 {
		t.Fatalf("apify pool thresholds = %d/%d cents, want 10/5", low, stop)
	}
	if ap.pool.Snapshot().PoolSize != 2 {
		t.Fatalf("apify pool size = %d, want 2", ap.pool.Snapshot().PoolSize)
	}
}

// TestApifyDisable_UsesBillingPeriodEnd: on 402 the apify profile disables the
// key until the REAL usage-cycle end (from /v2/users/me/limits), not the
// CREDIT_RESET_DAY fallback.
func TestApifyDisable_UsesBillingPeriodEnd(t *testing.T) {
	// The cycle end MUST be relative to now: a hard-coded 2026-10-15 was in the
	// past by the time CI ran, disableUntilReset rejected the stale timestamp
	// and silently fell back to CREDIT_RESET_DAY, so the test rotted into
	// "assert day 15 of the fallback" and then failed outright. Day 15 is
	// deliberately != CREDIT_RESET_DAY (1) so a fallback cannot masquerade as
	// the real end.
	wantEnd := time.Now().UTC().AddDate(0, 0, 20).Truncate(time.Second)
	apifyFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/v2/users/me/limits" {
			_, _ = w.Write([]byte(`{"data":{"monthlyUsageCycle":{"startAt":"` +
				wantEnd.AddDate(0, 0, -30).Format(time.RFC3339) + `","endAt":"` +
				wantEnd.Format(time.RFC3339) + `"},"limits":{"maxMonthlyUsageUsd":0},"current":{"monthlyUsageUsd":5.0}}}`))
			return
		}
		w.WriteHeader(402) // actor endpoint: payment required
	}))
	defer apifyFake.Close()
	fcFake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	defer fcFake.Close()

	cfg := cfgFor(fcFake)
	cfg.CreditResetDay = 1
	apPool := NewKeyPool([]string{"apify-a"})
	apPool.SetCredits(0, 5)
	r := apifyTestRotator(cfg, NewKeyPool(cfg.APIKeys), apPool, http.DefaultClient, fcFake.URL, apifyFake.URL)
	r.profiles[1].ApifyFreeCreditUsd = 5

	post(t, r, "/apify/v2/acts/u~a/run-sync-get-dataset-items", `{}`)
	k := apPool.Snapshot().Keys[0]
	if !k.Disabled {
		t.Fatal("key should be disabled after 402")
	}
	// A REAL billing-period end must never be shortened by the fallback cap.
	if !k.DisabledUntil.Equal(wantEnd) {
		t.Fatalf("DisabledUntil = %v, want the real monthlyUsageCycle.endAt %v (not the CREDIT_RESET_DAY fallback, not a capped guess)", k.DisabledUntil, wantEnd)
	}
}

func TestFetchTavilyUsage_unauthorized(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
	}))
	defer fake.Close()
	if u := fetchTavilyUsage(fake.Client(), fake.URL, "bad", nil); u.ok {
		t.Fatal("expected failure for 401")
	}
}

func TestProfile_shouldRotate_exa(t *testing.T) {
	p := &Profile{Name: "exa"}
	// 401/402/429 rotate. Exa codes are unambiguous (verified by live probe:
	// 401 INVALID_API_KEY, 402 NO_MORE_CREDITS, 429 RATE_LIMIT_EXCEEDED).
	for _, st := range []int{401, 402, 429} {
		if rotate, _ := p.shouldRotate(st, nil); !rotate {
			t.Errorf("exa shouldRotate(%d) = false, want true", st)
		}
	}
	// 403 stays transient (retried on the same key with backoff), like every
	// other profile - it is never a rotation trigger and never disables.
	for _, st := range []int{200, 400, 403, 404, 432, 433} {
		if rotate, _ := p.shouldRotate(st, nil); rotate {
			t.Errorf("exa shouldRotate(%d) = true, want false", st)
		}
	}
	// Body text NEVER triggers rotation: Exa returns arbitrary scraped page
	// text, which can contain any of these words.
	for _, body := range []string{
		`{"results":[{"title":"insufficient credits"}]}`,
		`{"error":"payment required","tag":"NO_MORE_CREDITS"}`,
		`{"results":[{"text":"rate limit exceeded"}]}`,
	} {
		if rotate, _ := p.shouldRotate(200, []byte(body)); rotate {
			t.Errorf("exa shouldRotate(200, %s) = true, want false (status-only policy)", body)
		}
	}
}

func TestProfile_isCreditExhausted_exa(t *testing.T) {
	p := &Profile{Name: "exa"}
	if !p.isCreditExhausted(402, nil) {
		t.Error("exa isCreditExhausted(402) = false, want true")
	}
	// 429 (rate limit) and 401 (bad key) rotate but must NOT disable.
	for _, st := range []int{401, 429} {
		if p.isCreditExhausted(st, nil) {
			t.Errorf("exa isCreditExhausted(%d) = true, want false", st)
		}
	}
	// Exa never disables on body text, whatever it says.
	if p.isCreditExhausted(200, []byte(`{"error":"No more credits","tag":"NO_MORE_CREDITS"}`)) {
		t.Error("exa isCreditExhausted(200 body) = true, want false")
	}
}

// TestHasPeriodEnd guards disableUntilReset: Exa has no balance endpoint at
// all, so it must use the CREDIT_RESET_DAY fallback and never issue a request
// (which would 404 forever against api.exa.ai while warmupLoop retry-loops).
func TestHasPeriodEnd(t *testing.T) {
	cases := map[string]bool{
		"firecrawl": true,  // /v2/team/credit-usage -> billingPeriodEnd
		"apify":     true,  // /v2/users/me/limits -> monthlyUsageCycle.endAt
		"tavily":    false, // /usage returns no period end
		"exa":       false, // no balance endpoint at all
	}
	for name, want := range cases {
		if got := hasPeriodEnd(name); got != want {
			t.Errorf("hasPeriodEnd(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestFetchUsageFor_ExaNeverQueries proves the guard in fetchUsageFor: an exa
// profile must never hit the network for a balance, even when the refresher
// explicitly asks (warm-up, rotation, low-balance, daily).
func TestFetchUsageFor_ExaNeverQueries(t *testing.T) {
	var hits int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(404)
	}))
	defer fake.Close()

	p := &Profile{Name: "exa", Upstream: fake.URL, UpstreamHost: httptestURLHost(fake.URL)}
	u := fetchUsageFor(p, fake.Client(), "exa-a", newLogger("error"))
	if u.ok {
		t.Fatal("fetchUsageFor(exa) should report !ok (no balance exists)")
	}
	if got := hits; got != 0 {
		t.Fatalf("upstream hits = %d, want 0 (exa must never query for a balance)", got)
	}
}

func TestExtractExaCostMicro(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int64
	}{
		{"object (real shape)", `{"costDollars":{"total":0.007,"search":{"neural":0.007}}}`, 7000},
		{"keyword price", `{"costDollars":{"total":0.0025}}`, 2500},
		{"with results", `{"results":[{"title":"t"}],"costDollars":{"total":0.007}}`, 7000},
		{"scalar (defensive)", `{"costDollars":0.007}`, -1},
		{"null total", `{"costDollars":{"total":null}}`, -1},
		{"missing", `{"results":[]}`, -1},
		{"not JSON", `nope`, -1},
		{"negative", `{"costDollars":{"total":-1}}`, -1},
	}
	for _, c := range cases {
		if got := extractExaCostMicro([]byte(c.body)); got != c.want {
			t.Errorf("%s: extractExaCostMicro = %d, want %d", c.name, got, c.want)
		}
	}
}

// TestCostOf_Dispatch keeps the per-profile unit straight: exa returns
// microUSD, everything else keeps the legacy creditsUsed (or -1 for the
// 1-credit fallback).
func TestCostOf_Dispatch(t *testing.T) {
	exa := &Profile{Name: "exa"}
	if got := costOf(exa, []byte(`{"costDollars":{"total":0.007}}`)); got != 7000 {
		t.Errorf("costOf(exa) = %d, want 7000 microUSD", got)
	}
	// No cost reported -> 0, and the caller skips the decrement entirely
	// (Decrement would coerce 0 into a 1-microUSD under-estimate).
	if got := costOf(exa, []byte(`{"results":[]}`)); got != 0 {
		t.Errorf("costOf(exa, no cost) = %d, want 0 (skip decrement)", got)
	}
	fc := &Profile{Name: "firecrawl"}
	if got := costOf(fc, []byte(`{"success":true,"creditsUsed":3}`)); got != 3 {
		t.Errorf("costOf(firecrawl) = %d, want 3 credits", got)
	}
	if got := costOf(fc, []byte(`{"success":true}`)); got != -1 {
		t.Errorf("costOf(firecrawl, no creditsUsed) = %d, want -1 (1-credit fallback)", got)
	}
	// Exa must NOT pick up firecrawl's creditsUsed field.
	if got := costOf(exa, []byte(`{"creditsUsed":3}`)); got != 0 {
		t.Errorf("costOf(exa, creditsUsed body) = %d, want 0 (exa reads costDollars)", got)
	}
}
