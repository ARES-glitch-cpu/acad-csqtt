package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/tun"
	"golang.zx2c4.com/wireguard/tun/netstack"
)

func networkPair(t *testing.T) (*netstack.Net, *netstack.Net) {
	t.Helper()
	da, a, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("10.50.0.1")}, nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	db, b, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("10.50.0.2")}, nil, 1280)
	if err != nil {
		t.Fatal(err)
	}
	pump := func(from, to tun.Device) {
		buffers := [][]byte{make([]byte, 65535)}
		sizes := make([]int, 1)
		for {
			n, err := from.Read(buffers, sizes, 0)
			if err != nil {
				return
			}
			for i := 0; i < n; i++ {
				if _, err := to.Write([][]byte{buffers[i][:sizes[i]]}, 0); err != nil {
					return
				}
			}
		}
	}
	go pump(da, db)
	go pump(db, da)
	t.Cleanup(func() { da.Close(); db.Close() })
	return a, b
}

func TestSOCKSAndHTTPOverIPPackets(t *testing.T) {
	a, b := networkPair(t)
	echo, err := b.ListenTCPAddrPort(netip.MustParseAddrPort("10.50.0.2:8022"))
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); io.Copy(c, c) }()
		}
	}()
	web, err := b.ListenTCPAddrPort(netip.MustParseAddrPort("10.50.0.2:8080"))
	if err != nil {
		t.Fatal(err)
	}
	defer web.Close()
	go http.Serve(web, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("Proxy credentials leaked to destination")
		}
		w.Write([]byte("tunnel-response"))
	}))
	socks, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer socks.Close()
	go func() {
		for {
			c, e := socks.Accept()
			if e != nil {
				return
			}
			go serveSOCKS(context.Background(), c, a.DialContext, nil)
		}
	}()
	t.Run("SOCKS_CONNECT", func(t *testing.T) {
		c, e := net.Dial("tcp4", socks.Addr().String())
		if e != nil {
			t.Fatal(e)
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		c.Write([]byte{5, 1, 0})
		var method [2]byte
		io.ReadFull(c, method[:])
		if method != [2]byte{5, 0} {
			t.Fatal(method)
		}
		c.Write([]byte{5, 1, 0, 1, 10, 50, 0, 2, 0x1f, 0x56}) // 8022
		var result [10]byte
		if _, e = io.ReadFull(c, result[:]); e != nil || result[1] != 0 {
			t.Fatalf("SOCKS reply %v %v", result, e)
		}
		c.Write([]byte("hello"))
		var data [5]byte
		if _, e = io.ReadFull(c, data[:]); e != nil || string(data[:]) != "hello" {
			t.Fatalf("echo %s %v", data, e)
		}
	})
	t.Run("SOCKS_UDP_REJECTED", func(t *testing.T) {
		c, _ := net.Dial("tcp4", socks.Addr().String())
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		c.Write([]byte{5, 1, 0})
		io.ReadFull(c, make([]byte, 2))
		c.Write([]byte{5, 3, 0, 1})
		var reply [10]byte
		if _, err := io.ReadFull(c, reply[:]); err != nil || reply[1] != 7 {
			t.Fatalf("UDP was not rejected: %v %v", reply, err)
		}
	})
	proxy := httptest.NewServer(proxyHandler(a.DialContext))
	defer proxy.Close()
	t.Run("HTTP_GET", func(t *testing.T) {
		c, _ := net.Dial("tcp4", strings.TrimPrefix(proxy.URL, "http://"))
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(c, "GET http://10.50.0.2:8080/ HTTP/1.1\r\nHost: 10.50.0.2:8080\r\nProxy-Authorization: Basic test\r\nConnection: close\r\n\r\n")
		response, err := http.ReadResponse(bufio.NewReader(c), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		data, _ := io.ReadAll(response.Body)
		if response.StatusCode != 200 || string(data) != "tunnel-response" {
			t.Fatalf("%d %s", response.StatusCode, data)
		}
	})
	t.Run("HTTP_CONNECT_BUFFERED_BYTES", func(t *testing.T) {
		c, _ := net.Dial("tcp4", strings.TrimPrefix(proxy.URL, "http://"))
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		io.WriteString(c, "CONNECT 10.50.0.2:8022 HTTP/1.1\r\nHost: 10.50.0.2:8022\r\n\r\nhello")
		reader := bufio.NewReader(c)
		response, err := http.ReadResponse(reader, &http.Request{Method: "CONNECT"})
		if err != nil || response.StatusCode != 200 {
			t.Fatalf("%v %v", response, err)
		}
		var data [5]byte
		if _, err = io.ReadFull(reader, data[:]); err != nil || string(data[:]) != "hello" {
			t.Fatalf("buffered echo %s %v", data, err)
		}
	})
}

func TestLoopbackOnly(t *testing.T) {
	for _, address := range []string{"0.0.0.0:1080", "10.0.0.1:1080", "localhost:1080", "127.0.0.1:0"} {
		if loopback(address) == nil {
			t.Fatal("accepted", address)
		}
	}
	if err := loopback("127.0.0.1:1080"); err != nil {
		t.Fatal(err)
	}
}


func TestSOCKSUDPAssociationRelaysThroughUpstreamMTSLink(t *testing.T) {
	upstreamUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamUDP.Close()
	go func() {
		buf := make([]byte, 65535)
		for {
			n, source, readErr := upstreamUDP.ReadFromUDP(buf)
			if readErr != nil {
				return
			}
			_, _ = upstreamUDP.WriteToUDP(buf[:n], source)
		}
	}()

	upstreamTCP, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstreamTCP.Close()
	go func() {
		conn, acceptErr := upstreamTCP.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		var greeting [3]byte
		if _, readErr := io.ReadFull(conn, greeting[:]); readErr != nil {
			return
		}
		_, _ = conn.Write([]byte{5, 0})
		var associate [10]byte
		if _, readErr := io.ReadFull(conn, associate[:]); readErr != nil {
			return
		}
		if associate[0] != 5 || associate[1] != 3 {
			return
		}
		port := upstreamUDP.LocalAddr().(*net.UDPAddr).Port
		response := []byte{5, 0, 0, 1, 127, 0, 0, 1, byte(port >> 8), byte(port)}
		_, _ = conn.Write(response)
		_, _ = io.Copy(io.Discard, conn)
	}()

	localTCP, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer localTCP.Close()
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		conn, acceptErr := localTCP.Accept()
		if acceptErr == nil {
			serveSOCKS(parent, conn, func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("TCP CONNECT is not part of this test")
			}, func(ctx context.Context) (net.Conn, *net.UDPConn, error) {
				return socks5UDPAssociate(ctx, upstreamTCP.Addr().String())
			})
		}
	}()

	clientUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer clientUDP.Close()

	control, err := net.DialTimeout("tcp4", localTCP.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	if err := control.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := control.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	var method [2]byte
	if _, err := io.ReadFull(control, method[:]); err != nil || method != [2]byte{5, 0} {
		t.Fatalf("SOCKS greeting reply %v: %v", method, err)
	}
	clientPort := clientUDP.LocalAddr().(*net.UDPAddr).Port
	request := []byte{5, 3, 0, 1, 127, 0, 0, 1, byte(clientPort >> 8), byte(clientPort)}
	if _, err := control.Write(request); err != nil {
		t.Fatal(err)
	}
	var bindReply [10]byte
	if _, err := io.ReadFull(control, bindReply[:]); err != nil {
		t.Fatal(err)
	}
	if bindReply[0] != 5 || bindReply[1] != 0 || bindReply[3] != 1 {
		t.Fatalf("UDP ASSOCIATE was rejected: %v", bindReply)
	}
	localPort := int(bindReply[8])<<8 | int(bindReply[9])
	packet := []byte{0, 0, 0, 1, 8, 8, 8, 8, 0, 53, 'h', 'e', 'l', 'l', 'o'}
	if _, err := clientUDP.WriteToUDP(packet, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: localPort}); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 65535)
	if err := clientUDP.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	n, _, err := clientUDP.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("UDP reply did not come back through MTS Link SOCKS relay: %v", err)
	}
	if string(buf[:n]) != string(packet) {
		t.Fatalf("unexpected UDP relay packet: %v", buf[:n])
	}
}

func TestSOCKSAuthRejected(t *testing.T) {
	c, s := net.Pipe()
	defer c.Close()
	go serveSOCKS(context.Background(), s, func(context.Context, string, string) (net.Conn, error) {
		t.Error("unexpected dial")
		return nil, io.EOF
	}, nil)
	c.SetDeadline(time.Now().Add(time.Second))
	c.Write([]byte{5, 1, 2})
	var reply [2]byte
	io.ReadFull(c, reply[:])
	if reply != [2]byte{5, 255} {
		t.Fatal(reply)
	}
}


func reserveLoopbackTCPAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func waitForLoopbackListener(t *testing.T, address string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp4", address, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("local proxy listener did not become ready at %s", address)
}

func TestMTSProxyModeStaysAliveUntilStopped(t *testing.T) {
	upstream, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()

	socksAddress := reserveLoopbackTCPAddress(t)
	httpAddress := reserveLoopbackTCPAddress(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	controller := newProxyController(httpAddress, false)
	defer controller.restore()

	done := make(chan error, 1)
	go func() {
		done <- runMTSProxyMode(ctx, cancel, upstream.Addr().String(), socksAddress, httpAddress, 128, controller)
	}()

	waitForLoopbackListener(t, socksAddress)
	waitForLoopbackListener(t, httpAddress)

	select {
	case err := <-done:
		t.Fatalf("MTS proxy helper exited immediately after readiness: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("MTS proxy helper failed while stopping: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("MTS proxy helper did not stop after cancellation")
	}
}


func TestMTSStreamLimitReleasesSlotOnClose(t *testing.T) {
	var servers []net.Conn
	base := func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		servers = append(servers, server)
		return client, nil
	}
	defer func() {
		for _, server := range servers {
			_ = server.Close()
		}
	}()

	dial := withStreamLimit(base, 1)
	first, err := dial(context.Background(), "tcp", "example.test:443")
	if err != nil {
		t.Fatal(err)
	}
	secondReady := make(chan net.Conn, 1)
	secondErr := make(chan error, 1)
	go func() {
		conn, err := dial(context.Background(), "tcp", "example.test:443")
		if err != nil {
			secondErr <- err
			return
		}
		secondReady <- conn
	}()
	select {
	case conn := <-secondReady:
		_ = conn.Close()
		t.Fatal("second stream bypassed the configured concurrency limit")
	case err := <-secondErr:
		t.Fatalf("queued stream failed before a slot was released: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-secondErr:
		t.Fatalf("queued stream failed after slot release: %v", err)
	case second := <-secondReady:
		_ = second.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("queued stream did not start after a slot was released")
	}
}

func TestMTSBridgeCountsLiveTraffic(t *testing.T) {
	uploadBefore := mtsTraffic.upload.Load()
	downloadBefore := mtsTraffic.download.Load()
	activeBefore := mtsTraffic.active.Load()

	client, browser := net.Pipe()
	remote, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		bridge(client, remote)
		close(done)
	}()

	_ = browser.SetDeadline(time.Now().Add(2 * time.Second))
	_ = server.SetDeadline(time.Now().Add(2 * time.Second))
	go func() { _, _ = browser.Write([]byte("upload-data")) }()
	uploaded := make([]byte, len("upload-data"))
	if _, err := io.ReadFull(server, uploaded); err != nil {
		t.Fatal(err)
	}
	if string(uploaded) != "upload-data" {
		t.Fatalf("unexpected uploaded payload: %q", uploaded)
	}
	if _, err := server.Write([]byte("download-data")); err != nil {
		t.Fatal(err)
	}
	downloaded := make([]byte, len("download-data"))
	if _, err := io.ReadFull(browser, downloaded); err != nil {
		t.Fatal(err)
	}
	if string(downloaded) != "download-data" {
		t.Fatalf("unexpected downloaded payload: %q", downloaded)
	}
	_ = browser.Close()
	_ = server.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("bridge did not close")
	}
	if got := mtsTraffic.active.Load(); got != activeBefore {
		t.Fatalf("active streams leaked: before=%d after=%d", activeBefore, got)
	}
	if got := mtsTraffic.upload.Load() - uploadBefore; got != uint64(len("upload-data")) {
		t.Fatalf("upload counter=%d", got)
	}
	if got := mtsTraffic.download.Load() - downloadBefore; got != uint64(len("download-data")) {
		t.Fatalf("download counter=%d", got)
	}
}

func TestMTSIPv6ConnectRejectedImmediately(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	dialCalled := false
	go serveSOCKS(context.Background(), server, func(context.Context, string, string) (net.Conn, error) {
		dialCalled = true
		return nil, errors.New("IPv6 must not reach the upstream dialer")
	}, nil)

	if err := client.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	var greeting [2]byte
	if _, err := io.ReadFull(client, greeting[:]); err != nil || greeting != [2]byte{5, 0} {
		t.Fatalf("unexpected SOCKS greeting reply %v: %v", greeting, err)
	}

	ip := net.ParseIP("2606:4700:4700::1111").To16()
	request := append([]byte{5, 1, 0, 4}, ip...)
	request = append(request, 0x01, 0xbb) // port 443
	if _, err := client.Write(request); err != nil {
		t.Fatal(err)
	}
	var reply [10]byte
	if _, err := io.ReadFull(client, reply[:]); err != nil {
		t.Fatal(err)
	}
	if reply[0] != 5 || reply[1] != 4 {
		t.Fatalf("expected immediate host-unreachable reply for IPv6, got %v", reply)
	}
	if dialCalled {
		t.Fatal("IPv6 CONNECT unexpectedly reached the IPv4-only upstream dialer")
	}
}


func makeSOCKSUDPDNSQuery(qtype uint16) []byte {
	packet := []byte{0, 0, 0, 1, 8, 8, 8, 8, 0, 53}
	dns := make([]byte, 12)
	binary.BigEndian.PutUint16(dns[0:2], 0x1234)
	binary.BigEndian.PutUint16(dns[2:4], 0x0100) // RD
	binary.BigEndian.PutUint16(dns[4:6], 1)      // one question
	dns = append(dns,
		7, 'e', 'x', 'a', 'm', 'p', 'l', 'e',
		3, 'c', 'o', 'm', 0,
		byte(qtype>>8), byte(qtype), 0, 1, // QTYPE, QCLASS=IN
	)
	return append(packet, dns...)
}

func TestIPv4OnlyDNSAnswersAAAAWithNoData(t *testing.T) {
	query := makeSOCKSUDPDNSQuery(28)
	response, ok := ipv4OnlyDNSNoData(query)
	if !ok {
		t.Fatal("AAAA DNS query was not recognized")
	}
	if len(response) != len(query) {
		t.Fatalf("response length = %d, want %d", len(response), len(query))
	}
	if string(response[:10]) != string(query[:10]) {
		t.Fatal("SOCKS5 UDP envelope changed")
	}
	dns := response[10:]
	if binary.BigEndian.Uint16(dns[0:2]) != 0x1234 {
		t.Fatal("DNS transaction ID changed")
	}
	flags := binary.BigEndian.Uint16(dns[2:4])
	if flags&0x8000 == 0 || flags&0x0080 == 0 || flags&0x000f != 0 {
		t.Fatalf("invalid NOERROR DNS response flags: %#04x", flags)
	}
	if binary.BigEndian.Uint16(dns[4:6]) != 1 ||
		binary.BigEndian.Uint16(dns[6:8]) != 0 ||
		binary.BigEndian.Uint16(dns[8:10]) != 0 {
		t.Fatal("expected one question and no answer/authority records")
	}
}

func TestIPv4OnlyDNSLeavesAAndNonDNSDatagramsUntouched(t *testing.T) {
	if _, ok := ipv4OnlyDNSNoData(makeSOCKSUDPDNSQuery(1)); ok {
		t.Fatal("A query must be forwarded upstream")
	}
	if _, ok := ipv4OnlyDNSNoData([]byte{0, 0, 0, 1, 8, 8}); ok {
		t.Fatal("truncated UDP datagram must not be handled")
	}
	fragmented := makeSOCKSUDPDNSQuery(28)
	fragmented[2] = 1
	if _, ok := ipv4OnlyDNSNoData(fragmented); ok {
		t.Fatal("fragmented SOCKS5 UDP datagram must not be handled")
	}
	wrongPort := makeSOCKSUDPDNSQuery(28)
	wrongPort[9] = 54
	if _, ok := ipv4OnlyDNSNoData(wrongPort); ok {
		t.Fatal("non-DNS UDP traffic must not be handled")
	}
}
