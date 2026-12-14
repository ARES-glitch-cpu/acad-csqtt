package client

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

type MTSLinkProfile struct {
	Room      string
	Key       string
	Transport string
}

var mtsKeyPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

// ParseMTSLinkProfile accepts the olcRTC compact client URI. The optional
// transport payload and MIMO suffix are stripped; the secret is never returned
// in an error message.
func ParseMTSLinkProfile(raw string) (MTSLinkProfile, error) {
	value := strings.TrimSpace(raw)
	if !strings.HasPrefix(value, "olcrtc://") {
		return MTSLinkProfile{}, fmt.Errorf("Ожидается профиль olcrtc://mtslink?... ")
	}
	body := strings.TrimPrefix(value, "olcrtc://")
	if strings.SplitN(body, "?", 2)[0] != "mtslink" {
		return MTSLinkProfile{}, fmt.Errorf("Профиль должен использовать провайдер mtslink.")
	}
	parts := strings.SplitN(body, "?", 2)
	if len(parts) != 2 {
		return MTSLinkProfile{}, fmt.Errorf("В профиле не указан транспорт и адрес комнаты.")
	}
	transportAndRoom := parts[1]
	at := strings.IndexByte(transportAndRoom, '@')
	if at <= 0 {
		return MTSLinkProfile{}, fmt.Errorf("В профиле не указан адрес комнаты.")
	}
	transportSpec := transportAndRoom[:at]
	transport := strings.SplitN(transportSpec, "<", 2)[0]
	if transport != "vp8channel" {
		return MTSLinkProfile{}, fmt.Errorf("Для MTS Link сейчас поддерживается только VP8Channel.")
	}
	roomAndKey := transportAndRoom[at+1:]
	marker := strings.LastIndexByte(roomAndKey, '#')
	if marker <= 0 {
		return MTSLinkProfile{}, fmt.Errorf("В профиле отсутствует ключ olcRTC.")
	}
	room := strings.TrimSpace(roomAndKey[:marker])
	key := strings.SplitN(roomAndKey[marker+1:], "$", 2)[0]
	key = strings.TrimSpace(key)
	parsed, err := url.Parse(room)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" {
		return MTSLinkProfile{}, fmt.Errorf("Ссылка комнаты должна быть корректным HTTPS-адресом MTS Link.")
	}
	if !mtsKeyPattern.MatchString(key) {
		return MTSLinkProfile{}, fmt.Errorf("Ключ olcRTC должен содержать 64 шестнадцатеричных символа.")
	}
	return MTSLinkProfile{Room: room, Key: key, Transport: transport}, nil
}

// WithICE replaces any existing ice hint with the selected client transport
// mode. The MTS Link SFU supports UDP, passive TCP on 443, or both.
func (p MTSLinkProfile) WithICE(mode string) (string, error) {
	if mode != "tcp" && mode != "udp" && mode != "both" {
		return "", fmt.Errorf("Неверный ICE-режим.")
	}
	u, err := url.Parse(p.Room)
	if err != nil {
		return "", fmt.Errorf("Неверная ссылка MTS Link.")
	}
	q := u.Query()
	q.Set("ice", mode)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// MTSLinkCommand starts the native olcRTC client. All credentials are passed
// via the private child-process environment, never command-line arguments.
func MTSLinkCommand(directory string, p Profile, socksPort int) ([]string, []string, error) {
	// This compatibility helper accepts exactly one local SOCKS endpoint.
	// Multi-channel profiles must use MTSLinkCommandWithPorts.
	p.VP8Channels = "1"
	return MTSLinkCommandWithPorts(directory, p, []int{socksPort})
}

// effectiveMTSVP8Options applies conservative aggregate pacing defaults for
// weak shared uplinks. The user-entered values remain in profile.json; only
// the runtime values are bounded. Batch is an aggregate budget shared by the
// per-channel runtimes in cmd/mtslink-client.
func effectiveMTSVP8Options(profile string, fps, batch int) (int, int) {
	switch profile {
	case "balanced":
		return min(fps, 30), min(batch, 64)
	case "performance":
		return fps, batch
	default:
		return min(fps, 24), min(batch, 32)
	}
}

func normalizedNetworkProfile(profile string) string {
	switch profile {
	case "balanced", "performance":
		return profile
	default:
		return "stable"
	}
}

// effectiveMTSICEMode maps AUTO to a carrier-safe ICE policy: direct
// connections advertise UDP and TCP together so ICE can choose a working
// pair; corporate HTTP CONNECT and TUN use TCP only because CONNECT cannot
// carry UDP datagrams.
func effectiveMTSICEMode(p Profile) string {
	if p.ICEMode != "auto" {
		return p.ICEMode
	}
	if p.InternetMode == "proxy" || p.Tun == "1" {
		return "tcp"
	}
	return "both"
}

// MTSLinkCommandWithPorts starts one independent VP8Channel Runtime per local SOCKS port.
func MTSLinkCommandWithPorts(directory string, p Profile, socksPorts []int) ([]string, []string, error) {
	channelCount, channelErr := parseVP8ChannelCount(p.VP8Channels)
	if channelErr != nil {
		return nil, nil, channelErr
	}
	if len(socksPorts) != channelCount {
		return nil, nil, fmt.Errorf("Для %d VP8Channel нужно столько же отдельных SOCKS-портов.", channelCount)
	}
	seenPorts := make(map[int]bool, len(socksPorts))
	for _, port := range socksPorts {
		if port < 1024 || port > 65535 || seenPorts[port] {
			return nil, nil, fmt.Errorf("Неверный или повторяющийся внутренний SOCKS-порт.")
		}
		seenPorts[port] = true
	}
	parsed, err := ParseMTSLinkProfile(p.MTSProfile)
	if err != nil {
		return nil, nil, err
	}
	if p.InternetMode == "proxy" && p.ICEMode != "tcp" && p.ICEMode != "auto" {
		return nil, nil, fmt.Errorf("Для корпоративного HTTP/HTTPS-прокси выберите ICE TCP: UDP через HTTP CONNECT не передаётся.")
	}
	room, err := parsed.WithICE(effectiveMTSICEMode(p))
	if err != nil {
		return nil, nil, err
	}
	dns := strings.TrimSpace(p.DNS)
	if dns == "" {
		dns = "8.8.8.8:53"
	}
	fps, err := strconv.Atoi(p.FPS)
	if err != nil || fps < 1 || fps > 120 {
		return nil, nil, fmt.Errorf("FPS должен быть в диапазоне от 1 до 120.")
	}
	batch, err := strconv.Atoi(p.BatchSize)
	if err != nil || batch < 1 || batch > 4096 {
		return nil, nil, fmt.Errorf("Batch должен быть в диапазоне от 1 до 4096.")
	}
	networkProfile := normalizedNetworkProfile(p.NetworkProfile)
	fps, batch = effectiveMTSVP8Options(networkProfile, fps, batch)
	exe := "mtslink-client"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	args := []string{filepath.Join(directory, "bin", exe)}
	env := make([]string, 0, len(os.Environ())+8)
	for _, item := range os.Environ() {
		key := strings.ToUpper(strings.SplitN(item, "=", 2)[0])
		switch key {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
			"OLCRTC_ROOM", "OLCRTC_KEY", "OLCRTC_DNS", "OLCRTC_FPS",
			"OLCRTC_BATCH_SIZE", "OLCRTC_UDP", "OLCRTC_SOCKS_PORT", "OLCRTC_SOCKS_PORTS", "OLCRTC_CHANNELS",
			"OLCRTC_PROXY_USER", "OLCRTC_PROXY_PASSWORD", "OLCRTC_NETWORK_PROFILE":
			continue
		}
		env = append(env, item)
	}
	udp := "1"
	if p.UDPRelay != "1" {
		udp = "0"
	}
	portStrings := make([]string, 0, len(socksPorts))
	for _, port := range socksPorts {
		portStrings = append(portStrings, strconv.Itoa(port))
	}
	env = append(env,
		"OLCRTC_ROOM="+room,
		"OLCRTC_KEY="+parsed.Key,
		"OLCRTC_DNS="+dns,
		"OLCRTC_FPS="+strconv.Itoa(fps),
		"OLCRTC_BATCH_SIZE="+strconv.Itoa(batch),
		"OLCRTC_UDP="+udp,
		"OLCRTC_CHANNELS="+strconv.Itoa(channelCount),
		"OLCRTC_NETWORK_PROFILE="+networkProfile,
		"OLCRTC_SOCKS_PORT="+strconv.Itoa(socksPorts[0]),
		"OLCRTC_SOCKS_PORTS="+strings.Join(portStrings, ","),
	)
	if p.InternetMode == "proxy" {
		host, port, addressErr := Address(p.Proxy)
		if addressErr != nil {
			return nil, nil, fmt.Errorf("Внешний прокси: %w", addressErr)
		}
		proxyURL := &url.URL{Scheme: p.ProxyScheme, Host: net.JoinHostPort(host, strconv.Itoa(port))}
		if p.ProxyUser != "" || p.ProxyPassword != "" {
			proxyURL.User = url.UserPassword(p.ProxyUser, p.ProxyPassword)
		}
		// Go's HTTP transport reads these variables for HTTP requests and HTTPS CONNECT.
		env = append(env,
			"HTTP_PROXY="+proxyURL.String(),
			"HTTPS_PROXY="+proxyURL.String(),
			"OLCRTC_PROXY_USER="+p.ProxyUser,
			"OLCRTC_PROXY_PASSWORD="+p.ProxyPassword,
		)
	}
	return args, env, nil
}

func parseVP8ChannelCount(raw string) (int, error) {
	if strings.TrimSpace(raw) == "" {
		return 1, nil
	}
	count, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || count < 1 || count > 4 {
		return 0, fmt.Errorf("Количество независимых VP8Channel должно быть от 1 до 4.")
	}
	return count, nil
}

func availableLoopbackTCPPort() (int, error) {
	ports, err := availableLoopbackTCPPorts(1)
	if err != nil {
		return 0, err
	}
	return ports[0], nil
}

// availableLoopbackTCPPorts reserves distinct ephemeral loopback ports together,
// then releases them immediately before the child Runtime instances bind.
func availableLoopbackTCPPorts(count int) ([]int, error) {
	if count < 1 || count > 4 {
		return nil, fmt.Errorf("Количество внутренних SOCKS-портов должно быть от 1 до 4.")
	}
	listeners := make([]net.Listener, 0, count)
	defer func() {
		for _, listener := range listeners {
			_ = listener.Close()
		}
	}()
	ports := make([]int, 0, count)
	for i := 0; i < count; i++ {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		listeners = append(listeners, listener)
		ports = append(ports, listener.Addr().(*net.TCPAddr).Port)
	}
	return ports, nil
}
