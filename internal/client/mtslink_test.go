package client

import (
	"runtime"
	"strings"
	"testing"
)

const testMTSURI = "olcrtc://mtslink?vp8channel@https://my.mts-link.ru/j/123/456#0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestParseMTSLinkProfile(t *testing.T) {
	profile, err := ParseMTSLinkProfile(testMTSURI)
	if err != nil {
		t.Fatal(err)
	}
	if profile.Transport != "vp8channel" || profile.Room != "https://my.mts-link.ru/j/123/456" {
		t.Fatalf("unexpected profile: %#v", profile)
	}
	if profile.Key != "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatal("key parsing failed")
	}
}

func TestParseMTSLinkProfileWithPayloadAndMIMO(t *testing.T) {
	raw := "olcrtc://mtslink?vp8channel<eyJ4IjoxfQ>@https://my.mts-link.ru/j/123/456#0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef$MIMO"
	profile, err := ParseMTSLinkProfile(raw)
	if err != nil {
		t.Fatal(err)
	}
	if profile.Transport != "vp8channel" || profile.Room != "https://my.mts-link.ru/j/123/456" {
		t.Fatalf("unexpected parsed payload profile: %#v", profile)
	}
}

func TestParseMTSLinkProfileRejectsInvalidInputsWithoutEchoingSecret(t *testing.T) {
	for _, raw := range []string{
		"csqtt://not-a-mts-profile",
		"olcrtc://other?vp8channel@https://example.test/room#0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"olcrtc://mtslink?seichannel@https://example.test/room#0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"olcrtc://mtslink?vp8channel@http://example.test/room#0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		"olcrtc://mtslink?vp8channel@https://example.test/room#not-a-key",
	} {
		if _, err := ParseMTSLinkProfile(raw); err == nil {
			t.Fatalf("invalid profile accepted: %s", raw)
		}
	}
	secret := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	_, err := ParseMTSLinkProfile("olcrtc://mtslink?vp8channel@https://example.test/room#" + secret[:6])
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("invalid-profile error must not echo the key")
	}
}

func TestMTSLinkWithICEPreservesRoomAndOtherQuery(t *testing.T) {
	profile := MTSLinkProfile{Room: "https://my.mts-link.ru/j/123/456?foo=bar", Key: "secret", Transport: "vp8channel"}
	got, err := profile.WithICE("tcp")
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://my.mts-link.ru/j/123/456?foo=bar&ice=tcp" {
		t.Fatalf("unexpected room URL: %s", got)
	}
	if _, err := profile.WithICE("automatic"); err == nil {
		t.Fatal("unknown ICE mode must be rejected")
	}
}

func TestMTSLinkCommandKeepsSecretsOutOfArgumentsAndUsesPrivateEnvironment(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://stale-proxy:3128")
	t.Setenv("OLCRTC_KEY", "stale-key")
	p := DefaultProfile()
	p.MTSProfile = testMTSURI
	p.ICEMode = "both"
	p.DNS = "1.1.1.1,8.8.8.8"
	args, env, err := MTSLinkCommand(t.TempDir(), p, 10888)
	if err != nil {
		t.Fatal(err)
	}
	joinedArgs := strings.Join(args, " ")
	if strings.Contains(joinedArgs, "0123456789abcdef") || strings.Contains(joinedArgs, "my.mts-link.ru") {
		t.Fatal("room or key leaked to process arguments")
	}
	joinedEnv := strings.Join(env, "\n")
	if !strings.Contains(joinedEnv, "OLCRTC_KEY=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef") {
		t.Fatal("missing private key environment")
	}
	if !strings.Contains(joinedEnv, "OLCRTC_ROOM=https://my.mts-link.ru/j/123/456?foo=bar") && !strings.Contains(joinedEnv, "OLCRTC_ROOM=https://my.mts-link.ru/j/123/456?ice=both") {
		t.Fatal("missing ICE-adjusted room URL")
	}
	if strings.Contains(joinedEnv, "HTTP_PROXY=http://stale-proxy:3128") || strings.Contains(joinedEnv, "OLCRTC_KEY=stale-key") {
		t.Fatal("stale proxy or olcRTC environment leaked into child")
	}
}

func TestMTSLinkCommandAddsAuthenticatedHTTPProxy(t *testing.T) {
	p := DefaultProfile()
	p.MTSProfile = testMTSURI
	p.InternetMode = "proxy"
	p.ProxyScheme = "http"
	p.Proxy = "192.0.2.10:8080"
	p.ProxyUser = "test user"
	p.ProxyPassword = "p@ss:word"
	_, env, err := MTSLinkCommand(t.TempDir(), p, 10888)
	if err != nil { t.Fatal(err) }
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "OLCRTC_PROXY_USER=test user") || !strings.Contains(joined, "OLCRTC_PROXY_PASSWORD=p@ss:word") {
		t.Fatal("proxy credentials were not passed to the child for log redaction")
	}
	if !strings.Contains(joined, "HTTP_PROXY=http://test%20user:p%40ss%3Aword@192.0.2.10:8080") ||
		!strings.Contains(joined, "HTTPS_PROXY=http://test%20user:p%40ss%3Aword@192.0.2.10:8080") {
		t.Fatalf("authenticated HTTP proxy was not encoded in child environment: %s", joined)
	}
}
 
func TestMTSProfileValidationAndTUNRequirements(t *testing.T) {
	p := DefaultProfile()
	p.MTSProfile = testMTSURI
	if err := p.ValidateMTS(); err != nil {
		t.Fatal(err)
	}
	p.Tun = "1"
	if err := p.ValidateMTS(); err == nil {
		t.Fatal("TUN without a corporate HTTP proxy and TCP ICE must be rejected")
	}
	p.InternetMode = "proxy"
	p.Proxy = "192.0.2.10:3128"
	p.ProxyScheme = "http"
	p.ICEMode = "tcp"
	p.UDPRelay = "1"
	if runtime.GOOS == "windows" {
		if err := p.ValidateMTS(); err != nil {
			t.Fatalf("Windows MTS TUN profile should validate: %v", err)
		}
	} else if err := p.ValidateMTS(); err == nil {
		t.Fatal("MTS TUN must be rejected outside Windows")
	}
	p.Tun = "0"
	p.FPS = "121"
	if err := p.ValidateMTS(); err == nil {
		t.Fatal("FPS outside range accepted")
	}
}

func TestMTSVP8ChannelCountValidation(t *testing.T) {
	p := DefaultProfile()
	p.MTSProfile = testMTSURI
	for _, count := range []string{"1", "2", "3", "4"} {
		p.VP8Channels = count
		if err := p.ValidateMTS(); err != nil {
			t.Fatalf("channel count %s rejected: %v", count, err)
		}
	}
	for _, count := range []string{"0", "5", "-1", "many"} {
		p.VP8Channels = count
		if err := p.ValidateMTS(); err == nil {
			t.Fatalf("invalid channel count %q accepted", count)
		}
	}
}

func TestMTSLinkCommandWithMultiplePorts(t *testing.T) {
	p := DefaultProfile()
	p.MTSProfile = testMTSURI
	p.VP8Channels = "2"
	_, env, err := MTSLinkCommandWithPorts(t.TempDir(), p, []int{10888, 10889})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	if !strings.Contains(joined, "OLCRTC_CHANNELS=2") || !strings.Contains(joined, "OLCRTC_SOCKS_PORTS=10888,10889") {
		t.Fatalf("multi-channel endpoint configuration missing: %s", joined)
	}
	if _, _, err := MTSLinkCommandWithPorts(t.TempDir(), p, []int{10888}); err == nil {
		t.Fatal("one local SOCKS port must not be accepted for two channels")
	}
}

func TestMTSMaximumStreamsValidation(t *testing.T) {
	p := DefaultProfile()
	p.MTSProfile = testMTSURI
	p.MaxStreams = "2048"
	if err := p.ValidateMTS(); err != nil {
		t.Fatal(err)
	}
	p.MaxStreams = "2049"
	if err := p.ValidateMTS(); err == nil {
		t.Fatal("stream limit outside range accepted")
	}
}

func TestMTSHelperStatsUpdateMainWindowState(t *testing.T) {
	m := NewManager(t.TempDir(), "1.4.1")
	m.session = 42
	m.consume(42, "helper", "MTS_STATS active=7 upload=1048576 download=2097152")
	state := m.Snapshot()
	if state.Active != 7 || state.Upload != 1048576 || state.Download != 2097152 {
		t.Fatalf("unexpected MTS stats snapshot: active=%d upload=%d download=%d", state.Active, state.Upload, state.Download)
	}
}

func TestCorporateHTTPProxyRequiresTCPICE(t *testing.T) {
	p := DefaultProfile()
	p.MTSProfile = testMTSURI
	p.InternetMode = "proxy"
	p.ProxyScheme = "http"
	p.Proxy = "192.0.2.10:8080"

	for _, mode := range []string{"udp", "both"} {
		p.ICEMode = mode
		if err := p.ValidateMTS(); err == nil {
			t.Fatalf("ICE mode %q must be rejected with a corporate HTTP proxy", mode)
		}
		if _, _, err := MTSLinkCommand(t.TempDir(), p, 10888); err == nil {
			t.Fatalf("MTSLinkCommand must reject ICE mode %q with a corporate HTTP proxy", mode)
		}
	}

	p.ICEMode = "tcp"
	if err := p.ValidateMTS(); err != nil {
		t.Fatalf("TCP ICE must be accepted with a corporate HTTP proxy: %v", err)
	}
	if _, _, err := MTSLinkCommand(t.TempDir(), p, 10888); err != nil {
		t.Fatalf("MTSLinkCommand should accept TCP ICE with a corporate HTTP proxy: %v", err)
	}
}


func TestMTSNetworkProfileCapsRuntimeBurstWithoutChangingSavedValues(t *testing.T) {
	tests := []struct {
		name       string
		profile    string
		fps        int
		batch      int
		wantFPS    int
		wantBatch  int
	}{
		{name: "stable profile caps bursts", profile: "stable", fps: 60, batch: 256, wantFPS: 24, wantBatch: 32},
		{name: "balanced profile keeps moderate defaults", profile: "balanced", fps: 60, batch: 128, wantFPS: 30, wantBatch: 64},
		{name: "performance profile keeps requested settings", profile: "performance", fps: 60, batch: 128, wantFPS: 60, wantBatch: 128},
		{name: "stable never raises user-selected values", profile: "stable", fps: 15, batch: 16, wantFPS: 15, wantBatch: 16},
		{name: "unknown profile safely falls back to stable", profile: "unknown", fps: 60, batch: 128, wantFPS: 24, wantBatch: 32},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fps, batch := effectiveMTSVP8Options(normalizedNetworkProfile(tt.profile), tt.fps, tt.batch)
			if fps != tt.wantFPS || batch != tt.wantBatch {
				t.Fatalf("effective options = FPS %d Batch %d, want FPS %d Batch %d",
					fps, batch, tt.wantFPS, tt.wantBatch)
			}
		})
	}
}

func TestMTSLinkCommandExportsEffectiveNetworkProfileAndPacing(t *testing.T) {
	p := DefaultProfile()
	p.MTSProfile = testMTSURI
	p.FPS = "60"
	p.BatchSize = "256"
	p.VP8Channels = "2"
	p.NetworkProfile = "stable"
	_, env, err := MTSLinkCommandWithPorts(t.TempDir(), p, []int{10888, 10889})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"OLCRTC_FPS=24",
		"OLCRTC_BATCH_SIZE=32",
		"OLCRTC_CHANNELS=2",
		"OLCRTC_NETWORK_PROFILE=stable",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("runtime environment is missing %q: %s", want, joined)
		}
	}
	// The draft remains the user's chosen value; the clamp is runtime-only.
	if p.FPS != "60" || p.BatchSize != "256" {
		t.Fatalf("runtime clamp mutated the saved profile: FPS=%s Batch=%s", p.FPS, p.BatchSize)
	}
}


func TestMTSHelperStatsParseAdaptiveStreamTelemetry(t *testing.T) {
	m := NewManager(t.TempDir(), "1.4.1")
	m.session = 43
	m.consume(43, "helper", "MTS_STATS active=3 upload=1048576 download=2097152 upload_kbps=256.5 download_kbps=2048.0 streams_active=6 streams_limit=8 streams_ceiling=12 streams_waiting=2")
	state := m.Snapshot()
	if state.Active != 3 || state.Upload != 1048576 || state.Download != 2097152 {
		t.Fatalf("unexpected byte counters: active=%d upload=%d download=%d", state.Active, state.Upload, state.Download)
	}
	if state.UploadKbps != 256.5 || state.DownloadKbps != 2048.0 ||
		state.StreamsActive != 6 || state.StreamsLimit != 8 || state.StreamsCeiling != 12 || state.StreamsWaiting != 2 {
		t.Fatalf("unexpected adaptive telemetry: upload=%.1f download=%.1f active=%d limit=%d ceiling=%d waiting=%d",
			state.UploadKbps, state.DownloadKbps, state.StreamsActive, state.StreamsLimit, state.StreamsCeiling, state.StreamsWaiting)
	}
}

func TestMTSNetworkProfileNormalization(t *testing.T) {
	for input, want := range map[string]string{
		"stable": "stable", "balanced": "balanced", "performance": "performance",
		"": "stable", "typo": "stable",
	} {
		if got := normalizedMTSNetworkProfile(input); got != want {
			t.Fatalf("normalized profile %q = %q, want %q", input, got, want)
		}
	}
}


func TestMTSAutoICESelectsCarrierSafeMode(t *testing.T) {
	p := DefaultProfile()
	p.MTSProfile = testMTSURI
	p.ICEMode = "auto"
	p.InternetMode = "direct"
	if got := effectiveMTSICEMode(p); got != "both" {
		t.Fatalf("direct AUTO ICE = %q, want both", got)
	}
	_, env, err := MTSLinkCommand(t.TempDir(), p, 10888)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(env, "\n"), "OLCRTC_ROOM=https://my.mts-link.ru/j/123/456?ice=both") {
		t.Fatal("direct AUTO must advertise UDP and TCP candidates")
	}

	p.InternetMode = "proxy"
	p.ProxyScheme = "http"
	p.Proxy = "192.0.2.10:8080"
	if got := effectiveMTSICEMode(p); got != "tcp" {
		t.Fatalf("proxy AUTO ICE = %q, want tcp", got)
	}
	_, env, err = MTSLinkCommand(t.TempDir(), p, 10888)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(env, "\n"), "OLCRTC_ROOM=https://my.mts-link.ru/j/123/456?ice=tcp") {
		t.Fatal("corporate-proxy AUTO must use TCP ICE through CONNECT")
	}
}
