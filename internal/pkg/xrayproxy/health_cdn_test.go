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

	m.benchNode("node-1", "blocked again")
	snap = m.benchedSnapshotLocked()
	d2 := time.Until(snap[0].Until)
	if d2 < 115*time.Second || d2 > 125*time.Second {
		t.Fatalf("expected ~120s backoff, got %s", d2)
	}

	m.benchNode("node-1", "blocked third time")
	snap = m.benchedSnapshotLocked()
	d3 := time.Until(snap[0].Until)
	if d3 < 175*time.Second || d3 > 185*time.Second {
		t.Fatalf("expected capped ~180s backoff, got %s", d3)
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
