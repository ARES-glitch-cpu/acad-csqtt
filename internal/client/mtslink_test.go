package client

import (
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
 
func TestMTSProfileValidationAndTUNSafety(t *testing.T) {
	p := DefaultProfile()
	p.MTSProfile = testMTSURI
	if err := p.ValidateMTS(); err != nil {
		t.Fatal(err)
	}
	p.Tun = "1"
	if err := p.ValidateMTS(); err == nil {
		t.Fatal("MTS Link TUN must remain unavailable until ICE endpoint bypass is implemented")
	}
	p.Tun = "0"
	p.FPS = "121"
	if err := p.ValidateMTS(); err == nil {
		t.Fatal("FPS outside range accepted")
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
