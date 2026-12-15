package xrayproxy

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Aoi-hosizora/manhuagui-api/internal/pkg/static"
)

// Image CDN discovery.
//
// The image hosts are defined by the site's chapter page scripts:
//   - core_*.js:   getPath:function(n,t){return location.protocol+"//"+n+".hamreus.com"+t}
//   - config_*.js: [{name:"自动",hosts:[{h:"i",w:.1},{h:"eu",w:4},...]},{name:"电信",...}]
// Discovery walks homepage -> a manga page -> a chapter page, reads both
// scripts, probes every host of the "自动" (auto) line through the proxy and
// picks the best reachable one. The result is used for chapter image urls,
// the image proxy whitelist and the xray observatory probe target.

const (
	defaultImageDomain = "hamreus.com"
	defaultImageHost   = "i.hamreus.com"
	cdnRetryInterval   = 10 * time.Minute // min gap between forced re-discoveries
)

var (
	reComicLink   = regexp.MustCompile(`href="(?:https?://www\.manhuagui\.com)?/comic/(\d+)/"`)
	reScriptSrc   = regexp.MustCompile(`src="((?:https?:)?//[^"]+/scripts/(?:config|core)_[0-9A-Fa-f]+\.js)"`)
	reGetPathHost = regexp.MustCompile(`"//"\s*\+\s*\w+\s*\+\s*"\.([a-z0-9.-]+\.[a-z]{2,})"`)
	reAutoLine    = regexp.MustCompile(`name:"自动",hosts:\[(.*?)\]\}`)
	reAnyLine     = regexp.MustCompile(`hosts:\[(.*?)\]\}`)
	reHostWeight  = regexp.MustCompile(`\{h:"([a-z0-9-]+)",w:([0-9.]+)\}`)
)

// ImageHost is one image CDN host with the site's weight and our probe result.
type ImageHost struct {
	Host      string  `json:"host"`
	Weight    float64 `json:"weight"`
	Reachable bool    `json:"reachable"`
	Latency   int64   `json:"latency_ms,omitempty"`
}

// ImageCDN is the discovered image CDN state.
type ImageCDN struct {
	Domain    string      `json:"domain"`
	Best      string      `json:"best"`
	Hosts     []ImageHost `json:"hosts"`
	Source    string      `json:"source,omitempty"`
	UpdatedAt time.Time   `json:"updated_at"`
}

func (m *Manager) cdnAuto() bool {
	return !strings.EqualFold(strings.TrimSpace(m.cfg.ImageCDN), "off")
}

// ImageBaseURL returns the scheme+host used for chapter image urls, e.g.
// "https://eu.hamreus.com".
func (m *Manager) ImageBaseURL() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.cdnAuto() && m.cdn != nil && m.cdn.Best != "" {
		return "https://" + m.cdn.Best
	}
	return "https://" + defaultImageHost
}

// IsImageCDNHost reports whether host belongs to the discovered image CDN
// domain (used by the image proxy whitelist and proxy routing).
func (m *Manager) IsImageCDNHost(host string) bool {
	m.mu.RLock()
	domain := ""
	if m.cdn != nil {
		domain = m.cdn.Domain
	}
	m.mu.RUnlock()
	if domain == "" {
		return false
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// imageProbeURL is the discovered image host root used to check the CDN.
func (m *Manager) imageProbeURL() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if !m.cdnAuto() || m.cdn == nil || m.cdn.Best == "" {
		return ""
	}
	return "https://" + m.cdn.Best + "/"
}

// effectiveProbeURL is the xray observatory probe target: the discovered
// image host when discovery is enabled and succeeded, else probe-url.
func (m *Manager) effectiveProbeURL() string {
	if u := m.imageProbeURL(); u != "" {
		return u
	}
	return m.cfg.ProbeURL
}

// discoverImageCDN runs one discovery round. force bypasses the normal
// interval but is still rate limited by cdnRetryInterval.
func (m *Manager) discoverImageCDN(force bool) {
	if !m.cdnAuto() || !m.IsReady() {
		return
	}
	if !m.cdnMu.TryLock() {
		return // already running
	}
	defer m.cdnMu.Unlock()
	if force && time.Since(m.lastCDNTry) < cdnRetryInterval {
		return
	}
	m.lastCDNTry = time.Now()

	m.mu.RLock()
	oldBest := ""
	if m.cdn != nil {
		oldBest = m.cdn.Best
	}
	m.mu.RUnlock()

	// probes go through whatever node the balancer selects: wait for any
	// running selection round (which overrides the balancer) to finish
	m.selectMu.Lock()
	cdn, err := m.fetchImageCDN()
	if err == nil {
		m.probeImageHosts(cdn, oldBest)
	}
	m.selectMu.Unlock()
	if err != nil {
		m.logger.Warnf("[cdn] image CDN discovery failed: %v", err)
		return
	}
	if cdn.Best == "" {
		m.logger.Warnf("[cdn] no reachable image host among %d discovered hosts, keeping current setting", len(cdn.Hosts))
		return
	}

	oldProbe := m.effectiveProbeURL()
	m.mu.Lock()
	old := ""
	if m.cdn != nil {
		old = m.cdn.Best
	}
	m.cdn = cdn
	m.mu.Unlock()

	parts := make([]string, 0, len(cdn.Hosts))
	for _, h := range cdn.Hosts {
		if h.Reachable {
			parts = append(parts, fmt.Sprintf("%s(w%g) %dms", h.Host, h.Weight, h.Latency))
		} else {
			parts = append(parts, fmt.Sprintf("%s(w%g) x", h.Host, h.Weight))
		}
	}
	if old != "" && old != cdn.Best {
		m.logger.Warnf("[cdn] image CDN changed %s -> %s | %s", old, cdn.Best, strings.Join(parts, ", "))
	} else {
		m.logger.Infof("[cdn] image CDN %s | %s", cdn.Best, strings.Join(parts, ", "))
	}

	// the observatory probes the image host: rebuild xray config if changed
	if newProbe := m.effectiveProbeURL(); newProbe != oldProbe {
		m.logger.Infof("[cdn] observatory probe target %s -> %s, rebuilding xray config", oldProbe, newProbe)
		m.rebuild(false)
	}
}

// fetchImageCDN walks the site pages to find the image CDN definition.
func (m *Manager) fetchImageCDN() (*ImageCDN, error) {
	home, err := m.fetchText(static.HOMEPAGE_URL + "/")
	if err != nil {
		return nil, fmt.Errorf("homepage: %v", err)
	}
	mids := uniqueMatches(reComicLink, home, 1, 5)
	if len(mids) == 0 {
		return nil, fmt.Errorf("no manga link on homepage")
	}

	var configSrc, coreSrc string
	for _, mid := range mids {
		page, err := m.fetchText(fmt.Sprintf("%s/comic/%s/", static.HOMEPAGE_URL, mid))
		if err != nil {
			continue
		}
		chapters := uniqueMatches(regexp.MustCompile(`/comic/`+mid+`/(\d+)\.html`), page, 1, 1)
		if len(chapters) == 0 {
			continue
		}
		chapter, err := m.fetchText(fmt.Sprintf("%s/comic/%s/%s.html", static.HOMEPAGE_URL, mid, chapters[0]))
		if err != nil {
			continue
		}
		for _, mm := range reScriptSrc.FindAllStringSubmatch(chapter, -1) {
			src := mm[1]
			if strings.HasPrefix(src, "//") {
				src = "https:" + src
			}
			if strings.Contains(src, "/scripts/config_") {
				configSrc = src
			} else {
				coreSrc = src
			}
		}
		if configSrc != "" {
			break
		}
	}
	if configSrc == "" {
		return nil, fmt.Errorf("config script not found on chapter pages")
	}

	cdn := &ImageCDN{Domain: defaultImageDomain, Source: configSrc, UpdatedAt: time.Now()}
	if coreSrc != "" {
		if core, err := m.fetchText(coreSrc); err == nil {
			if mm := reGetPathHost.FindStringSubmatch(core); mm != nil {
				cdn.Domain = strings.ToLower(mm[1])
			}
		}
	}
	cfgJs, err := m.fetchText(configSrc)
	if err != nil {
		return nil, fmt.Errorf("config script: %v", err)
	}
	line := reAutoLine.FindStringSubmatch(cfgJs)
	if line == nil {
		line = reAnyLine.FindStringSubmatch(cfgJs)
	}
	if line == nil {
		return nil, fmt.Errorf("no image host list in %s", configSrc)
	}
	for _, hw := range reHostWeight.FindAllStringSubmatch(line[1], -1) {
		w, _ := strconv.ParseFloat(hw[2], 64)
		cdn.Hosts = append(cdn.Hosts, ImageHost{Host: hw[1] + "." + cdn.Domain, Weight: w})
	}
	if len(cdn.Hosts) == 0 {
		return nil, fmt.Errorf("empty image host list in %s", configSrc)
	}
	return cdn, nil
}

// probeImageHosts measures every host through the current node and picks the
// best via selectImageHost (with hysteresis to avoid restarting xray on tiny
// latency jitter).
func (m *Manager) probeImageHosts(cdn *ImageCDN, currentBest string) {
	for i := range cdn.Hosts {
		h := &cdn.Hosts[i]
		for attempt := 0; attempt < 2 && !h.Reachable; attempt++ {
			h.Latency, h.Reachable = m.timedGet("https://"+h.Host+"/", 10*time.Second, false)
		}
	}
	cdn.Best = selectImageHost(cdn.Hosts, currentBest)
}

// selectImageHost picks the best reachable image CDN host. If currentBest is
// still present, reachable, and in the preferred weight tier (weight >= maxW/4),
// it is kept unless the fastest host is both >2x faster and >=1000ms faster.
func selectImageHost(hosts []ImageHost, currentBest string) string {
	maxW := 0.0
	reach := make([]ImageHost, 0, len(hosts))
	for _, h := range hosts {
		if h.Weight > maxW {
			maxW = h.Weight
		}
		if h.Reachable {
			reach = append(reach, h)
		}
	}
	if len(reach) == 0 {
		return ""
	}
	sort.Slice(reach, func(i, j int) bool {
		pi, pj := reach[i].Weight >= maxW/4, reach[j].Weight >= maxW/4
		if pi != pj {
			return pi
		}
		return reach[i].Latency < reach[j].Latency
	})
	fastest := reach[0]
	if currentBest != "" && currentBest != fastest.Host {
		for _, h := range reach {
			if h.Host == currentBest {
				sameTier := (h.Weight >= maxW/4) == (fastest.Weight >= maxW/4)
				if sameTier && !(fastest.Latency*2 < h.Latency && h.Latency-fastest.Latency >= 1000) {
					return currentBest
				}
				break
			}
		}
	}
	return fastest.Host
}

// fetchText GETs a page through the local proxy with browser headers.
func (m *Manager) fetchText(rawURL string) (string, error) {
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(m.ProxyURL())},
		Timeout:   20 * time.Second,
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequest("GET", rawURL, nil)
		if err != nil {
			return "", err
		}
		setBrowserHeaders(req)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		bs, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
			continue
		}
		return string(bs), nil
	}
	return "", lastErr
}

func uniqueMatches(re *regexp.Regexp, s string, group, limit int) []string {
	out := make([]string, 0, limit)
	seen := map[string]bool{}
	for _, mm := range re.FindAllStringSubmatch(s, -1) {
		if v := mm[group]; !seen[v] {
			seen[v] = true
			out = append(out, v)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}
