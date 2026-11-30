package client

import "testing"

func TestShouldPauseForWiFiModes(t *testing.T) {
	base := Profile{WifiAutoPause: true, WifiNetworkListSsids: "Home Wi-Fi\nOffice Wi-Fi"}
	tests := []struct {
		name string
		mode string
		ssid string
		want bool
	}{
		{"all pauses on any connected network", "all", "Guest", true},
		{"all ignores missing ssid", "all", "", false},
		{"blacklist pauses selected", "blacklist", "Home Wi-Fi", true},
		{"blacklist allows unlisted", "blacklist", "Guest", false},
		{"whitelist allows selected", "whitelist", "Office Wi-Fi", false},
		{"whitelist pauses unlisted", "whitelist", "Guest", true},
		{"unknown policy is safe", "invalid", "Guest", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			profile := base
			profile.WifiNetworkListMode = test.mode
			if got := ShouldPauseForWiFi(profile, test.ssid); got != test.want {
				t.Fatalf("ShouldPauseForWiFi(%q, %q) = %v, want %v", test.mode, test.ssid, got, test.want)
			}
		})
	}
}

func TestShouldPauseForWiFiCanBeDisabled(t *testing.T) {
	profile := Profile{WifiAutoPause: false, WifiNetworkListMode: "all"}
	if ShouldPauseForWiFi(profile, "Home Wi-Fi") {
		t.Fatal("disabled Wi-Fi auto-pause must not pause the tunnel")
	}
}

func TestNormalizeWiFiSSID(t *testing.T) {
	if got := normalizeWiFiSSID("  \"Home Wi-Fi\"  "); got != "Home Wi-Fi" {
		t.Fatalf("unexpected normalized SSID: %q", got)
	}
	for _, value := range []string{"", "  ", "<unknown>", "unknown", "--"} {
		if got := normalizeWiFiSSID(value); got != "" {
			t.Fatalf("%q should be treated as no SSID, got %q", value, got)
		}
	}
}

func TestWiFiPolicyValidation(t *testing.T) {
	profile := DefaultProfile()
	profile.WifiAutoPause = true
	profile.WifiNetworkListMode = "invalid"
	if _, err := profile.Validate(); err == nil {
		t.Fatal("unknown Wi-Fi network policy must be rejected")
	}
	profile.WifiNetworkListMode = "all"
	profile.WifiNetworkListSsids = "This SSID name is deliberately far too long to be a valid 802.11 network name"
	if _, err := profile.Validate(); err == nil {
		t.Fatal("oversized Wi-Fi SSID must be rejected")
	}
}
