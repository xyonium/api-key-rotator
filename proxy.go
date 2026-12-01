package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type rotator struct {
	cfg      Config
	profiles []*Profile
	client   *http.Client
	log      *logger
}

func newRotator(cfg Config, profiles []*Profile, client *http.Client, log *logger) *rotator {
	return &rotator{cfg: cfg, profiles: profiles, client: client, log: log}
}

// backoff schedule for transient retries (network/403/5xx) on the SAME key:
// 500ms, 1s, 2s, 4s, 8s. Total worst case ~15.5s before giving up on a key.
var backoffSchedule = []time.Duration{
	500 * time.Millisecond,
	1 * time.Second,
	2 * time.Second,
	4 * time.Second,
	8 * time.Second,
}

// rotResultKind classifies the outcome of one rotation attempt (serveOnce).
type rotResultKind int

const (
	resOK        rotResultKind = iota // success; stop the loop and serve
	resCapped                         // response body over MAX_BODY_BYTES; forward untouched
	resRotate                         // shouldRotate; RecordRejection, maybe disable, Advance, continue
	resNetErr                         // transient retries exhausted on the key; Advance, continue
	resExhausted                      // Current() < 0 (all below stop / disabled) -> 503
	resSaturated                      // usable keys exist but every in-flight slot is full -> queue/reject
)

type rotResult struct {
	kind   rotResultKind
	idx    int
	key    string
	status int
	header http.Header
	body   []byte
	// lastErr carries tryKey's last failure description (net.Err text or
	// "status N"). Empty on success. Only set for resNetErr so the rotation
	// warn log can say WHY the key was given up.
	lastErr string
}

// serveOnce performs one rotation attempt: pick a key, acquire its in-flight
// slot (released on EVERY path via defer), and classify the outcome. The slot
// is held across the key's same-key backoff retries inside tryKey, then
// released before any response writing or disable network calls.
func (r *rotator) serveOnce(p *Profile, req *http.Request, inBody []byte, strippedPath string) rotResult {
	idx, key := p.pool.Current()
	if idx < 0 {
		return rotResult{kind: resExhausted}
	}
	if !p.pool.TryAcquire(idx) {
		return rotResult{kind: resSaturated, idx: idx, key: key}
	}
	defer p.pool.Release(idx)

	// A key whose balance was never fetched is "unmeasured = plenty". Fetch
	// it now (synchronously, once) so the real balance gates selection from
	// the first request - this is what lets a near-empty token stop serving
	// instead of burning through the month. No-op once measured.
	if p.refresh != nil {
		p.refresh.EnsureMeasured(idx)
	}

	status, header, body, capped, netErr, lastErr := r.tryKey(req, p, idx, key, inBody, strippedPath)
	if capped {
		return rotResult{kind: resCapped, idx: idx, key: key, status: status, header: header, body: body}
	}
	if netErr {
		return rotResult{kind: resNetErr, idx: idx, key: key, status: status, header: header, body: body, lastErr: lastErr}
	}
	if rotate, reason := p.shouldRotate(status, body); rotate {
		if status == 429 && isConcurrency429(body) {
			r.log.info("429 concurrency limit, rotating to a free-slot key", "profile", p.Name, "key", idx, "reason", reason)
		}
		return rotResult{kind: resRotate, idx: idx, key: key, status: status, header: header, body: body}
	}
	return rotResult{kind: resOK, idx: idx, key: key, status: status, header: header, body: body}
}

func (r *rotator) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	// Access log: one structured line per completed request, deferred so it
	// fires on every exit path (early error, saturation 503, 404 not-found,
	// success). Routing details (profile + final key index + final status) are
	// filled in via closures before writing the response. This is THE forensic
	// trail for "who called firecrawl with what path" questions.
	var (
		accProfile = ""
		accKey     = -1
		accStatus  = 0
		accCost    int64
		accMatched = false // true once a profile claimed the request
	)
	defer func() {
		if accProfile == "" {
			accProfile = "none"
		}
		r.log.info("req",
			"profile", accProfile,
			"matched", accMatched,
			"method", req.Method,
			"path", req.URL.Path,
			"key", accKey,
			"status", accStatus,
			"dur_ms", time.Since(start).Milliseconds(),
			"cost", accCost)
	}()

	p, strippedPath, ok := matchProfile(r.profiles, req.URL.Path, r.cfg.FirecrawlLegacyFallback)
	if !ok {
		accStatus = http.StatusNotFound
		http.Error(w, `{"success":false,"error":"no profile configured for this path"}`, http.StatusNotFound)
		return
	}
	accMatched = true
	accProfile = p.Name

	// Buffer the incoming body once so retries can replay it.
	inBody, err := io.ReadAll(req.Body)
	if err != nil {
		http.Error(w, "read request body: "+err.Error(), 400)
		return
	}
	_ = req.Body.Close()

	maxRotations := r.cfg.MaxPasses * len(p.pool.keys)
	var lastStatus int
	// exhaustedAtEntry: the pool was already empty when the request arrived, so
	// no upstream attempt happened. Distinguishes "all keys cooling down" from
	// "every key failed at the network level".
	var exhaustedAtEntry bool
	var lastHeader http.Header
	var lastBody []byte
	var overCap bool
	var cleanBreak bool

	// Saturation policy (firecrawl): "queue" waits up to this long for a free
	// slot across the whole request; "reject" fails fast.
	saturation := p.ConcurrencySaturation
	if saturation == "" {
		saturation = "queue"
	}
	var queueDeadline time.Time
	if saturation == "queue" && p.ConcurrencyQueue > 0 {
		queueDeadline = time.Now().Add(p.ConcurrencyQueue)
	}

	for tries := 0; tries < maxRotations; {
		res := r.serveOnce(p, req, inBody, strippedPath)

		if res.kind == resSaturated {
			if saturation == "reject" {
				accStatus = http.StatusTooManyRequests
				r.log.warn("all keys busy, rejecting", "profile", p.Name)
				http.Error(w, `{"success":false,"error":"all keys busy","profile":"`+p.Name+`"}`, http.StatusTooManyRequests)
				return
			}
			remaining := time.Until(queueDeadline)
			if p.ConcurrencyQueue <= 0 || remaining <= 0 || !p.pool.WaitForSlot(req.Context(), remaining) {
				if req.Context().Err() != nil {
					return // client went away; don't write (access log: accStatus stays 0 = client abort)
				}
				accStatus = http.StatusServiceUnavailable
				r.log.warn("all keys busy, queue timeout", "profile", p.Name, "keys", p.pool.Snapshot().Keys)
				http.Error(w, `{"success":false,"error":"all keys busy, queue timeout","profile":"`+p.Name+`"}`, http.StatusServiceUnavailable)
				return
			}
			continue // queued: a slot freed, retry WITHOUT consuming a rotation pass
		}

		tries++
		lastStatus, lastHeader, lastBody = res.status, res.header, res.body

		switch res.kind {
		case resOK:
			p.pool.RecordSuccess(res.idx)
			// Decrement coerces cost <= 0 to 1, which is the intended
			// "1 credit" estimate for firecrawl/tavily when the response
			// reports no creditsUsed. Exa is the exception: 1 MICRO-USD is
			// $0.000001, a meaningless under-estimate that would still drift
			// the balance, so exa skips the decrement when it has no cost to
			// report (costOf returns 0 for it).
			//
			// A second exception: FMP plan-tier 402 ("Restricted Endpoint: ...")
			// is refused BEFORE the key consumes quota. Decrementing here would
			// make key0 drop below key1's balance, so Current() would still
			// silently shift to key1 on the next request - the very rotation
			// we set out to avoid. Skipping the decrement keeps key0 at its
			// previous balance and keeps the pool stable across repeated
			// plan-blocked calls.
			isPlanBlocked402 := p.Name == "fmp" && res.status == 402 && fmpIsRestrictedEndpoint(res.body)
			if !isPlanBlocked402 {
				if cost := costOf(p, res.body); cost > 0 || (p != nil && p.Name != "exa") {
					p.pool.Decrement(res.idx, cost)
				}
			}
			accKey = res.idx
			accStatus = res.status
			accCost = costOf(p, res.body)
			// Daily-capped finance profiles (fmp/alphavantage/marketaux) disabled
			// themselves via their own 429/402, not via Decrement: a key sitting
			// at PredictedRemaining == StopCredit should refuse BEFORE it can
			// serve a real upstream request (protects the last minute of the day).
			if p != nil && p.isDailyCappedFinance() && res.idx >= 0 {
				// clamp: a key that has dipped to its stop threshold is ephemeral
				// (any other usable key will win next); don't let it serve again.
				if v := p.pool.PredictedRemaining(res.idx); v >= 0 && v <= p.pool.StopThreshold() {
					p.pool.Disable(res.idx, time.Now().Add(rotateCooldown))
				}
			}
			if p.refresh != nil {
				p.refresh.MaybeRefreshLow(res.idx)
			}
			cleanBreak = true
		case resCapped:
			overCap = true
			cleanBreak = true
			accKey = res.idx
			accStatus = res.status
			r.log.warn("response body over MAX_BODY_BYTES, forwarding untouched", "profile", p.Name, "key", res.idx)
		case resNetErr:
			// lastErr carries the underlying cause (net.Err with dial/DNS/TLS
			// detail, or "status N" for a persisted 403/5xx). Without it the
			// warn was a bare "exhausted" and ops had to guess between upstream
			// down vs egress IP blocked vs credential issue.
			r.log.warn("transient errors exhausted on key, rotating", "profile", p.Name, "key", res.idx, "status", res.status, "cause", res.lastErr)
			prev := res.idx
			p.pool.AdvanceAfter(res.header)
			if next, _ := p.pool.Current(); next >= 0 && p.refresh != nil {
				p.refresh.OnSwitchReason(prev, next, res.status)
			}
			continue
		case resRotate:
			kind := rejectKind(res.status)
			p.pool.RecordRejection(res.idx, kind)
			r.log.info("rotating key", "profile", p.Name, "from", res.idx, "reason", "status "+strconv.Itoa(res.status), "masked", maskKey(res.key))
			// Genuine credit exhaustion disables the key. The deadline is either
			// the provider's real billing reset (authoritative) or a CAPPED
			// guess - log which, because "until reset" alone hid a month-long
			// lock in the 2026-12-01 incident.
			if p.isCreditExhausted(res.status, res.body) {
				now := time.Now().UTC()
				// Capture what the DECISION was based on. "boundary lag vs truly
				// exhausted" is the question an operator has to answer after an
				// incident, and until= alone cannot answer it: the guessed reset
				// (before capping) and the backoff step are the discriminating
				// fields.
				guess := fallbackReset(now, p.CreditResetDay, p.poolResetUTCOffset())
				balanceBefore := p.pool.PredictedRemaining(res.idx)
				until, source := disableUntilReset(p, r.client, res.idx, res.key, now, r.log)
				r.log.warn("key credit-disabled", "profile", p.Name, "key", res.idx, "masked", maskKey(res.key),
					"status", res.status, "until", until.UTC().Format(time.RFC3339), "source", source,
					"window", until.Sub(now).Truncate(time.Second).String(),
					"guessedReset", guess.UTC().Format(time.RFC3339),
					"streak", p.pool.ExhaustedStreak(res.idx),
					"balanceBefore", balanceBefore,
					"exhaustedTotal", p.pool.Snapshot().Keys[res.idx].Stats.Exhausted)
			}
			prev := res.idx
			p.pool.AdvanceAfter(res.header)
			if next, _ := p.pool.Current(); next >= 0 && next != prev && p.refresh != nil {
				p.refresh.OnSwitchReason(prev, next, res.status)
			}
			continue
		case resExhausted:
			exhaustedAtEntry = true
			r.log.warn("no usable keys (all credit-disabled or below stop threshold)", "profile", p.Name, "keys", p.pool.Snapshot().Keys)
		}

		if cleanBreak || res.kind == resExhausted {
			break
		}
	}

	// exhaustedAtEntry means no key was even attempted because every key is
	// already disabled: that is not a network failure. Reporting it as
	// "unreachable (network/DNS/TLS or egress blocked)" is exactly the wrong
	// hint - it sends an operator to check egress while the pool is simply
	// cooling down - and that is what the 2026-12-01 incident log did.
	if !cleanBreak && !exhaustedAtEntry {
		// lastStatus==0 means NO key even got an HTTP response (netErr on every
		// attempt). That's network/DNS/TLS or an egress-IP block, NOT "keys
		// exhausted". Say so explicitly so a client doesn't misread this as
		// "quota burned" and start rotating keys in the dashboard.
		if lastStatus == 0 {
			r.log.warn("all keys unreachable (network/DNS/TLS or egress blocked) - upstream unavailable",
				"profile", p.Name, "keys", p.pool.Snapshot().Keys, "maxPasses", r.cfg.MaxPasses)
		} else {
			r.log.warn("all keys exhausted", "profile", p.Name, "lastStatus", lastStatus, "keys", p.pool.Snapshot().Keys, "maxPasses", r.cfg.MaxPasses)
		}
	}

	if overCap {
		writeRawResponse(w, lastStatus, lastHeader, lastBody)
		return
	}

	// If every key is credit-exhausted, return 503 with a clear message.
	if idx, _ := p.pool.Current(); idx < 0 {
		accStatus = http.StatusServiceUnavailable
		snap := p.pool.Snapshot()
		r.log.warn("503: no usable key, all credit-exhausted", "profile", p.Name, "nextReenable", snap.NextReenable, "keys", snap.Keys)
		// Tell the caller when the pool comes back instead of making it poll
		// blindly; Retry-After is clamped to a minute so a month-long (legacy)
		// or capped window both produce a sane hint.
		if !snap.NextReenable.IsZero() {
			if d := time.Until(snap.NextReenable); d > 0 {
				secs := int(d.Seconds())
				if secs < 1 {
					secs = 1
				}
				if secs > 60 {
					secs = 60
				}
				w.Header().Set("Retry-After", strconv.Itoa(secs))
			}
		}
		next := "unknown"
		if !snap.NextReenable.IsZero() {
			next = snap.NextReenable.UTC().Format(time.RFC3339)
		}
		http.Error(w, `{"success":false,"error":"all keys credit-exhausted (next re-check at `+next+`)","profile":"`+p.Name+`","nextReenable":"`+next+`"}`, http.StatusServiceUnavailable)
		return
	}

	// On exhaustion with a non-503 last status, surface the last error verbatim
	// (e.g. a real 401/402). lastStatus 0 means we never got a response; tell
	// the client it was an egress/network problem so they don't go rotate keys.
	if !cleanBreak && lastStatus == 0 {
		accStatus = http.StatusBadGateway
		http.Error(w, `{"success":false,"error":"upstream unreachable (network/DNS/TLS or egress blocked)"}`, http.StatusBadGateway)
		return
	}

	// Rewrite next URLs + pagination guard on the final body (firecrawl only).
	finalBody := lastBody
	if p.RewriteNext && isJSON(lastHeader) {
		proxyBase := r.cfg.ProxyBaseURL
		if proxyBase == "" {
			proxyBase = "http://" + req.Host
		}
		proxyBase = formatProxyBase(proxyBase)
		if rb, changed := rewriteNext(lastBody, proxyBase, p.UpstreamHost); changed {
			finalBody = rb
		}
		if paginationGuard(lastBody) {
			r.log.warn("pagination response with more data but no 'next' key - rewrite skipped, pagination may bypass proxy")
		}
	}

	writeRawResponse(w, lastStatus, lastHeader, finalBody)
}

// tryKey sends one request with the given key, retrying transient errors
// (network/403/5xx) with exponential backoff on the SAME key. Returns the final
// status/header/body, whether the body was over the cap, netErr=true if the key
// gave up after exhausting backoff retries (caller rotates), and lastErr, a
// one-line description of the most recent failure (net.Err text or "status N")
// so the resNetErr log line can say exactly what went wrong (DNS/connect/TLS/
// 5xx) instead of a bare "exhausted".
func (r *rotator) tryKey(req *http.Request, p *Profile, idx int, key string, inBody []byte, strippedPath string) (status int, header http.Header, body []byte, capped bool, netErr bool, lastErr string) {
	client := r.client
	if p.client != nil {
		client = p.client
	}
	lastErr = "no attempt"
	for attempt := 0; attempt < len(backoffSchedule)+1; attempt++ {
		upstreamURL := p.Upstream + strippedPath
		if req.URL.RawQuery != "" {
			upstreamURL += "?" + req.URL.RawQuery
		}
		upReq, err := http.NewRequestWithContext(req.Context(), req.Method, upstreamURL, bytes.NewReader(inBody))
		if err != nil {
			return 0, nil, nil, false, true, "build request: " + err.Error()
		}
		copyHeaders(upReq.Header, req.Header)
		upReq.Header.Del("Authorization")
		upReq.Header.Del("Host")
		if p.AuthHeader != "" {
			// Header auth with a provider-specific name (exa: "x-api-key").
			// The key is the bare value - no "Bearer " prefix - and it
			// replaces any client-supplied value, so rotation just works.
			upReq.Header.Set(p.AuthHeader, key)
		} else if p.AuthQueryParam != "" {
			// Query-param auth (apify): the key rides in the URL, not a header.
			// Set replaces any client-supplied value, so rotation just works.
			q := upReq.URL.Query()
			q.Set(p.AuthQueryParam, key)
			upReq.URL.RawQuery = q.Encode()
		} else {
			upReq.Header.Set("Authorization", "Bearer "+key)
		}
		upReq.Host = p.UpstreamHost
		for k := range upReq.Header {
			if isHopByHop(k) {
				upReq.Header.Del(k)
			}
		}

		resp, err := client.Do(upReq)
		if err != nil {
			lastErr = "net: " + err.Error()
			// network error: retry same key with backoff if attempts remain
			if attempt < len(backoffSchedule) && r.sleepOrCancel(req, backoffSchedule[attempt]) {
				return 0, nil, nil, false, true, "canceled"
			}
			if attempt >= len(backoffSchedule) {
				r.log.warn("upstream request error, giving up on key", "profile", p.Name, "key", idx, "err", err)
				return 0, nil, nil, false, true, lastErr
			}
			continue
		}

		b, overCap := readCapped(resp.Body, r.cfg.MaxBodyBytes)
		_ = resp.Body.Close()

		if overCap {
			return resp.StatusCode, resp.Header, b, true, false, ""
		}

		if shouldRetry(resp.StatusCode, false) {
			lastErr = "status " + strconv.Itoa(resp.StatusCode)
			// transient status (403/5xx): backoff and retry SAME key. A 403 gets
			// a smaller budget (Firecrawl documents it as non-retryable - it's a
			// permission/edge block, so hammering it 6x per key just churns);
			// p.Max403Retries == 0 keeps the legacy full backoff.
			budget := len(backoffSchedule)
			if resp.StatusCode == 403 && p.Max403Retries > 0 && p.Max403Retries < budget {
				budget = p.Max403Retries
			}
			if attempt < budget {
				r.log.warn("transient upstream status, backing off", "profile", p.Name, "key", idx, "status", resp.StatusCode, "attempt", attempt+1)
				if r.sleepOrCancel(req, backoffSchedule[attempt]) {
					return resp.StatusCode, resp.Header, b, false, true, "canceled"
				}
				continue
			}
			// backoff exhausted on this key: signal rotate
			r.log.warn("transient status persisted, rotating", "profile", p.Name, "key", idx, "status", resp.StatusCode)
			return resp.StatusCode, resp.Header, b, false, true, lastErr
		}

		return resp.StatusCode, resp.Header, b, false, false, ""
	}
	return 0, nil, nil, false, true, lastErr
}

// sleepOrCancel sleeps for d, returning true if the request was canceled during
// the sleep (caller should abort). Cancellation propagates the client context.
func (r *rotator) sleepOrCancel(req *http.Request, d time.Duration) bool {
	if d <= 0 {
		return false
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return false
	case <-req.Context().Done():
		return true
	}
}

// costOf reports how much of a key's balance one successful response consumed,
// in that profile's own unit, so the pool can decrement its predicted balance.
//
// exa: costDollars.total -> microUSD. Exa has no balance endpoint, so this is
// the only signal; a search costs $0.007 = 7000 microUSD. When the field is
// missing we return 0 rather than the 1 the other profiles fall back to,
// because 1 microUSD ($0.000001) is not a meaningful guess.
//
// everyone else: Firecrawl's creditsUsed, whose caller turns -1 into a 1-credit
// estimate (Decrement treats cost <= 0 as 1).
func costOf(p *Profile, body []byte) int64 {
	if p != nil && p.Name == "exa" {
		if micro := extractExaCostMicro(body); micro > 0 {
			return micro
		}
		return 0
	}
	return extractCreditsUsed(body)
}

// extractCreditsUsed reads a Firecrawl response's top-level creditsUsed field
// (present on scrape/search/crawl responses). Returns -1 when absent so the
// caller can fall back to a 1-credit estimate.
func extractCreditsUsed(body []byte) int64 {
	var env struct {
		CreditsUsed int64 `json:"creditsUsed"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.CreditsUsed == 0 {
		return -1
	}
	return env.CreditsUsed
}

func rejectKind(status int) string {
	switch status {
	case 402, 432, 433:
		return "exhausted"
	case 429:
		return "rate"
	case 401:
		return "auth"
	default:
		return "retry"
	}
}

func isJSON(h http.Header) bool {
	ct := strings.ToLower(h.Get("Content-Type"))
	return strings.Contains(ct, "json")
}

func copyHeaders(dst, src http.Header) {
	for k, vs := range src {
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func readCapped(r io.Reader, cap int64) ([]byte, bool) {
	if cap == 0 {
		b, _ := io.ReadAll(r)
		return b, false
	}
	lr := io.LimitReader(r, cap+1)
	b, _ := io.ReadAll(lr)
	if int64(len(b)) > cap {
		return b, true
	}
	return b, false
}

func writeRawResponse(w http.ResponseWriter, status int, h http.Header, body []byte) {
	for k, vs := range h {
		if isHopByHop(k) {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func isHopByHop(k string) bool {
	switch k {
	case "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Te", "Trailers", "Transfer-Encoding", "Upgrade":
		return true
	}
	return false
}
