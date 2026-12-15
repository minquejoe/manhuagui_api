package xrayproxy

import (
	"testing"
	"time"

	"github.com/Aoi-hosizora/manhuagui-api/internal/pkg/config"
	"github.com/sirupsen/logrus"
)

func TestBenchBackoffAndSnapshot(t *testing.T) {
	cfg := &config.ProxyConfig{
		BenchBase: 60,
		BenchMax:  180,
	}
	m := NewManager(cfg, logrus.New())
	m.nodeNames["node-1"] = "JP-01"

	m.benchNode("node-1", "blocked: HTTP 403")
	snap := m.benchedSnapshotLocked()
	if len(snap) != 1 || snap[0].Tag != "node-1" || snap[0].Count != 1 {
		t.Fatalf("unexpected first bench snapshot: %+v", snap)
	}
	d1 := time.Until(snap[0].Until)
	if d1 < 55*time.Second || d1 > 65*time.Second {
		t.Fatalf("expected ~60s backoff, got %s", d1)
	}

	// Re-benching an already-benched node must not inflate benchCount.
	m.benchNode("node-1", "duplicate check while benched")
	snap = m.benchedSnapshotLocked()
	if len(snap) != 1 || snap[0].Count != 1 {
		t.Fatalf("expected benchCount to stay 1 while already benched, got %+v", snap)
	}

	// Simulate bench expiry, then fail again -> backoff doubles to 120s.
	m.health["node-1"].benchUntil = time.Now().Add(-time.Second)
	m.benchNode("node-1", "blocked again")
	snap = m.benchedSnapshotLocked()
	d2 := time.Until(snap[0].Until)
	if d2 < 115*time.Second || d2 > 125*time.Second {
		t.Fatalf("expected ~120s backoff, got %s", d2)
	}

	// Expire and fail a third time -> capped at 180s.
	m.health["node-1"].benchUntil = time.Now().Add(-time.Second)
	m.benchNode("node-1", "blocked third time")
	snap = m.benchedSnapshotLocked()
	d3 := time.Until(snap[0].Until)
	if d3 < 175*time.Second || d3 > 185*time.Second {
		t.Fatalf("expected capped ~180s backoff, got %s", d3)
	}
}

func TestRetryBackoff(t *testing.T) {
	cases := []struct {
		fails int
		want  time.Duration
	}{
		{0, 15 * time.Second},
		{1, 15 * time.Second},
		{2, 30 * time.Second},
		{3, 60 * time.Second},
		{4, 2 * time.Minute},
		{5, 4 * time.Minute},
		{6, 5 * time.Minute},
		{20, 5 * time.Minute},
	}
	for _, tc := range cases {
		if got := retryBackoff(tc.fails); got != tc.want {
			t.Fatalf("retryBackoff(%d) = %s, want %s", tc.fails, got, tc.want)
		}
	}
}

func TestSelectImageHostHysteresis(t *testing.T) {
	hosts := []ImageHost{
		{Host: "i.hamreus.com", Weight: 0.1, Reachable: true, Latency: 900},
		{Host: "us.hamreus.com", Weight: 1, Reachable: true, Latency: 1186},
		{Host: "us2.hamreus.com", Weight: 1, Reachable: true, Latency: 1375},
		{Host: "eu.hamreus.com", Weight: 4, Reachable: true, Latency: 1900},
	}
	// Initial pick prefers the weight >= maxW/4 tier (eu, us, us2), fastest is us.
	if got := selectImageHost(hosts, ""); got != "us.hamreus.com" {
		t.Fatalf("initial pick = %q, want us.hamreus.com", got)
	}
	// Small latency jitter (1375ms vs 1186ms) keeps currentBest (us2) to avoid xray restart.
	if got := selectImageHost(hosts, "us2.hamreus.com"); got != "us2.hamreus.com" {
		t.Fatalf("expected hysteresis to keep us2.hamreus.com, got %q", got)
	}
	// Drastically slower (>2x and >=1000ms slower) switches to fastest.
	slowHosts := []ImageHost{
		{Host: "us.hamreus.com", Weight: 1, Reachable: true, Latency: 900},
		{Host: "us2.hamreus.com", Weight: 1, Reachable: true, Latency: 2500},
		{Host: "eu.hamreus.com", Weight: 4, Reachable: true, Latency: 1800},
	}
	if got := selectImageHost(slowHosts, "us2.hamreus.com"); got != "us.hamreus.com" {
		t.Fatalf("expected switch when currentBest is >2x and >1s slower, got %q", got)
	}
	// Unreachable currentBest switches immediately.
	deadHosts := []ImageHost{
		{Host: "us.hamreus.com", Weight: 1, Reachable: true, Latency: 1200},
		{Host: "us2.hamreus.com", Weight: 1, Reachable: false, Latency: 0},
		{Host: "eu.hamreus.com", Weight: 4, Reachable: true, Latency: 1800},
	}
	if got := selectImageHost(deadHosts, "us2.hamreus.com"); got != "us.hamreus.com" {
		t.Fatalf("expected switch when currentBest is unreachable, got %q", got)
	}
}

func TestCDNRegexParsing(t *testing.T) {
	core := `getPath:function(n,t){return location.protocol+"//"+n+".newcdn.example.com"+t}`
	mm := reGetPathHost.FindStringSubmatch(core)
	if mm == nil || mm[1] != "newcdn.example.com" {
		t.Fatalf("expected newcdn.example.com, got %v", mm)
	}

	cfgJs := `t=[{name:"自动",hosts:[{h:"i",w:.1},{h:"eu",w:4},{h:"us",w:1}]},{name:"电信",hosts:[{h:"eu",w:1}]}]`
	line := reAutoLine.FindStringSubmatch(cfgJs)
	if line == nil {
		t.Fatal("expected auto line match")
	}
	hws := reHostWeight.FindAllStringSubmatch(line[1], -1)
	if len(hws) != 3 || hws[0][1] != "i" || hws[1][1] != "eu" || hws[2][1] != "us" {
		t.Fatalf("unexpected hosts: %+v", hws)
	}

	m := NewManager(&config.ProxyConfig{Enabled: true, ImageCDN: "auto"}, logrus.New())
	m.cdn = &ImageCDN{Domain: "newcdn.example.com", Best: "eu.newcdn.example.com"}
	if got := m.ImageBaseURL(); got != "https://eu.newcdn.example.com" {
		t.Fatalf("ImageBaseURL = %q", got)
	}
	if !m.IsImageCDNHost("eu.newcdn.example.com") || m.IsImageCDNHost("evil.com") {
		t.Fatal("IsImageCDNHost mismatch")
	}
	if !m.ShouldProxy("eu.newcdn.example.com") {
		t.Fatal("ShouldProxy should include discovered CDN domain")
	}
	if got := m.effectiveProbeURL(); got != "https://eu.newcdn.example.com/" {
		t.Fatalf("effectiveProbeURL = %q", got)
	}
}
