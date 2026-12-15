package xrayproxy

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Aoi-hosizora/manhuagui-api/internal/pkg/config"
	"github.com/Aoi-hosizora/manhuagui-api/internal/pkg/static"
	"github.com/sirupsen/logrus"
)

const (
	// defaultXrayVersion is the pinned Xray-core release tag used when neither
	// proxy.xray-version nor the GitHub latest API is available.
	defaultXrayVersion = "v26.3.27"
	xrayReleaseURL     = "https://github.com/XTLS/Xray-core/releases/download/%s/Xray-linux-%s.zip"
	xrayLatestAPI      = "https://api.github.com/repos/XTLS/Xray-core/releases/latest"

	// maxMeasureCandidates limits how many nodes are serially re-measured in
	// one selection round, so the manager loop never blocks for minutes.
	maxMeasureCandidates = 10
)

var (
	aliveRe = regexp.MustCompile(`the outbound (\S+) is alive:([0-9.]+)`)
	deadRe  = regexp.MustCompile(`the outbound (\S+) is dead`)
)

// Status is a snapshot of the proxy manager state, exposed via GET /v1/proxy/status.
type Status struct {
	Enabled         bool          `json:"enabled"`
	Ready           bool          `json:"ready"`
	NodeCount       int           `json:"node_count"`
	CurrentTag      string        `json:"current_tag,omitempty"`
	CurrentNode     string        `json:"current_node,omitempty"`
	CurrentLatency  int64         `json:"current_latency_ms,omitempty"`
	Candidates      []string      `json:"candidates,omitempty"`
	Benched         []BenchedNode `json:"benched,omitempty"`
	ImageCDN        *ImageCDN     `json:"image_cdn,omitempty"`
	LastUpdated     time.Time     `json:"last_updated,omitempty"`
	RefreshInterval uint64        `json:"refresh_interval_seconds"`
	ProbeInterval   uint64        `json:"probe_interval_seconds"`
	ProbeURL        string        `json:"probe_url"`
	Subscriptions   []string      `json:"subscriptions"`
}

// Manager owns the xray child process: it fetches the subscription, generates
// the xray config, (re)starts xray when the node list changes, and reports the
// currently selected lowest-latency node.
type Manager struct {
	cfg    *config.ProxyConfig
	logger *logrus.Logger

	mu               sync.RWMutex
	cmd              *exec.Cmd
	cmdDone          chan struct{} // closed when current xray process exits
	logDone          chan struct{} // stops the xray log follower
	ready            bool
	configHash       string
	latency          map[string]int64  // tag -> latest measured latency in ms
	nodeNames        map[string]string // tag -> display name
	nodeCount        int
	lastUpdate       time.Time
	currentTag       string
	lastRefresh      time.Time // last successful subscription refresh
	lastRefreshTry   time.Time // last subscription refresh attempt (for retry backoff)
	refreshFailCount int       // consecutive subscription refresh failures
	usingCache       bool      // true when running from cached subscription lines

	selectMu sync.Mutex // serializes selectBestNode rounds (initial + ticker)

	reselectCh chan struct{} // buffered trigger: re-select the node (pin died / refreshed)
	refreshCh  chan struct{} // buffered trigger: refresh subscription & re-resolve node IPs

	// content-aware health / failover (health.go)
	failMu     sync.Mutex             // serializes verification + failover
	health     map[string]*nodeHealth // tag -> health state
	candidates []string               // ranked verified nodes from the last selection
	lastVerify verifyResult

	// image CDN discovery (cdn.go)
	cdnMu      sync.Mutex
	cdn        *ImageCDN
	lastCDNTry time.Time

	applyMu sync.Mutex // serializes xray config rebuild + restart
	nodes   []*Node    // last parsed nodes, to rebuild the config without refetching

	stopCh chan struct{}
	wg     sync.WaitGroup // loop goroutine
	scanWg sync.WaitGroup // log scanner goroutines
}

func NewManager(cfg *config.ProxyConfig, logger *logrus.Logger) *Manager {
	if cfg == nil {
		cfg = &config.ProxyConfig{}
	}
	return &Manager{
		cfg:        cfg,
		logger:     logger,
		latency:    make(map[string]int64),
		nodeNames:  make(map[string]string),
		health:     make(map[string]*nodeHealth),
		reselectCh: make(chan struct{}, 1),
		refreshCh:  make(chan struct{}, 1),
	}
}

// Start launches the manager background loop. It never fails fatally: if the
// proxy cannot be prepared, the API keeps running with direct connections.
func (m *Manager) Start() {
	if !m.cfg.Enabled {
		m.logger.Warn("[xray] proxy is disabled in config (proxy.enabled)")
		return
	}
	if len(m.cfg.Subscriptions) == 0 {
		m.logger.Warn("[xray] proxy is enabled but no subscription configured (proxy.subscriptions)")
		return
	}
	m.stopCh = make(chan struct{})
	if err := m.ensureBinary(); err != nil {
		m.logger.Errorf("[xray] failed to prepare xray binary: %v", err)
		return
	}
	m.logger.Infof("[xray] manager started: %d subscription(s), refresh every %ds, probe every %ds",
		len(m.cfg.Subscriptions), m.cfg.RefreshInterval, m.cfg.ProbeInterval)
	m.wg.Add(1)
	go m.loop()
}

// Stop shuts down the manager and its xray child process.
func (m *Manager) Stop() {
	if m.stopCh == nil {
		return
	}
	close(m.stopCh)
	m.wg.Wait() // loop goroutine fully done (no more scanWg.Add)
	m.stopXray()
	m.scanWg.Wait() // log scanners exit once the process is dead
	m.logger.Info("[xray] manager stopped")
}

func (m *Manager) loop() {
	defer m.wg.Done()
	m.refresh(false)
	refreshTicker := time.NewTicker(time.Duration(m.cfg.RefreshInterval) * time.Second)
	probeTicker := time.NewTicker(time.Duration(m.cfg.ProbeInterval) * time.Second)
	healTicker := time.NewTicker(30 * time.Second)
	healthInterval := time.Duration(m.cfg.HealthInterval) * time.Second
	if healthInterval <= 0 {
		healthInterval = 2 * time.Minute
	}
	healthTicker := time.NewTicker(healthInterval)
	cdnInterval := time.Duration(m.cfg.ImageCDNInterval) * time.Second
	if cdnInterval <= 0 {
		cdnInterval = 6 * time.Hour
	}
	cdnTicker := time.NewTicker(cdnInterval)
	defer refreshTicker.Stop()
	defer probeTicker.Stop()
	defer healTicker.Stop()
	defer healthTicker.Stop()
	defer cdnTicker.Stop()

	pinned := m.cfg.PinNode != "" // pinned mode: keep the node stable
	for {
		select {
		case <-m.stopCh:
			return
		case <-refreshTicker.C:
			m.refresh(false)
		case <-m.refreshCh:
			m.mu.RLock()
			lastTry, nodeCount := m.lastRefreshTry, m.nodeCount
			m.mu.RUnlock()
			if nodeCount == 0 || lastTry.IsZero() || time.Since(lastTry) >= 5*time.Minute {
				m.refresh(true)
			}
		case <-probeTicker.C:
			m.report()
			if !pinned {
				// legacy mode: re-select every probe interval
				m.selectMu.Lock()
				m.selectBestNode()
				m.selectMu.Unlock()
			}
		case <-m.reselectCh:
			// pinned mode: current node died or subscription refreshed
			m.selectMu.Lock()
			m.selectBestNode()
			m.selectMu.Unlock()
		case <-healTicker.C:
			m.healCheck()
		case <-healthTicker.C:
			m.healthCheck()
		case <-cdnTicker.C:
			go m.discoverImageCDN(false)
		}
	}
}

func retryBackoff(fails int) time.Duration {
	if fails <= 1 {
		return 15 * time.Second
	}
	d := 15 * time.Second
	for i := 1; i < fails && d < 5*time.Minute; i++ {
		d *= 2
	}
	if d > 5*time.Minute {
		return 5 * time.Minute
	}
	return d
}

// healCheck keeps the xray proxy alive across boot-time DNS glitches, xray
// crashes, and relay IP rotations:
//  1. If no nodes are loaded or xray isn't ready, retry refresh with capped
//     exponential backoff (15s..5m) instead of waiting 24h for refreshTicker.
//  2. If running on a cached subscription from an offline boot, retry the live
//     fetch every 5m.
//  3. If every node in the observatory is dead (verified against the balancer's
//     observatory PrincipleTarget — NOT our own Override), refresh the
//     subscription and re-resolve relay IPs.
func (m *Manager) healCheck() {
	now := time.Now()
	m.mu.RLock()
	nodeCount := m.nodeCount
	ready := m.ready
	alive := len(m.latency)
	lastUpdate := m.lastUpdate
	lastRefresh := m.lastRefresh
	lastTry := m.lastRefreshTry
	failCount := m.refreshFailCount
	usingCache := m.usingCache
	m.mu.RUnlock()

	if nodeCount == 0 || !ready {
		backoff := retryBackoff(failCount)
		if !lastTry.IsZero() && now.Sub(lastTry) < backoff {
			return
		}
		m.logger.Warnf("[xray] proxy not ready (nodes=%d, ready=%v), retrying subscription refresh", nodeCount, ready)
		m.refresh(true)
		return
	}

	if usingCache {
		if lastTry.IsZero() || now.Sub(lastTry) >= 5*time.Minute {
			m.logger.Info("[xray] running on cached subscription, retrying live subscription fetch")
			m.refresh(false)
		}
		return
	}

	if alive > 0 {
		return
	}
	// give xray a grace period right after startup/restart to complete its first probe round
	if !lastUpdate.IsZero() && now.Sub(lastUpdate) < 45*time.Second {
		return
	}
	// Check ONLY the observatory's PrincipleTarget (never Override, which
	// keeps returning our pinned tag even when every outbound is dead).
	if _, principle, err := m.queryBalancerState(); err == nil && principle != "" && principle != "direct" {
		m.logger.Warnf("[xray] no probe results parsed but balancer observatory selects %s, triggering re-selection", principle)
		m.triggerReselect()
		return
	}
	if lastRefresh.IsZero() || now.Sub(lastRefresh) >= 5*time.Minute {
		m.logger.Warnf("[xray] all %d nodes are dead, refreshing subscription and re-resolving node IPs", nodeCount)
		m.refresh(true)
	}
}

// triggerReselect requests a node re-selection without blocking.
func (m *Manager) triggerReselect() {
	select {
	case m.reselectCh <- struct{}{}:
	default:
	}
}

// triggerRefresh requests a subscription refresh + DNS re-resolution without blocking.
func (m *Manager) triggerRefresh() {
	select {
	case m.refreshCh <- struct{}{}:
	default:
	}
}

func (m *Manager) subCachePath() string {
	return filepath.Join(filepath.Dir(m.cfg.XrayConfig), "subscription.cache")
}

// refresh re-fetches the subscription, regenerates the xray config, and
// restarts xray if the node list/IPs changed (or forceRestart is set).
func (m *Manager) refresh(forceRestart bool) {
	now := time.Now()
	lines := make([]string, 0)
	for _, sub := range m.cfg.Subscriptions {
		body, err := m.fetchSubscription(sub)
		if err != nil {
			m.logger.Errorf("[xray] failed to fetch subscription %s: %v", sub, err)
			continue
		}
		text, err := decodeSubscription(body)
		if err != nil {
			m.logger.Errorf("[xray] failed to decode subscription %s: %v", sub, err)
			continue
		}
		lines = append(lines, strings.Split(text, "\n")...)
	}

	fromCache := false
	if len(lines) > 0 {
		// persist decoded lines so a future boot during a transient outage can still start xray
		cachePath := m.subCachePath()
		if err := os.MkdirAll(filepath.Dir(cachePath), 0o755); err == nil {
			_ = os.WriteFile(cachePath, []byte(strings.Join(lines, "\n")), 0o600)
		}
	} else {
		m.mu.RLock()
		needFallback := m.nodeCount == 0 || !m.ready
		m.mu.RUnlock()
		if needFallback {
			if cached, err := os.ReadFile(m.subCachePath()); err == nil && len(bytes.TrimSpace(cached)) > 0 {
				lines = strings.Split(string(cached), "\n")
				fromCache = true
				m.logger.Warnf("[xray] live subscription fetch failed, falling back to cached subscription (%s)", m.subCachePath())
			}
		}
	}

	nodes, warnings := parseNodes(lines)
	for _, w := range warnings {
		m.logger.Warnf("[xray] %s", w)
	}
	if len(nodes) == 0 {
		m.logger.Error("[xray] no usable node parsed from subscriptions")
		m.mu.Lock()
		m.lastRefreshTry = now
		m.refreshFailCount++
		m.mu.Unlock()
		return
	}

	// resolve node server hostnames to IPs via reliable public DNS (the system
	// resolver is often flaky for these CDN relay hostnames); unresolvable
	// nodes are dropped here
	nodes, resWarnings := resolveNodeAddresses(nodes)
	for _, w := range resWarnings {
		m.logger.Warnf("[xray] %s", w)
	}
	if len(nodes) == 0 {
		m.logger.Error("[xray] no usable node left after DNS resolution")
		m.mu.Lock()
		m.lastRefreshTry = now
		m.refreshFailCount++
		m.mu.Unlock()
		return
	}

	m.mu.Lock()
	m.lastRefreshTry = now
	m.refreshFailCount = 0
	m.usingCache = fromCache
	m.nodes = nodes
	m.mu.Unlock()
	m.applyNodes(nodes, true, forceRestart)
}

// rebuild regenerates the xray config from the last parsed node list (for
// example when image CDN discovery updates the observatory probe target).
func (m *Manager) rebuild(fromRefresh bool) {
	m.mu.RLock()
	nodes := m.nodes
	m.mu.RUnlock()
	if len(nodes) == 0 {
		return
	}
	m.applyNodes(nodes, fromRefresh, false)
}

func (m *Manager) applyNodes(nodes []*Node, fromRefresh, forceRestart bool) {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()

	probeURL := m.effectiveProbeURL()
	cfgMap := buildXrayConfig(m.cfg, nodes, probeURL)
	bs, err := json.MarshalIndent(cfgMap, "", "  ")
	if err != nil {
		m.logger.Errorf("[xray] failed to marshal xray config: %v", err)
		return
	}
	hash := hashOf(bs)

	m.mu.RLock()
	unchanged := !forceRestart && hash == m.configHash && m.cmd != nil && m.cmd.Process != nil && m.ready
	m.mu.RUnlock()
	if unchanged {
		if fromRefresh {
			m.mu.Lock()
			m.lastRefresh = time.Now()
			m.mu.Unlock()
			m.logger.Infof("[xray] subscription unchanged (%d nodes), skip restart", len(nodes))
		}
		return
	}

	dir := filepath.Dir(m.cfg.XrayConfig)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		m.logger.Errorf("[xray] failed to create config dir: %v", err)
		return
	}
	if err := os.WriteFile(m.cfg.XrayConfig, bs, 0o644); err != nil {
		m.logger.Errorf("[xray] failed to write xray config: %v", err)
		return
	}
	if err := m.testConfig(); err != nil {
		m.logger.Errorf("[xray] xray config test failed, keep old config: %v", err)
		return
	}

	names := make(map[string]string, len(nodes))
	for _, n := range nodes {
		names[n.Tag] = n.Name
	}
	now := time.Now()
	m.mu.Lock()
	m.configHash = hash
	m.nodeNames = names
	m.nodeCount = len(nodes)
	m.lastUpdate = now
	if fromRefresh {
		m.lastRefresh = now
		// reset old bench timers when relay IPs / subscription refreshed
		m.health = make(map[string]*nodeHealth)
		m.candidates = nil
		m.lastVerify = verifyResult{}
	}
	m.latency = make(map[string]int64)
	prevTag := m.currentTag
	m.currentTag = ""
	m.mu.Unlock()

	if err := m.restartXray(); err != nil {
		m.logger.Errorf("[xray] failed to start xray: %v", err)
		return
	}
	m.logger.Infof("[xray] xray started with %d nodes, probing %s every %ds", len(nodes), probeURL, m.cfg.ProbeInterval)

	// keep the previous node pinned right after a config-only rebuild (e.g.
	// CDN probe change) until the fresh observatory results arrive
	if !fromRefresh && prevTag != "" {
		if err := m.overrideBalancer(prevTag); err == nil {
			m.mu.Lock()
			m.currentTag = prevTag
			m.mu.Unlock()
		}
	}

	// wait briefly for the first observatory probe results, then select
	time.AfterFunc(15*time.Second, func() {
		m.triggerReselect()
	})
}

// report logs the currently pinned/selected node and the probe latencies.
func (m *Manager) report() {
	m.mu.RLock()
	names := make(map[string]string, len(m.nodeNames))
	for k, v := range m.nodeNames {
		names[k] = v
	}
	latency := make(map[string]int64, len(m.latency))
	for k, v := range m.latency {
		latency[k] = v
	}
	m.mu.RUnlock()

	if len(latency) == 0 {
		m.logger.Debug("[xray] no probe result yet")
		return
	}

	type item struct {
		tag  string
		ms   int64
		name string
	}
	items := make([]item, 0, len(latency))
	for tag, ms := range latency {
		items = append(items, item{tag: tag, ms: ms, name: names[tag]})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ms < items[j].ms })
	best := items[0]

	sel := ""
	if out, err := m.queryBalancer(); err == nil {
		sel = out
	}

	m.mu.Lock()
	if sel != "" {
		m.currentTag = sel
	} else {
		m.currentTag = best.tag
	}
	m.mu.Unlock()

	top := items
	if len(top) > 3 {
		top = top[:3]
	}
	parts := make([]string, 0, len(top))
	for _, it := range top {
		parts = append(parts, fmt.Sprintf("%s %dms", displayName(it.tag, it.name), it.ms))
	}
	if sel != "" {
		m.logger.Infof("[xray] balancer selected %s | top: %s", displayName(sel, names[sel]), strings.Join(parts, ", "))
	} else {
		m.logger.Infof("[xray] best node %s | top: %s", displayName(best.tag, best.name), strings.Join(parts, ", "))
	}
}

// selectBestNode measures every alive (non-benched) node against probe-url
// (from the observatory results) plus each probe-extra-url (content-verified),
// saves the ranked standby candidates, and pins the node with the lowest
// combined latency.
func (m *Manager) selectBestNode() {
	extraURLs := m.cfg.ProbeExtraURLs
	if len(extraURLs) == 0 {
		extraURLs = []string{static.HOMEPAGE_URL + "/"}
	}
	now := time.Now()
	m.mu.RLock()
	names := make(map[string]string, len(m.nodeNames))
	for k, v := range m.nodeNames {
		names[k] = v
	}
	latency := make(map[string]int64, len(m.latency))
	for k, v := range m.latency {
		latency[k] = v
	}
	prevTag := m.currentTag
	tags := make([]string, 0, len(latency))
	allTags := make([]string, 0, len(latency))
	for tag := range latency {
		allTags = append(allTags, tag)
		if !m.isBenchedLocked(tag, now) {
			tags = append(tags, tag)
		}
	}
	m.mu.RUnlock()

	if len(allTags) == 0 {
		m.logger.Debug("[xray] node selection skipped: no probe result yet")
		return
	}
	if len(tags) == 0 {
		m.logger.Warn("[xray] all alive nodes are currently benched, retrying them anyway")
		tags = allTags
	}

	// measure only the fastest candidates: the extra probes run serially
	// (each overrides the balancer), so measuring every node would block the
	// manager loop for minutes
	sort.Slice(tags, func(i, j int) bool { return latency[tags[i]] < latency[tags[j]] })
	if len(tags) > maxMeasureCandidates {
		tags = tags[:maxMeasureCandidates]
	}

	// pin-node mode: if the configured node name/tag is alive and not benched,
	// verify it serves manhuagui and pin it directly
	if pin := strings.TrimSpace(m.cfg.PinNode); pin != "" && pin != "auto" {
		for _, tag := range tags {
			if tag == pin || names[tag] == pin {
				if m.verifyNodeLocked(tag, false) {
					m.mu.Lock()
					m.currentTag = tag
					m.mu.Unlock()
					m.logger.Infof("[xray] pinned configured node %s", displayName(tag, names[tag]))
					return
				}
				m.benchNode(tag, "configured pin failed manhuagui verification")
				break
			}
		}
		m.logger.Warnf("[xray] configured node %q unavailable, falling back to measured selection", pin)
	}

	type score struct {
		tag     string
		name    string
		primary int64 // probe-url latency (observatory)
		extra   int64 // combined extra-url latencies
		total   int64
	}
	scores := make([]score, 0, len(tags))
	for _, tag := range tags {
		s := score{tag: tag, name: names[tag], primary: latency[tag]}
		dead := false
		for _, u := range extraURLs {
			ms, ok := m.measureViaNode(tag, u)
			if !ok {
				dead = true
				break
			}
			s.extra += ms
		}
		if dead {
			m.logger.Warnf("[xray] node %s failed extra probe, excluded", displayName(tag, names[tag]))
			continue
		}
		s.total = s.primary + s.extra
		scores = append(scores, s)
	}
	if len(scores) == 0 {
		m.logger.Warn("[xray] no node passed extra probing, keeping current selection")
		if prevTag != "" {
			_ = m.overrideBalancer(prevTag)
		}
		return
	}
	sort.Slice(scores, func(i, j int) bool { return scores[i].total < scores[j].total })
	best := scores[0]
	if err := m.overrideBalancer(best.tag); err != nil {
		m.logger.Errorf("[xray] failed to pin node %s: %v", displayName(best.tag, best.name), err)
		return
	}
	cands := make([]string, 0, maxCandidates)
	for i := 0; i < len(scores) && i < maxCandidates; i++ {
		cands = append(cands, scores[i].tag)
	}
	m.mu.Lock()
	m.currentTag = best.tag
	m.candidates = cands
	needCDN := m.cdn == nil && m.cdnAuto()
	m.mu.Unlock()

	top := scores
	if len(top) > 3 {
		top = top[:3]
	}
	parts := make([]string, 0, len(top))
	for _, s := range top {
		parts = append(parts, fmt.Sprintf("%s %dms(probe)+%dms(extra)=%dms", displayName(s.tag, s.name), s.primary, s.extra, s.total))
	}
	m.logger.Infof("[xray] pinned node %s | %s", displayName(best.tag, best.name), strings.Join(parts, ", "))
	if needCDN {
		go m.discoverImageCDN(false)
	}
}

// measureViaNode temporarily pins the balancer to the given node and times a
// content-verified HTTP GET to rawURL through the local socks proxy.
func (m *Manager) measureViaNode(tag, rawURL string) (int64, bool) {
	if err := m.overrideBalancer(tag); err != nil {
		return 0, false
	}
	return m.timedGet(rawURL, 12*time.Second, false)
}

// overrideBalancer pins the balancer selection to the given outbound tag via
// the xray RoutingService.
func (m *Manager) overrideBalancer(tag string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.cfg.XrayBin, "api", "bo",
		fmt.Sprintf("--server=127.0.0.1:%d", m.cfg.ApiPort), "-b", "balancer", tag)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func displayName(tag, name string) string {
	if name == "" {
		return tag
	}
	return fmt.Sprintf("%s (%s)", tag, name)
}

// ---------- xray process control ----------

func (m *Manager) restartXray() error {
	m.stopXray()

	// xray logs go to a file instead of a pipe: a stuck log reader can never
	// block xray, the log stays available for debugging, and the follower is
	// restarted together with every xray restart.
	logPath := m.cfg.XrayLog
	if logPath == "" {
		logPath = filepath.Join(filepath.Dir(m.cfg.XrayConfig), "xray.log")
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("failed to open xray log %s: %w", logPath, err)
	}
	cmd := exec.Command(m.cfg.XrayBin, "run", "-c", m.cfg.XrayConfig)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return err
	}
	_ = logFile.Close() // the child process owns the fd now

	logDone := make(chan struct{})
	cmdDone := make(chan struct{})
	m.mu.Lock()
	m.cmd = cmd
	m.cmdDone = cmdDone
	m.logDone = logDone
	m.mu.Unlock()

	// Reap the xray child process and detect unexpected exits so healCheck can restart it.
	go func() {
		err := cmd.Wait()
		close(cmdDone)
		m.mu.Lock()
		if m.cmd == cmd {
			m.cmd = nil
			m.cmdDone = nil
			m.ready = false
			if m.logDone != nil {
				close(m.logDone)
				m.logDone = nil
			}
			m.mu.Unlock()
			m.logger.Warnf("[xray] xray process exited unexpectedly: %v", err)
			return
		}
		m.mu.Unlock()
	}()

	m.scanWg.Add(1)
	go func() {
		defer m.scanWg.Done()
		m.tailXrayLog(logPath, logDone)
	}()
	m.waitPort()
	return nil
}

// tailXrayLog follows the xray log file and parses observatory probe results.
func (m *Manager) tailXrayLog(path string, done <-chan struct{}) {
	f, err := os.Open(path)
	if err != nil {
		m.logger.Errorf("[xray] failed to open xray log %s: %v", path, err)
		return
	}
	defer f.Close()
	reader := bufio.NewReaderSize(f, 64*1024)
	for {
		select {
		case <-m.stopCh:
			return
		case <-done:
			return
		default:
		}
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			m.parseProbeLine(strings.TrimRight(line, "\r\n"))
		}
		if err != nil {
			time.Sleep(200 * time.Millisecond) // wait for more output
		}
	}
}

func (m *Manager) stopXray() {
	m.mu.Lock()
	cmd := m.cmd
	done := m.cmdDone
	m.cmd = nil
	m.cmdDone = nil
	m.ready = false
	if m.logDone != nil {
		close(m.logDone)
		m.logDone = nil
	}
	m.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	if done == nil {
		done = make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
	m.logger.Info("[xray] xray process stopped")
}

func (m *Manager) waitPort() {
	addr := fmt.Sprintf("127.0.0.1:%d", m.cfg.SocksPort)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err == nil {
			conn.Close()
			m.mu.Lock()
			m.ready = true
			m.mu.Unlock()
			m.logger.Infof("[xray] SOCKS proxy ready at %s", addr)
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	m.logger.Warnf("[xray] SOCKS proxy %s did not become ready within 5s", addr)
}

// scanLog parses xray's stdout/stderr for observatory probe results.
// parseProbeLine parses one xray log line for observatory probe results.
func (m *Manager) parseProbeLine(line string) {
	if mm := aliveRe.FindStringSubmatch(line); mm != nil {
		sec, err := strconv.ParseFloat(mm[2], 64)
		if err != nil {
			return
		}
		ms := int64(sec * 1000)
		m.mu.Lock()
		m.latency[mm[1]] = ms
		m.mu.Unlock()
		return
	}
	if mm := deadRe.FindStringSubmatch(line); mm != nil {
		m.mu.Lock()
		delete(m.latency, mm[1])
		deadTag, current := mm[1], m.currentTag
		m.mu.Unlock()
		// pinned mode: when the pinned node dies, re-select immediately
		if deadTag == current && current != "" {
			m.triggerReselect()
		}
	}
}

// testConfig validates the generated config with `xray run -test` before
// applying it, so an unsupported node never breaks the running proxy.
func (m *Manager) testConfig() error {
	cmd := exec.Command(m.cfg.XrayBin, "run", "-test", "-c", m.cfg.XrayConfig)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// queryBalancerState asks the running xray (RoutingService) for both our
// manual override target and the observatory-selected principleTarget.
func (m *Manager) queryBalancerState() (override, principle string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, m.cfg.XrayBin, "api", "bi", "-json",
		fmt.Sprintf("--server=127.0.0.1:%d", m.cfg.ApiPort), "balancer")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", err
	}
	var res struct {
		Balancer *struct {
			Override        *struct{ Target string } `json:"override"`
			PrincipleTarget *struct{ Tag []string }  `json:"principleTarget"`
		} `json:"balancer"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return "", "", err
	}
	if res.Balancer == nil {
		return "", "", fmt.Errorf("unexpected balancer response")
	}
	if res.Balancer.Override != nil {
		override = res.Balancer.Override.Target
	}
	if res.Balancer.PrincipleTarget != nil && len(res.Balancer.PrincipleTarget.Tag) > 0 {
		principle = res.Balancer.PrincipleTarget.Tag[0]
	}
	return override, principle, nil
}

// queryBalancer asks the running xray (RoutingService) which outbound the
// balancer currently selects (override if pinned, else principleTarget).
func (m *Manager) queryBalancer() (string, error) {
	override, principle, err := m.queryBalancerState()
	if err != nil {
		return "", err
	}
	if override != "" {
		return override, nil
	}
	if principle != "" {
		return principle, nil
	}
	return "", fmt.Errorf("balancer has no selection")
}

// ---------- subscription fetching ----------

// dialWithDNSFallback tries the standard dialer first and falls back to public
// DNS (lookupHost) if system DNS fails (e.g. systemd-resolved not ready at boot
// or flaky router DNS).
func dialWithDNSFallback(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := d.DialContext(ctx, network, addr)
	if err == nil {
		return conn, nil
	}
	host, port, splitErr := net.SplitHostPort(addr)
	if splitErr != nil || net.ParseIP(host) != nil {
		return nil, err
	}
	ip, dnsErr := lookupHost(ctx, host)
	if dnsErr != nil {
		return nil, err
	}
	return d.DialContext(ctx, network, net.JoinHostPort(ip, port))
}

func (m *Manager) fetchSubscription(rawURL string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", static.USER_AGENT)
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			DialContext:         dialWithDNSFallback,
			TLSHandshakeTimeout: 10 * time.Second,
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// ---------- binary install ----------

func (m *Manager) ensureBinary() error {
	bin := m.cfg.XrayBin
	if fi, err := os.Stat(bin); err == nil && !fi.IsDir() && fi.Size() > 0 {
		return nil
	}
	if !m.cfg.AutoInstall {
		return fmt.Errorf("xray binary %s not found, run scripts/setup_xray.sh or set proxy.auto-install: true", bin)
	}
	m.logger.Infof("[xray] downloading xray binary to %s ...", bin)
	if err := m.installXray(); err != nil {
		return fmt.Errorf("failed to download xray: %w", err)
	}
	return nil
}

func (m *Manager) installXray() error {
	version := strings.TrimSpace(m.cfg.XrayVersion)
	if version == "" {
		version = defaultXrayVersion
	}
	assetURL := fmt.Sprintf(xrayReleaseURL, version, xrayArchSuffix())
	bs, err := m.download(assetURL, 5*time.Minute)
	if err != nil {
		// fall back to the latest release
		latest, lerr := m.latestXrayVersion()
		if lerr != nil {
			return fmt.Errorf("download %s failed: %v", assetURL, err)
		}
		m.logger.Infof("[xray] %s unavailable, retrying with latest release %s", version, latest)
		version = latest
		assetURL = fmt.Sprintf(xrayReleaseURL, version, xrayArchSuffix())
		bs, err = m.download(assetURL, 5*time.Minute)
		if err != nil {
			return fmt.Errorf("download %s failed: %v", assetURL, err)
		}
	}
	return m.extractXray(bs, version)
}

func (m *Manager) latestXrayVersion() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, xrayLatestAPI, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", static.USER_AGENT)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return "", err
	}
	if rel.TagName == "" {
		return "", fmt.Errorf("empty tag_name")
	}
	return rel.TagName, nil
}

func (m *Manager) download(rawURL string, timeout time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", static.USER_AGENT)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func (m *Manager) extractXray(bs []byte, version string) error {
	zr, err := zip.NewReader(bytes.NewReader(bs), int64(len(bs)))
	if err != nil {
		return fmt.Errorf("invalid zip: %v", err)
	}
	dir := filepath.Dir(m.cfg.XrayBin)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	found := false
	for _, f := range zr.File {
		if f.Name != "xray" && f.Name != "geoip.dat" && f.Name != "geosite.dat" {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dir, f.Name)
		dst, err := os.OpenFile(dstPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(dst, rc)
		rc.Close()
		dst.Close()
		if err != nil {
			return err
		}
		if f.Name == "xray" {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("xray binary not found in archive")
	}
	m.logger.Infof("[xray] xray %s installed at %s", version, m.cfg.XrayBin)
	return nil
}

func xrayArchSuffix() string {
	switch runtime.GOARCH {
	case "amd64":
		return "64"
	case "386":
		return "32"
	case "arm64":
		return "arm64-v8a"
	case "arm":
		return "arm32-v7a"
	default:
		return runtime.GOARCH
	}
}

// ---------- misc ----------

func hashOf(bs []byte) string {
	h := sha256.Sum256(bs)
	return hex.EncodeToString(h[:])
}

// IsReady reports whether the local SOCKS proxy is currently usable.
func (m *Manager) IsReady() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.ready
}

func (m *Manager) SocksAddr() string {
	return fmt.Sprintf("127.0.0.1:%d", m.cfg.SocksPort)
}

// ProxyURL returns the socks5 proxy URL used by the API's http transport.
func (m *Manager) ProxyURL() *url.URL {
	return &url.URL{Scheme: "socks5", Host: m.SocksAddr()}
}

// ShouldProxy reports whether requests to the given host should be routed
// through the xray proxy. Empty hosts list means the default manhuagui /
// hamreus domains.
func (m *Manager) ShouldProxy(host string) bool {
	if !m.cfg.Enabled {
		return false
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	hosts := m.cfg.Hosts
	if len(hosts) == 0 {
		hosts = []string{".manhuagui.com", ".hamreus.com", ".mhgui.com"}
	}
	for _, h := range hosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if h == "" {
			continue
		}
		if strings.HasPrefix(h, ".") {
			if host == strings.TrimPrefix(h, ".") || strings.HasSuffix(host, h) {
				return true
			}
		} else if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	if m.IsImageCDNHost(host) {
		return true
	}
	return false
}

// Status returns a snapshot of the current proxy state.
func (m *Manager) Status() *Status {
	probeURL := m.effectiveProbeURL()
	m.mu.RLock()
	defer m.mu.RUnlock()
	cands := make([]string, len(m.candidates))
	copy(cands, m.candidates)
	var cdnCopy *ImageCDN
	if m.cdn != nil {
		c := *m.cdn
		c.Hosts = append([]ImageHost(nil), m.cdn.Hosts...)
		cdnCopy = &c
	}
	st := &Status{
		Enabled:         m.cfg.Enabled,
		Ready:           m.ready,
		NodeCount:       m.nodeCount,
		CurrentTag:      m.currentTag,
		Candidates:      cands,
		Benched:         m.benchedSnapshotLocked(),
		ImageCDN:        cdnCopy,
		LastUpdated:     m.lastUpdate,
		RefreshInterval: m.cfg.RefreshInterval,
		ProbeInterval:   m.cfg.ProbeInterval,
		ProbeURL:        probeURL,
		Subscriptions:   m.cfg.Subscriptions,
	}
	if m.currentTag != "" {
		st.CurrentNode = m.nodeNames[m.currentTag]
		st.CurrentLatency = m.latency[m.currentTag]
	}
	return st
}
