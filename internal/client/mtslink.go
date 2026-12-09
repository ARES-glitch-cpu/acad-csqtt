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
	parsed, err := ParseMTSLinkProfile(p.MTSProfile)
	if err != nil {
		return nil, nil, err
	}
	if p.InternetMode == "proxy" && p.ICEMode != "tcp" {
		return nil, nil, fmt.Errorf("Для корпоративного HTTP/HTTPS-прокси выберите ICE TCP: UDP через HTTP CONNECT не передаётся.")
	}
	room, err := parsed.WithICE(p.ICEMode)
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
	if socksPort < 1024 || socksPort > 65535 {
		return nil, nil, fmt.Errorf("Неверный внутренний SOCKS-порт.")
	}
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
			"OLCRTC_BATCH_SIZE", "OLCRTC_UDP", "OLCRTC_SOCKS_PORT",
			"OLCRTC_PROXY_USER", "OLCRTC_PROXY_PASSWORD":
			continue
		}
		env = append(env, item)
	}
	udp := "1"
	if p.UDPRelay != "1" {
		udp = "0"
	}
	env = append(env,
		"OLCRTC_ROOM="+room,
		"OLCRTC_KEY="+parsed.Key,
		"OLCRTC_DNS="+dns,
		"OLCRTC_FPS="+strconv.Itoa(fps),
		"OLCRTC_BATCH_SIZE="+strconv.Itoa(batch),
		"OLCRTC_UDP="+udp,
		"OLCRTC_SOCKS_PORT="+strconv.Itoa(socksPort),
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

func availableLoopbackTCPPort() (int, error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}
