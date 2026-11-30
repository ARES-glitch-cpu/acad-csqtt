package client

import (
	"context"
	"errors"
	"strings"
	"time"
)

var ErrWiFiSSIDUnavailable = errors.New("не удалось определить SSID Wi-Fi сети")

func normalizeWiFiSSID(value string) string {
	value = strings.TrimSpace(value)
	value = strings.Trim(value, "\"")
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "<unknown>") || strings.EqualFold(value, "unknown") || value == "--" {
		return ""
	}
	return value
}

func wifiSSIDSet(value string) map[string]struct{} {
	result := make(map[string]struct{})
	for _, row := range strings.Split(value, "\n") {
		if ssid := normalizeWiFiSSID(row); ssid != "" {
			result[ssid] = struct{}{}
		}
	}
	return result
}

// ShouldPauseForWiFi evaluates the Android-compatible ALL/BLACKLIST/WHITELIST policy.
func ShouldPauseForWiFi(profile Profile, ssid string) bool {
	ssid = normalizeWiFiSSID(ssid)
	if !profile.WifiAutoPause || ssid == "" {
		return false
	}
	selected := wifiSSIDSet(profile.WifiNetworkListSsids)
	_, listed := selected[ssid]
	mode := profile.WifiNetworkListMode
	if mode == "" || mode == "all" {
		return true
	}
	switch mode {
	case "blacklist":
		return listed
	case "whitelist":
		return !listed
	default:
		return false
	}
}

// CurrentWiFiSSID returns the connected wireless network name or an empty string when Wi-Fi is not connected.
func CurrentWiFiSSID() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return currentWiFiSSID(ctx)
}

func (m *Manager) SetWiFiPreferences(p Profile) {
	m.mu.Lock()
	m.profile.WifiAutoPause = p.WifiAutoPause
	m.profile.WifiNetworkListMode = p.WifiNetworkListMode
	m.profile.WifiNetworkListSsids = p.WifiNetworkListSsids
	m.mu.Unlock()
}

func (m *Manager) watchWiFi() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.mu.Lock()
			profile := m.profile
			desired := m.desiredRunning
			paused := m.pausedForWiFi
			active := m.core != nil || m.helper != nil
			stopping := m.stopDone != nil
			m.mu.Unlock()
			if !desired || (!profile.WifiAutoPause && !paused) {
				continue
			}
			ctx, cancel := context.WithTimeout(m.ctx, 3*time.Second)
			ssid, err := currentWiFiSSID(ctx)
			cancel()
			if err != nil {
				continue
			}
			shouldPause := ShouldPauseForWiFi(profile, ssid)
			if shouldPause && !paused && active {
				m.pauseForWiFi(ssid)
			} else if !shouldPause && paused && !stopping {
				m.resumeFromWiFi()
			}
		}
	}
}

func (m *Manager) pauseForWiFi(ssid string) {
	m.mu.Lock()
	if !m.desiredRunning || m.pausedForWiFi || (m.core == nil && m.helper == nil) {
		m.mu.Unlock()
		return
	}
	m.pausedForWiFi = true
	m.wifiPauseSSID = normalizeWiFiSSID(ssid)
	m.log("Автопауза туннеля в Wi-Fi сети: " + m.wifiPauseSSID)
	m.mu.Unlock()
	m.stopProcesses(true)
}

func (m *Manager) resumeFromWiFi() {
	m.mu.Lock()
	if !m.desiredRunning || !m.pausedForWiFi || m.stopDone != nil || m.core != nil || m.helper != nil {
		m.mu.Unlock()
		return
	}
	profile := m.profile
	m.pausedForWiFi = false
	m.wifiPauseSSID = ""
	m.mu.Unlock()

	if err := m.Start(profile); err != nil {
		m.mu.Lock()
		if m.desiredRunning && m.core == nil && m.helper == nil {
			m.pausedForWiFi = true
			m.set("paused", "Не удалось автоматически возобновить подключение: "+err.Error())
			m.log("Ошибка возобновления после Wi-Fi автопаузы: " + err.Error())
		}
		m.mu.Unlock()
	}
}
