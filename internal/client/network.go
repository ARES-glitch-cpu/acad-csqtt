package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const repository = "ARES-glitch-cpu/acad-csqtt"

type Update struct {
	Version string `json:"version"`
	URL     string `json:"url"`
}

func configuredProxyScheme(p Profile) (string, error) {
	scheme := strings.ToLower(strings.TrimSpace(p.ProxyScheme))
	if scheme == "" {
		scheme = "http"
	}
	if scheme != "http" && scheme != "https" {
		return "", errors.New("Тип внешнего прокси должен быть HTTP или HTTPS.")
	}
	return scheme, nil
}

func transport(p Profile, local bool) (*http.Transport, error) {
	t := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 8 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	if local {
		t.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "127.0.0.1:" + p.HTTPPort})
	} else if p.InternetMode == "proxy" {
		if _, _, err := Address(p.Proxy); err != nil {
			return nil, fmt.Errorf("Внешний прокси: %w", err)
		}
		scheme, err := configuredProxyScheme(p)
		if err != nil {
			return nil, err
		}
		proxy := &url.URL{Scheme: scheme, Host: p.Proxy}
		if p.ProxyUser != "" || p.ProxyPassword != "" {
			proxy.User = url.UserPassword(p.ProxyUser, p.ProxyPassword)
		}
		t.Proxy = http.ProxyURL(proxy)
	}
	return t, nil
}

// CheckProxy tests the configured proxy using a standards-based CONNECT
// request. HTTPS proxy mode first establishes TLS to the proxy itself.
func CheckProxy(ctx context.Context, p Profile) error {
	return checkProxy(ctx, p, nil)
}

// checkProxy accepts an optional TLS config for tests and enterprise CA setups.
// Production uses the operating system's normal certificate trust store.
func checkProxy(ctx context.Context, p Profile, proxyTLSConfig *tls.Config) error {
	host, _, err := Address(p.Proxy)
	if err != nil {
		return err
	}
	scheme, err := configuredProxyScheme(p)
	if err != nil {
		return err
	}
	if strings.ContainsAny(p.ProxyUser+p.ProxyPassword, "\r\n") || strings.Contains(p.ProxyUser, ":") {
		return errors.New("Неверная авторизация прокси: проверьте логин и пароль.")
	}

	conn, err := (&net.Dialer{Timeout: 8 * time.Second}).DialContext(ctx, "tcp", p.Proxy)
	if err != nil {
		return errors.New("Прокси недоступен: проверьте адрес, порт и сетевой доступ.")
	}
	defer conn.Close()

	deadline := time.Now().Add(8 * time.Second)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)

	if scheme == "https" {
		config := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host}
		if proxyTLSConfig != nil {
			config = proxyTLSConfig.Clone()
			config.ServerName = host
			if config.MinVersion < tls.VersionTLS12 {
				config.MinVersion = tls.VersionTLS12
			}
		}
		tlsConn := tls.Client(conn, config)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			return fmt.Errorf("TLS до HTTPS-прокси не установлен: %w", err)
		}
		conn = tlsConn
	}

	targetHost := strings.TrimSpace(p.Turn)
	if targetHost == "" {
		targetHost = "dns.google"
	}
	target := net.JoinHostPort(targetHost, "443")

	var request strings.Builder
	fmt.Fprintf(&request, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	request.WriteString("Proxy-Connection: Keep-Alive\r\n")
	if p.ProxyUser != "" || p.ProxyPassword != "" {
		auth := base64.StdEncoding.EncodeToString([]byte(p.ProxyUser + ":" + p.ProxyPassword))
		fmt.Fprintf(&request, "Proxy-Authorization: Basic %s\r\n", auth)
	}
	request.WriteString("\r\n")
	if _, err := io.WriteString(conn, request.String()); err != nil {
		return fmt.Errorf("Не удалось отправить CONNECT прокси: %w", err)
	}

	response, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		return errors.New("Прокси вернул некорректный HTTP-ответ на CONNECT.")
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return nil
	}
	return proxyRejectionError(response, p.ProxyUser, p.ProxyPassword)
}

func proxyRejectionError(response *http.Response, username, password string) error {
	var reason string
	switch response.StatusCode {
	case http.StatusProxyAuthRequired:
		reason = "прокси отклонил или запросил аутентификацию (проверьте тип авторизации, логин и пароль)"
	case http.StatusForbidden:
		reason = "прокси запретил CONNECT для указанного назначения"
	case http.StatusMethodNotAllowed:
		reason = "прокси не разрешает метод CONNECT"
	case http.StatusTooManyRequests:
		reason = "прокси ограничил частоту запросов"
	default:
		reason = "прокси отклонил CONNECT"
	}

	details := make([]string, 0, 6)
	for _, name := range []string{"Server", "Via", "Proxy-Agent", "X-Squid-Error", "Proxy-Authenticate"} {
		value := strings.TrimSpace(response.Header.Get(name))
		if value != "" {
			details = append(details, name+"="+sanitizeProxyText(value, username, password))
		}
	}
	if response.Body != nil && (response.ContentLength > 0 || len(response.TransferEncoding) > 0) {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 1024))
		if text := sanitizeProxyText(string(body), username, password); strings.TrimSpace(text) != "" {
			details = append(details, "body="+text)
		}
		_ = response.Body.Close()
	}
	if len(details) == 0 {
		return fmt.Errorf("HTTP %d: %s.", response.StatusCode, reason)
	}
	return fmt.Errorf("HTTP %d: %s (%s).", response.StatusCode, reason, strings.Join(details, "; "))
}

func sanitizeProxyText(value, username, password string) string {
	if password != "" {
		value = strings.ReplaceAll(value, password, "[скрыто]")
	}
	if username != "" {
		value = strings.ReplaceAll(value, username, "[скрыто]")
	}
	var out strings.Builder
	for _, r := range value {
		if r == '\r' || r == '\n' || r == '\t' {
			out.WriteByte(' ')
		} else if r >= 0x20 && r != 0x7f {
			out.WriteRune(r)
		}
	}
	return strings.TrimSpace(out.String())
}

func CheckInternet(ctx context.Context, p Profile) (string, error) {
	t, e := transport(p, true)
	if e != nil {
		return "", e
	}
	defer t.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.ipify.org", nil)
	response, e := (&http.Client{Transport: t, Timeout: 25 * time.Second}).Do(req)
	if e != nil {
		return "", errors.New("Интернет пока не подтверждён. Проверьте параметры и журнал.")
	}
	defer response.Body.Close()
	data, e := io.ReadAll(io.LimitReader(response.Body, 128))
	if e != nil || response.StatusCode != 200 || net.ParseIP(strings.TrimSpace(string(data))) == nil {
		return "", errors.New("Не удалось проверить внешний IP.")
	}
	return strings.TrimSpace(string(data)), nil
}

var versionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

func newer(candidate, current string) bool {
	a, b := versionPattern.FindStringSubmatch(candidate), versionPattern.FindStringSubmatch(current)
	if a == nil || b == nil {
		return false
	}
	for i := 1; i <= 3; i++ {
		x, _ := strconv.Atoi(a[i])
		y, _ := strconv.Atoi(b[i])
		if x != y {
			return x > y
		}
	}
	return false
}
func ParseUpdate(data []byte, current string) (*Update, error) {
	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
		Assets     []struct {
			Name  string `json:"name"`
			State string `json:"state"`
			URL   string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if e := json.Unmarshal(data, &release); e != nil {
		return nil, e
	}
	if release.Draft || release.Prerelease || !newer(release.Tag, current) || !strings.HasPrefix(release.Tag, "v") {
		return nil, nil
	}
	file := "CSQTT-MTS-" + release.Tag + "-Win10-x64.zip"
	page := "https://github.com/" + repository + "/releases/tag/" + release.Tag
	for _, a := range release.Assets {
		if a.Name == file && a.State == "uploaded" && a.URL == "https://github.com/"+repository+"/releases/download/"+release.Tag+"/"+file {
			return &Update{strings.TrimPrefix(release.Tag, "v"), page}, nil
		}
	}
	return nil, nil
}
func FetchUpdate(ctx context.Context, p Profile, local bool, current string) (*Update, error) {
	t, e := transport(p, local)
	if e != nil {
		return nil, e
	}
	defer t.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/repos/"+repository+"/releases/latest", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "CSQTT/"+current)
	response, e := (&http.Client{Transport: t, Timeout: 12 * time.Second}).Do(req)
	if e != nil {
		return nil, errors.New("Не удалось проверить обновления. Проверьте доступ к GitHub.")
	}
	defer response.Body.Close()
	if response.StatusCode != 200 {
		return nil, fmt.Errorf("GitHub HTTP %d", response.StatusCode)
	}
	data, e := io.ReadAll(io.LimitReader(response.Body, 262145))
	if e != nil || len(data) > 262144 {
		return nil, errors.New("Неверный ответ GitHub.")
	}
	return ParseUpdate(data, current)
}
