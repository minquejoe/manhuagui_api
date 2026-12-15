package xrayproxy

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/Aoi-hosizora/manhuagui-api/internal/pkg/static"
)

// Content-aware node health tracking.
//
// A node can be perfectly reachable (xray observatory says "alive") while
// manhuagui's WAF answers every request through it with a 403 page. So node
// health is judged by real results instead of reachability:
//
//   - passive: HttpService reports the outcome of every proxied request. 403 /
//     429 responses trigger an immediate verification of the node, network
//     errors and 5xx count towards fail-threshold;
//   - active: every health-interval the current node is verified;
//   - verification = GET https://www.manhuagui.com/ through the node must
//     return 200 and contain the site marker;
//   - a node failing verification is benched (excluded from selection) for
//     bench-base seconds, doubling on repeated failures up to bench-max, and
//     the manager fails over to the next ranked candidate immediately.

// FailureKind classifies a failed proxied request.
type FailureKind int

const (
	FailureNetwork FailureKind = iota // connection / timeout error
	FailureServer                     // upstream 5xx
	FailureBlocked                    // upstream 403 / 429 (WAF), verified immediately
)

func (k FailureKind) String() string {
	switch k {
	case FailureNetwork:
		return "network error"
	case FailureServer:
		return "server error"
	case FailureBlocked:
		return "blocked"
	}
	return "unknown"
}

const (
	verifyCacheTTL     = 20 * time.Second
	maxFailoverTries   = 5
	maxCandidates      = 5
	siteMarker         = "manhuagui"
	siteProbeBodyLimit = 64 << 10 // site marker appears in the first few KB
	probeBodyLimit     = 2 << 20
	allBlockedHaltSize = 3 // stop benching after this many consecutive verify failures in one failover
)

type nodeHealth struct {
	fails      uint32
	benchUntil time.Time
	benchCount int
	lastReason string
}

type verifyResult struct {
	tag string
	ok  bool
	at  time.Time
}

// BenchedNode is exposed in the proxy status.
type BenchedNode struct {
	Tag    string    `json:"tag"`
	Name   string    `json:"name,omitempty"`
	Until  time.Time `json:"until"`
	Count  int       `json:"count"`
	Reason string    `json:"reason,omitempty"`
}

// CurrentTag returns the outbound tag currently used for proxied requests.
func (m *Manager) CurrentTag() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.currentTag
}

func (m *Manager) healthOfLocked(tag string) *nodeHealth {
	h, ok := m.health[tag]
	if !ok {
		h = &nodeHealth{}
		m.health[tag] = h
	}
	return h
}

func (m *Manager) isBenchedLocked(tag string, now time.Time) bool {
	h, ok := m.health[tag]
	return ok && now.Before(h.benchUntil)
}

// ReportSuccess resets the failure counter of the node that served a request.
func (m *Manager) ReportSuccess(tag string) {
	if tag == "" {
		return
	}
	m.mu.Lock()
	if h, ok := m.health[tag]; ok {
		h.fails = 0
	}
	m.mu.Unlock()
}

// ReportFailure records a failed proxied request served by node tag. When the
// failure is severe enough, the node is verified; if verification fails it is
// benched and the manager fails over to another node. Returns true when the
// current node is now different from tag, so an idempotent request should be
// retried once.
func (m *Manager) ReportFailure(tag string, kind FailureKind, reason string) bool {
	if tag == "" {
		return false
	}
	threshold := m.cfg.FailThreshold
	if threshold == 0 {
		threshold = 3
	}

	m.mu.Lock()
	if m.currentTag != tag {
		m.mu.Unlock()
		return m.currentTag != "" // somebody already failed over
	}
	h := m.healthOfLocked(tag)
	if kind == FailureBlocked {
		h.fails = threshold
	} else {
		h.fails++
	}
	need := h.fails >= threshold
	m.mu.Unlock()
	if !need {
		return false
	}

	// serialize verification + failover; concurrent failing requests queue
	// here and then simply see that the node has been switched already
	m.failMu.Lock()
	defer m.failMu.Unlock()
	if cur := m.CurrentTag(); cur != tag {
		return cur != ""
	}
	if !m.selectMu.TryLock() {
		return false // a full selection round is running, it will skip bad nodes
	}
	defer m.selectMu.Unlock()

	if m.verifyNodeLocked(tag, true) {
		m.mu.Lock()
		h.fails = 0
		m.mu.Unlock()
		m.logger.Infof("[xray] node %s still serves manhuagui fine, ignoring %s (%s)", m.displayTag(tag), kind, reason)
		return false
	}
	m.benchNode(tag, fmt.Sprintf("%s: %s", kind, reason))
	return m.failoverLocked(tag)
}

// healthCheck actively verifies the current node and the image CDN through it.
func (m *Manager) healthCheck() {
	m.mu.RLock()
	tag, ready, alive := m.currentTag, m.ready, len(m.latency)
	m.mu.RUnlock()
	if !ready || tag == "" || alive == 0 {
		// healCheck handles startup failures, xray exits, and all-nodes-dead recovery
		return
	}
	m.failMu.Lock()
	defer m.failMu.Unlock()
	if !m.selectMu.TryLock() {
		return
	}
	defer m.selectMu.Unlock()
	if m.CurrentTag() != tag {
		return
	}

	if !m.verifyNodeLocked(tag, false) {
		m.benchNode(tag, "health check: manhuagui not served")
		m.failoverLocked(tag)
		return
	}

	// node verified healthy: decay previous bench penalty so an old transient
	// failure does not permanently keep it at max backoff
	m.mu.Lock()
	if h, ok := m.health[tag]; ok {
		h.fails = 0
		h.benchCount = 0
	}
	m.mu.Unlock()

	// manhuagui is fine through this node: if the image CDN is not, the CDN
	// host itself has probably changed or died -> re-discover it
	if probe := m.imageProbeURL(); probe != "" {
		if _, ok := m.timedGet(probe, 10*time.Second, false); !ok {
			if _, ok = m.timedGet(probe, 10*time.Second, false); !ok {
				m.logger.Warnf("[cdn] image CDN %s unreachable through healthy node %s, re-discovering", probe, m.displayTag(tag))
				go m.discoverImageCDN(true)
			}
		}
	}
}

// benchNode excludes a node from selection for an exponentially growing time.
// If the node is already benched, it avoids incrementing benchCount repeatedly.
func (m *Manager) benchNode(tag, reason string) {
	base := time.Duration(m.cfg.BenchBase) * time.Second
	if base <= 0 {
		base = 10 * time.Minute
	}
	max := time.Duration(m.cfg.BenchMax) * time.Second
	if max <= 0 {
		max = 2 * time.Hour
	}
	now := time.Now()
	m.mu.Lock()
	h := m.healthOfLocked(tag)
	if now.Before(h.benchUntil) {
		h.lastReason = reason
		h.fails = 0
		m.mu.Unlock()
		return
	}
	h.benchCount++
	d := base
	for i := 1; i < h.benchCount && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	h.benchUntil = now.Add(d)
	h.fails = 0
	h.lastReason = reason
	name := m.nodeNames[tag]
	m.mu.Unlock()
	m.logger.Warnf("[xray] benched node %s for %s (#%d): %s", displayName(tag, name), d, h.benchCount, reason)
}

// failoverLocked switches from the failed node to the next healthy candidate.
// The caller must hold selectMu. Every candidate is verified before it is
// used. Returns true when a working node has been pinned.
func (m *Manager) failoverLocked(failed string) bool {
	now := time.Now()
	m.mu.RLock()
	ordered := make([]string, 0, len(m.candidates)+len(m.latency))
	seen := map[string]bool{failed: true}
	for _, t := range m.candidates {
		if !seen[t] && !m.isBenchedLocked(t, now) {
			ordered = append(ordered, t)
			seen[t] = true
		}
	}
	// then every other alive node by observatory latency
	rest := make([]string, 0, len(m.latency))
	for t := range m.latency {
		if !seen[t] && !m.isBenchedLocked(t, now) {
			rest = append(rest, t)
		}
	}
	lat := m.latency
	sort.Slice(rest, func(i, j int) bool { return lat[rest[i]] < lat[rest[j]] })
	m.mu.RUnlock()
	ordered = append(ordered, rest...)

	consecutiveFails := 0
	for i, t := range ordered {
		if i >= maxFailoverTries {
			break
		}
		if m.verifyNodeLocked(t, true) {
			m.mu.Lock()
			m.currentTag = t
			m.mu.Unlock()
			m.logger.Infof("[xray] failover %s -> %s", m.displayTag(failed), m.displayTag(t))
			return true
		}
		consecutiveFails++
		if consecutiveFails >= allBlockedHaltSize {
			m.logger.Errorf("[xray] manhuagui rejects %d different nodes in a row: likely a site-side / request problem "+
				"rather than a node problem, not benching more nodes", consecutiveFails)
			break
		}
		m.benchNode(t, "failover verification failed")
	}

	// nothing verified: restore previous override, trigger a subscription
	// refresh / DNS re-resolve (in case relay IPs rotated), and reschedule
	// selection if observatory still has alive nodes
	_ = m.overrideBalancer(failed)
	m.mu.RLock()
	alive := len(m.latency)
	m.mu.RUnlock()
	if alive == 0 || consecutiveFails >= allBlockedHaltSize {
		m.logger.Errorf("[xray] failover from %s found no working node, triggering subscription refresh / DNS re-resolve", m.displayTag(failed))
		m.triggerRefresh()
	} else {
		m.logger.Errorf("[xray] failover from %s found no working node, scheduling full re-selection", m.displayTag(failed))
		m.triggerReselect()
	}
	return false
}

// verifyNodeLocked pins the balancer to tag and checks that manhuagui serves a
// real page through it. Caller must hold selectMu (the balancer override is
// global). Results are cached for a short time when useCache is set.
func (m *Manager) verifyNodeLocked(tag string, useCache bool) bool {
	m.mu.RLock()
	last := m.lastVerify
	m.mu.RUnlock()
	if useCache && last.tag == tag && time.Since(last.at) < verifyCacheTTL {
		return last.ok
	}
	if err := m.overrideBalancer(tag); err != nil {
		m.logger.Warnf("[xray] verify %s: override failed: %v", m.displayTag(tag), err)
		return false
	}
	ok := false
	for attempt := 0; attempt < 2 && !ok; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
		_, ok = m.timedGet(static.HOMEPAGE_URL+"/", 12*time.Second, true)
	}
	m.mu.Lock()
	m.lastVerify = verifyResult{tag: tag, ok: ok, at: time.Now()}
	m.mu.Unlock()
	return ok
}

// timedGet issues a GET through the local socks proxy (whatever node the
// balancer currently selects) with browser headers and validates the result:
// for manhuagui pages the status must be 200 and the body must contain the
// site marker (a WAF 403/404 nginx page fails); for other hosts any status
// below 400, or 404, counts as reachable.
func (m *Manager) timedGet(rawURL string, timeout time.Duration, _ bool) (int64, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0, false
	}
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(m.ProxyURL()), DisableKeepAlives: true},
		Timeout:   timeout,
	}
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return 0, false
	}
	setBrowserHeaders(req)
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	strict := isSiteHost(u.Hostname())
	if strict {
		bs, err := io.ReadAll(io.LimitReader(resp.Body, siteProbeBodyLimit))
		if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(string(bs)), siteMarker) {
			return 0, false
		}
	} else {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, probeBodyLimit))
		if resp.StatusCode >= 400 && resp.StatusCode != http.StatusNotFound {
			return 0, false
		}
	}
	return time.Since(start).Milliseconds(), true
}

func isSiteHost(host string) bool {
	host = strings.ToLower(host)
	return host == "manhuagui.com" || strings.HasSuffix(host, ".manhuagui.com")
}

func setBrowserHeaders(req *http.Request) {
	req.Header.Set("User-Agent", static.USER_AGENT)
	req.Header.Set("Referer", static.REFERER)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
}

func (m *Manager) displayTag(tag string) string {
	m.mu.RLock()
	name := m.nodeNames[tag]
	m.mu.RUnlock()
	return displayName(tag, name)
}

// benchedSnapshot lists currently benched nodes for the status endpoint.
// Caller must hold m.mu (read).
func (m *Manager) benchedSnapshotLocked() []BenchedNode {
	now := time.Now()
	out := make([]BenchedNode, 0)
	for tag, h := range m.health {
		if now.Before(h.benchUntil) {
			out = append(out, BenchedNode{Tag: tag, Name: m.nodeNames[tag], Until: h.benchUntil, Count: h.benchCount, Reason: h.lastReason})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Until.Before(out[j].Until) })
	return out
}
