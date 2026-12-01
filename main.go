package main

import (
	"flag"
	"net/http"
	"os"
	"time"
)

func buildServer() (*http.Server, error) {
	cfg, err := LoadConfig()
	if err != nil {
		return nil, err
	}

	profiles := buildProfiles(cfg)
	tr, err := buildTransport(cfg)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Transport: tr,
		Timeout:   30 * time.Second,
	}
	log := newLogger(cfg.LogLevel)

	for _, p := range profiles {
		p.refresh = NewRefresher(p, client, cfg, log)
		if p.UpstreamTimeout > 0 {
			// Long-running upstreams (apify sync actor runs) get their own
			// client; the shared 30s one would kill them mid-run.
			p.client = &http.Client{Transport: tr, Timeout: p.UpstreamTimeout}
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", healthzHandler(profiles))
	mux.HandleFunc("/status", statusHandler(profiles))
	// Everything else goes to the rotator.
	mux.Handle("/", newRotator(cfg, profiles, client, log))

	// Per-profile background loops: warm-up (self-healing), reset re-enable,
	// daily catch-all refresh.
	for _, p := range profiles {
		go warmupLoop(p.refresh, log)
		go resetLoop(p.pool, log)
		go dailyRefreshLoop(p.refresh, log)
	}

	log.info("api-key-rotator starting",
		"profiles", len(profiles),
		"keys", len(cfg.APIKeys), "upstream", cfg.Upstream, "maxPasses", cfg.MaxPasses,
		"tavilyKeys", len(cfg.Tavily.APIKeys), "tavilyUpstream", cfg.Tavily.Upstream,
		"tavilyPrefix", cfg.Tavily.RoutePrefix,
		"apifyKeys", len(cfg.Apify.APIKeys), "apifyUpstream", cfg.Apify.Upstream,
		"apifyPrefix", cfg.Apify.RoutePrefix, "apifyTimeoutSec", cfg.Apify.TimeoutSec,
		"apifyFreeCreditUsd", cfg.Apify.FreeCreditUsd,
		"apifyLowCents", cfg.Apify.LowCreditCents, "apifyStopCents", cfg.Apify.StopCreditCents,
		"exaKeys", len(cfg.Exa.APIKeys), "exaUpstream", cfg.Exa.Upstream,
		"exaPrefix", cfg.Exa.RoutePrefix, "exaBudgetMicro", cfg.Exa.BudgetMicro,
		"exaLowMicro", cfg.Exa.LowMicro, "exaStopMicro", cfg.Exa.StopMicro,
		"fmpKeys", len(cfg.FMP.APIKeys), "fmpUpstream", cfg.FMP.Upstream,
		"fmpPrefix", cfg.FMP.RoutePrefix, "fmpDailyBudget", cfg.FMP.DailyBudget,
		"fmpLow", cfg.FMP.LowCredit, "fmpStop", cfg.FMP.StopCredit,
		"alphaKeys", len(cfg.AlphaVantage.APIKeys), "alphaUpstream", cfg.AlphaVantage.Upstream,
		"alphaPrefix", cfg.AlphaVantage.RoutePrefix, "alphaDailyBudget", cfg.AlphaVantage.DailyBudget,
		"alphaLow", cfg.AlphaVantage.LowCredit, "alphaStop", cfg.AlphaVantage.StopCredit,
		"marketauxKeys", len(cfg.Marketaux.APIKeys), "marketauxUpstream", cfg.Marketaux.Upstream,
		"marketauxPrefix", cfg.Marketaux.RoutePrefix, "marketauxDailyBudget", cfg.Marketaux.DailyBudget,
		"marketauxLow", cfg.Marketaux.LowCredit, "marketauxStop", cfg.Marketaux.StopCredit,
		"creditResetDay", cfg.CreditResetDay,
		"lowCreditThreshold", cfg.LowCreditThreshold,
		"stopCreditThreshold", cfg.StopCreditThreshold,
		"creditRefreshSec", cfg.CreditRefreshSec,
		"creditResetUTCOffset", cfg.CreditResetUTCOffset,
		"creditDisableRecheckSec", cfg.CreditRecheckBaseSec,
		"creditDisableMaxSec", cfg.CreditDisableMaxSec,
		// The guess itself, so an operator can see which instant the timezone
		// knob actually produces without reading the code.
		"creditResetGuess", fallbackReset(time.Now().UTC(), cfg.CreditResetDay, cfg.CreditResetUTCOffset).Format(time.RFC3339),
		"fcMaxConcurrentPerKey", cfg.FirecrawlMaxConcurrentPerKey,
		"fcConcurrencySaturation", cfg.FirecrawlConcurrencySaturation,
		"fcConcurrencyQueueMs", cfg.FirecrawlConcurrencyQueueMs,
		"fc403Retries", cfg.Firecrawl403Retries)

	return &http.Server{
		Addr:    cfg.Host + ":" + cfg.Port,
		Handler: mux,
	}, nil
}

// resetLoop wakes every minute and re-enables any key whose disabledUntil has
// passed. Cheap and bounded; the heavy work (the /v2/team/credit-usage query)
// happens once, at disable time.
func resetLoop(pool *KeyPool, log *logger) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		// Release at most one key per tick. Every re-enabled key is measured on
		// its next use (plus up to two /usage checks after a 432), and Tavily
		// allows 10 /usage calls per 10 minutes, so un-capping this burst is
		// what turned a pool-wide re-enable into the 2026-08-28 403/429 storm.
		if n := pool.ReenableDueAtMost(time.Now().UTC(), 1); n > 0 {
			log.info("re-enabled credit-disabled keys", "count", n)
		}
	}
}

// dailyRefreshLoop wakes hourly and asks the refresher to refresh any key whose
// last daily refresh is older than 24h. (The refresher itself enforces the
// 24h-per-key cadence; this ticker just pokes it.)
func dailyRefreshLoop(refresh *Refresher, log *logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for range ticker.C {
		refresh.DailyRefresh()
	}
}

// warmupLoop runs the initial warm-up. If any keys remain unmeasured after a
// pass (their credit-usage fetch failed), it retries every minute until all are
// measured - so a transient startup network failure self-heals quickly instead
// of leaving keys at "unmeasured" (-1) until the next daily refresh.
func warmupLoop(refresh *Refresher, log *logger) {
	if unmeasured := refresh.RefreshAll(); unmeasured > 0 {
		log.warn("warm-up left keys unmeasured, will retry", "unmeasured", unmeasured)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			if unmeasured := refresh.RefreshAll(); unmeasured == 0 {
				log.info("warm-up complete, all keys measured")
				return
			}
		}
	}
}

func main() {
	healthcheck := flag.Bool("healthcheck", false, "GET /healthz and exit 0/1")
	flag.Parse()

	if *healthcheck {
		cfg, err := LoadConfig()
		if err != nil {
			os.Exit(1)
		}
		resp, err := http.Get("http://127.0.0.1:" + cfg.Port + "/healthz")
		if err != nil || resp.StatusCode != 200 {
			os.Exit(1)
		}
		_ = resp.Body.Close()
		os.Exit(0)
	}

	srv, err := buildServer()
	if err != nil {
		os.Stderr.WriteString("config error: " + err.Error() + "\n")
		os.Exit(1)
	}
	if err := srv.ListenAndServe(); err != nil {
		os.Stderr.WriteString("server error: " + err.Error() + "\n")
		os.Exit(1)
	}
}
