package client

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func valid() Profile {
	p := DefaultProfile()
	p.Provider = "csqtt"
	p.InternetMode = "proxy"
	p.Proxy = "192.0.2.10:8080"
	p.Server = "203.0.113.2:443"
	p.Password = "test-only-secret"
	p.Hashes = "https://vk.com/call/join/testhash123456?extra=1"
	return p
}
func TestPortableProfileAndCommandCompatibility(t *testing.T) {
	t.Setenv("LOCALAPPDATA", t.TempDir())
	p := valid()
	p.ProxyUser = "test-user"
	p.ProxyPassword = "test-proxy-secret"
	p.Tun = "1"
	p.SystemProxy = "1"
	p.Salt = "test-salt"
	directory := t.TempDir()
	if e := SaveProfile(directory, p, true); e != nil {
		t.Fatal(e)
	}
	loaded, e := LoadProfile(directory)
	if e != nil || p != loaded {
		t.Fatalf("profile roundtrip: %v", e)
	}
	copyDir := t.TempDir()
	data, _ := os.ReadFile(filepath.Join(directory, "profile.json"))
	os.WriteFile(filepath.Join(copyDir, "profile.json"), data, 0600)
	if copied, e := LoadProfile(copyDir); e != nil || copied != p {
		t.Fatal("profile is not portable")
	}
	args, env, e := CoreCommand(directory, p, 19091)
	if e != nil {
		t.Fatal(e)
	}
	command := strings.Join(args, " ")
	if strings.Contains(command, p.Password) || strings.Contains(command, p.ProxyPassword) {
		t.Fatal("password in command")
	}
	if !strings.Contains(command, "--turn-transport tcp --port 443") {
		t.Fatal(command)
	}
	if !strings.Contains(strings.Join(env, "\n"), "CSQTT_PROXY_PASSWORD="+p.ProxyPassword) {
		t.Fatal("missing proxy auth")
	}
	t.Setenv("CSQTT_HTTP_PROXY", "stale")
	p.InternetMode = "direct"
	p.Proxy = ""
	args, env, e = CoreCommand(directory, p, 19091)
	if e != nil {
		t.Fatal(e)
	}
	for _, v := range env {
		if strings.HasPrefix(v, "CSQTT_HTTP_PROXY=") || strings.HasPrefix(v, "CSQTT_PROXY_PASSWORD=") {
			t.Fatal("direct mode inherited proxy")
		}
	}
	if e := SaveProfile(directory, p, false); e != nil {
		t.Fatal(e)
	}
	if _, e := os.Stat(filepath.Join(directory, "profile.json")); !os.IsNotExist(e) {
		t.Fatal("profile not removed")
	}
}
func TestUpdateOpensReleasePageAndRejectsUntrustedAssets(t *testing.T) {
	tag := "v1.4.2"
	asset := map[string]string{"name": "CSQTT-MTS-" + tag + "-Win10-x64.zip", "state": "uploaded", "browser_download_url": "https://github.com/" + repository + "/releases/download/" + tag + "/CSQTT-MTS-" + tag + "-Win10-x64.zip"}
	data, _ := json.Marshal(map[string]interface{}{"tag_name": tag, "assets": []interface{}{asset}})
	u, e := ParseUpdate(data, "1.4.1")
	if e != nil || u == nil || u.URL != "https://github.com/"+repository+"/releases/tag/"+tag {
		t.Fatal("update must open the release page")
	}
	asset["browser_download_url"] = "https://example.com/bad.zip"
	data, _ = json.Marshal(map[string]interface{}{"tag_name": tag, "assets": []interface{}{asset}})
	if u, _ := ParseUpdate(data, "1.4.1"); u != nil {
		t.Fatal("untrusted download accepted")
	}
	if newer("1.4.0", "1.4.1") || !newer("1.10.0", "1.9.0") {
		t.Fatal("version ordering")
	}
}
func TestAuthenticatedConnect(t *testing.T) {
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	received := make(chan string, 1)
	go func() {
		c, e := l.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(3 * time.Second))
		var b [8192]byte
		n, _ := c.Read(b[:])
		received <- string(b[:n])
		fmt.Fprint(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
	}()
	p := valid()
	p.Proxy = l.Addr().String()
	p.ProxyUser = "test-user"
	p.ProxyPassword = "test-secret"
	if e := CheckProxy(context.Background(), p); e != nil {
		t.Fatal(e)
	}
	request := <-received
	if !strings.Contains(request, "CONNECT dns.google:443") || !strings.Contains(request, base64.StdEncoding.EncodeToString([]byte("test-user:test-secret"))) {
		t.Fatal("CONNECT authorization missing")
	}
}

func TestCheckProxyReports403WithGatewayDetails(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	body := "ERR_ACCESS_DENIED: CONNECT denied by corporate policy"
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		reader := bufio.NewReader(conn)
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil || line == "\r\n" {
				break
			}
		}
		fmt.Fprintf(conn, "HTTP/1.1 403 Forbidden\r\nServer: CorporateProxy/1.0\r\nVia: edge-17\r\nX-Squid-Error: ERR_ACCESS_DENIED\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	}()

	p := DefaultProfile()
	p.Proxy = listener.Addr().String()
	p.ProxyScheme = "http"
	err = CheckProxy(context.Background(), p)
	if err == nil {
		t.Fatal("403 CONNECT response must be reported")
	}
	for _, want := range []string{"HTTP 403", "CorporateProxy/1.0", "edge-17", "ERR_ACCESS_DENIED", "CONNECT denied"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("diagnostic missing %q: %v", want, err)
		}
	}
}

func TestCheckProxyReports407AndRedactsCredentials(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	body := "login=test-user password=test-secret"
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		reader := bufio.NewReader(conn)
		for {
			line, readErr := reader.ReadString('\n')
			if readErr != nil || line == "\r\n" {
				break
			}
		}
		fmt.Fprintf(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Negotiate\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	}()

	p := DefaultProfile()
	p.Proxy = listener.Addr().String()
	p.ProxyUser = "test-user"
	p.ProxyPassword = "test-secret"
	err = CheckProxy(context.Background(), p)
	if err == nil || !strings.Contains(err.Error(), "HTTP 407") || !strings.Contains(err.Error(), "Negotiate") {
		t.Fatalf("expected detailed 407 authentication diagnostic, got: %v", err)
	}
	if strings.Contains(err.Error(), p.ProxyUser) || strings.Contains(err.Error(), p.ProxyPassword) {
		t.Fatalf("proxy credentials leaked in diagnostic: %v", err)
	}
}

func TestCheckProxySupportsHTTPSProxyTLS(t *testing.T) {
	proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "dns.google:443" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte("test-user:test-secret"))
		if r.Header.Get("Proxy-Authorization") != want {
			http.Error(w, "bad auth", http.StatusProxyAuthRequired)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()

	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(proxy.Certificate())

	p := DefaultProfile()
	p.Proxy = proxyURL.Host
	p.ProxyScheme = "https"
	p.ProxyUser = "test-user"
	p.ProxyPassword = "test-secret"
	if err := checkProxy(context.Background(), p, &tls.Config{RootCAs: roots}); err != nil {
		t.Fatalf("HTTPS proxy CONNECT failed: %v", err)
	}
}

func TestTransportUsesConfiguredHTTPSProxyScheme(t *testing.T) {
	p := DefaultProfile()
	p.InternetMode = "proxy"
	p.Proxy = "proxy.example:8443"
	p.ProxyScheme = "https"
	p.ProxyUser = "test-user"
	p.ProxyPassword = "test-secret"

	tr, err := transport(p, false)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, "https://example.com/", nil)
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, err := tr.Proxy(req)
	if err != nil {
		t.Fatal(err)
	}
	if proxyURL == nil || proxyURL.Scheme != "https" || proxyURL.Host != p.Proxy {
		t.Fatalf("wrong proxy URL: %#v", proxyURL)
	}
	user := proxyURL.User.Username()
	if user != p.ProxyUser {
		t.Fatalf("proxy username = %q", user)
	}
	if got, ok := proxyURL.User.Password(); !ok || got != p.ProxyPassword {
		t.Fatal("HTTPS proxy password was not retained")
	}
}

func TestEventFloodIsBoundedAndMasksSecrets(t *testing.T) {
	m := NewManager(t.TempDir(), "1.4.1")
	defer m.Close()
	m.session = 1
	m.secrets = []string{"sensitive-value"}
	start := time.Now()
	for i := 0; i < 10000; i++ {
		m.consume(1, "core", fmt.Sprintf("failed %d sensitive-value password=hidden", i))
	}
	s := m.Snapshot()
	if len(s.Logs) > 400 {
		t.Fatal("unbounded journal")
	}
	for _, line := range s.Logs {
		if strings.Contains(line.Message, "sensitive-value") || strings.Contains(line.Message, "password=hidden") {
			t.Fatal("secret leak")
		}
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("event handling stalled")
	}
	m.consume(1, "core", "__CSQTT_EVENT__|STATS|{\"active\":6,\"bytes_up\":123,\"bytes_down\":456}")
	s = m.Snapshot()
	if s.Active != 6 || s.Upload != 123 || s.Download != 456 {
		t.Fatal("stats event lost")
	}
}
func TestBuiltCoreRemainsCompatibleWithController(t *testing.T) {
	root, e := filepath.Abs("../..")
	if e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(filepath.Join(root, "bin/csqtt-core.exe")); e != nil {
		t.Skip("core not built")
	}
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer l.Close()
	seen := make(chan string, 1)
	go func() {
		c, e := l.Accept()
		if e != nil {
			return
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		b := make([]byte, 8192)
		n, _ := c.Read(b)
		seen <- string(b[:n])
		io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nContent-Length: 0\r\n\r\n")
	}()
	p := valid()
	p.Proxy = l.Addr().String()
	m := NewManager(root, "1.4.1")
	defer m.Close()
	if e := m.Start(p); e != nil {
		t.Fatal(e)
	}
	select {
	case request := <-seen:
		if !strings.Contains(strings.ToLower(request), "connect api.vk.me:443") {
			t.Fatal("unexpected core request")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("core did not use explicit CONNECT")
	}
	m.Stop()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m.Snapshot().Status == "offline" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("disconnect stalled")
}
