package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openlibrecommunity/olcrtc/mobile"
)

const defaultSocksPort = 10808

type logWriter struct {
	secrets []string
	mu      *sync.Mutex
}

func (w logWriter) WriteLog(value string) {
	line := strings.TrimSpace(value)
	for _, secret := range w.secrets {
		if secret != "" {
			line = strings.ReplaceAll(line, secret, "[скрыто]")
		}
	}
	w.mu.Lock()
	fmt.Println("OLCRTC " + line)
	w.mu.Unlock()
}

func envInt(name string, fallback, min, max int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < min || value > max {
		return 0, fmt.Errorf("invalid %s", name)
	}
	return value, nil
}

// batchForChannel shares the configured batch budget across independent
// runtimes. Without this split, four channels each publish a full batch and
// multiply the aggregate burst by four, even though all channels share the
// same mobile access link and service-side room capacity.
func batchForChannel(totalBatch, channelCount, channelIndex int) int {
	if totalBatch < 1 {
		totalBatch = 1
	}
	if channelCount < 1 {
		channelCount = 1
	}
	if channelIndex < 0 {
		channelIndex = 0
	}
	batch := totalBatch / channelCount
	if channelIndex < totalBatch%channelCount {
		batch++
	}
	if batch < 1 {
		batch = 1
	}
	return batch
}

const channelStartStagger = 350 * time.Millisecond

// channelStagger spaces independent WebRTC/KCP runtimes so they do not all
// negotiate or rejoin the same room in one burst.
func channelStagger(index int) time.Duration {
	if index < 2 {
		return 0
	}
	return time.Duration(index-1) * channelStartStagger
}

func channelRetryDelay(index int, backoff time.Duration) time.Duration {
	return backoff + channelStagger(index)
}

func waitRetry(stop <-chan struct{}, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-stop:
		return false
	case <-timer.C:
		return true
	}
}

type channelRuntime struct {
	index   int
	port    int
	runtime *mobile.Runtime
}

type channelEvent struct {
	index int
	ready bool
}

func parseSocksPorts(raw string, channels int) ([]int, error) {
	if raw == "" {
		if channels != 1 {
			return nil, errors.New("missing per-channel SOCKS ports")
		}
		port, err := envInt("OLCRTC_SOCKS_PORT", defaultSocksPort, 1024, 65535)
		if err != nil {
			return nil, err
		}
		return []int{port}, nil
	}
	parts := strings.Split(raw, ",")
	if len(parts) != channels {
		return nil, fmt.Errorf("expected %d SOCKS ports, got %d", channels, len(parts))
	}
	ports := make([]int, 0, channels)
	seen := make(map[int]bool, channels)
	for _, part := range parts {
		port, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || port < 1024 || port > 65535 || seen[port] {
			return nil, errors.New("invalid or duplicate per-channel SOCKS port")
		}
		seen[port] = true
		ports = append(ports, port)
	}
	return ports, nil
}

func configureChannel(port, fps, batch int, room, key, dns string, udpEnabled bool) (*mobile.Runtime, error) {
	rt := mobile.NewDesktop()
	if err := rt.SetProvider("mtslink"); err != nil {
		return nil, err
	}
	if err := rt.SetTransport("vp8channel"); err != nil {
		return nil, err
	}
	if err := rt.SetRoom(room); err != nil {
		return nil, err
	}
	if err := rt.SetKey(key); err != nil {
		return nil, err
	}
	if err := rt.SetDNS(dns); err != nil {
		return nil, err
	}
	if err := rt.SetSocksListenHost("127.0.0.1"); err != nil {
		return nil, err
	}
	if err := rt.SetSocksPort(port); err != nil {
		return nil, err
	}
	if err := rt.SetVP8Options(fps, batch); err != nil {
		return nil, err
	}
	rt.SetUDP(udpEnabled)
	return rt, nil
}

func sendChannelEvent(stop <-chan struct{}, events chan<- channelEvent, event channelEvent) bool {
	select {
	case events <- event:
		return true
	case <-stop:
		return false
	}
}

func runChannel(stop <-chan struct{}, events chan<- channelEvent, channel channelRuntime) {
	backoff := 2 * time.Second
	if delay := channelStagger(channel.index); delay > 0 {
		fmt.Printf("MTS_CHANNEL_STARTING channel=%d stagger=%s\n", channel.index, delay)
		if !waitRetry(stop, delay) {
			return
		}
	}
	for {
		select {
		case <-stop:
			_ = channel.runtime.Stop(10000)
			return
		default:
		}

		if err := channel.runtime.Start(); err != nil {
			fmt.Printf("MTS_CHANNEL_ERROR channel=%d start=%v\n", channel.index, err)
			if !waitRetry(stop, channelRetryDelay(channel.index, backoff)) {
				return
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		if err := channel.runtime.WaitReady(90000); err != nil {
			_ = channel.runtime.Stop(10000)
			fmt.Printf("MTS_CHANNEL_ERROR channel=%d readiness=%v\n", channel.index, err)
			if !waitRetry(stop, channelRetryDelay(channel.index, backoff)) {
				return
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}

		if !sendChannelEvent(stop, events, channelEvent{index: channel.index, ready: true}) {
			_ = channel.runtime.Stop(10000)
			return
		}
		ticker := time.NewTicker(time.Second)
		running := true
		probeFailures := 0
		nextProbe := time.Now() // probe as soon as the local SOCKS endpoint is ready
		for running {
			select {
			case <-stop:
				ticker.Stop()
				_ = channel.runtime.Stop(10000)
				return
			case <-ticker.C:
				running = channel.runtime.State() == "running"
				if !running || time.Now().Before(nextProbe) {
					continue
				}
				nextProbe = time.Now().Add(dataProbeInterval)
				result, probeErr := probeSocksDataPlane(channel.port)
				if probeErr != nil {
					probeFailures++
					fmt.Printf("MTS_DATAPLANE_PROBE channel=%d status=fail consecutive=%d error=%q\n",
						channel.index, probeFailures, probeErr.Error())
					if probeFailures >= dataProbeFailureRounds {
						fmt.Printf("MTS_DATAPLANE_STALLED channel=%d runtime_state=running consecutive_failures=%d action=rejoin\n",
							channel.index, probeFailures)
						if stopErr := channel.runtime.Stop(10000); stopErr != nil {
							fmt.Printf("MTS_DATAPLANE_RECOVERY channel=%d stop_error=%q\n", channel.index, stopErr.Error())
						}
						running = false
					}
					continue
				}
				probeFailures = 0
				backoff = 2 * time.Second
				fmt.Printf("MTS_DATAPLANE_PROBE channel=%d status=ok endpoint=%s rtt_ms=%d rx_bytes=%d\n",
					channel.index, result.endpoint, result.rtt.Milliseconds(), result.receivedBytes)
			}
		}
		ticker.Stop()
		if !sendChannelEvent(stop, events, channelEvent{index: channel.index, ready: false}) {
			return
		}
		fmt.Printf("MTS_RECONNECTING channel=%d session ended or data-plane stalled; rejoining room\n", channel.index)
		if !waitRetry(stop, channelRetryDelay(channel.index, backoff)) {
			return
		}
		backoff = min(backoff*2, 30*time.Second)
	}
}

func run() error {
	room := strings.TrimSpace(os.Getenv("OLCRTC_ROOM"))
	key := strings.TrimSpace(os.Getenv("OLCRTC_KEY"))
	if room == "" || len(key) != 64 {
		return errors.New("MTS Link profile is missing or invalid")
	}
	dns := strings.TrimSpace(os.Getenv("OLCRTC_DNS"))
	if dns == "" {
		dns = "8.8.8.8:53"
	}
	fps, err := envInt("OLCRTC_FPS", 30, 1, 120)
	if err != nil {
		return err
	}
	batch, err := envInt("OLCRTC_BATCH_SIZE", 64, 1, 4096)
	if err != nil {
		return err
	}
	channels, err := envInt("OLCRTC_CHANNELS", 1, 1, 4)
	if err != nil {
		return err
	}
	ports, err := parseSocksPorts(strings.TrimSpace(os.Getenv("OLCRTC_SOCKS_PORTS")), channels)
	if err != nil {
		return err
	}
	udpEnabled := os.Getenv("OLCRTC_UDP") != "0"
	networkProfile := strings.TrimSpace(os.Getenv("OLCRTC_NETWORK_PROFILE"))
	if networkProfile == "" {
		networkProfile = "stable"
	}
	fmt.Printf("MTS_NETWORK_PROFILE profile=%s effective_fps=%d aggregate_batch=%d channels=%d\n",
		networkProfile, fps, batch, channels)

	mobile.SetLogWriter(logWriter{
		secrets: []string{key, os.Getenv("OLCRTC_PROXY_USER"), os.Getenv("OLCRTC_PROXY_PASSWORD")},
		mu:      &sync.Mutex{},
	})

	runtimes := make([]channelRuntime, 0, channels)
	for i, port := range ports {
		channelBatch := batchForChannel(batch, channels, i)
		fmt.Printf("MTS_CHANNEL_CONFIG channel=%d fps=%d batch=%d aggregate_batch=%d channels=%d\n",
			i+1, fps, channelBatch, batch, channels)
		rt, err := configureChannel(port, fps, channelBatch, room, key, dns, udpEnabled)
		if err != nil {
			return fmt.Errorf("configure VP8Channel %d: %w", i+1, err)
		}
		runtimes = append(runtimes, channelRuntime{index: i + 1, port: port, runtime: rt})
	}

	stop := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			if strings.TrimSpace(scanner.Text()) == "STOP" {
				stopOnce.Do(func() { close(stop) })
				return
			}
		}
		stopOnce.Do(func() { close(stop) })
	}()

	events := make(chan channelEvent, channels*8)
	var wg sync.WaitGroup
	for _, channel := range runtimes {
		wg.Add(1)
		go func(channel channelRuntime) {
			defer wg.Done()
			runChannel(stop, events, channel)
		}(channel)
	}

	ready := make([]bool, channels)
	allReady := func() bool {
		for _, value := range ready {
			if !value {
				return false
			}
		}
		return true
	}
	announced := false
	portsText := make([]string, 0, len(runtimes))
	for _, channel := range runtimes {
		portsText = append(portsText, fmt.Sprintf("127.0.0.1:%d", channel.port))
	}

	for {
		select {
		case <-stop:
			for _, channel := range runtimes {
				_ = channel.runtime.Stop(10000)
			}
			wg.Wait()
			return nil
		case event := <-events:
			if event.index < 1 || event.index > len(ready) {
				continue
			}
			wasAllReady := allReady()
			ready[event.index-1] = event.ready
			nowAllReady := allReady()
			if event.ready {
				fmt.Printf("MTS_CHANNEL_READY channel=%d socks=127.0.0.1:%d ready=%d/%d\n",
					event.index, runtimes[event.index-1].port, countReady(ready), channels)
			} else {
				fmt.Printf("MTS_CHANNEL_DOWN channel=%d ready=%d/%d\n",
					event.index, countReady(ready), channels)
			}
			if !announced && nowAllReady {
				fmt.Printf("MTS_READY SOCKS5=%s transport=vp8channel ice=%s channels=%d\n",
					strings.Join(portsText, ","), iceFromRoom(room), channels)
				announced = true
			} else if announced && !wasAllReady && nowAllReady {
				fmt.Printf("MTS_CHANNELS_READY ready=%d channels=%d\n", countReady(ready), channels)
			}
		}
	}
}

func countReady(values []bool) int {
	count := 0
	for _, value := range values {
		if value {
			count++
		}
	}
	return count
}

func iceFromRoom(room string) string {
	switch {
	case strings.Contains(room, "ice=udp"):
		return "udp"
	case strings.Contains(room, "ice=both"):
		return "both"
	default:
		return "tcp"
	}
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "MTS_ERROR "+err.Error())
		os.Exit(1)
	}
}


const (
	dataProbeInterval       = 15 * time.Second
	dataProbeTimeout        = 7 * time.Second
	dataProbeFailureRounds  = 2
)

type dataProbeResult struct {
	endpoint      string
	rtt           time.Duration
	receivedBytes int64
}

type dataProbeAttempt struct {
	result dataProbeResult
	err    error
}

// probeSocksDataPlane verifies the actual application/data path through the
// same loopback SOCKS port used by applications, not just PeerConnection.State.
func probeSocksDataPlane(socksPort int) (dataProbeResult, error) {
	ctx, cancel := context.WithTimeout(context.Background(), dataProbeTimeout)
	defer cancel()

	endpoints := []string{
		"https://www.gstatic.com/generate_204",
		"https://cp.cloudflare.com/generate_204",
		"https://www.msftconnecttest.com/connecttest.txt",
	}
	results := make(chan dataProbeAttempt, len(endpoints))
	for _, endpoint := range endpoints {
		go func(endpoint string) {
			results <- probeEndpoint(ctx, socksPort, endpoint)
		}(endpoint)
	}

	failures := make([]string, 0, len(endpoints))
	for range endpoints {
		select {
		case attempt := <-results:
			if attempt.err == nil {
				cancel()
				return attempt.result, nil
			}
			failures = append(failures, attempt.result.endpoint+": "+attempt.err.Error())
		case <-ctx.Done():
			return dataProbeResult{}, fmt.Errorf("all HTTPS probes failed: %s", strings.Join(failures, "; "))
		}
	}
	return dataProbeResult{}, fmt.Errorf("no HTTPS probe endpoint succeeded: %s", strings.Join(failures, "; "))
}

func probeEndpoint(ctx context.Context, socksPort int, endpoint string) dataProbeAttempt {
	proxyAddress := net.JoinHostPort("127.0.0.1", strconv.Itoa(socksPort))
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _ string, address string) (net.Conn, error) {
			return socks5DialContext(ctx, proxyAddress, address)
		},
		TLSHandshakeTimeout:   4 * time.Second,
		ResponseHeaderTimeout: 4 * time.Second,
		DisableKeepAlives:     true,
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Transport: transport, Timeout: dataProbeTimeout}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return dataProbeAttempt{err: err}
	}
	request.Header.Set("Cache-Control", "no-cache, no-store")
	request.Header.Set("User-Agent", "OLCRTC-MTS-Link-HealthProbe/1.0")

	started := time.Now()
	response, err := client.Do(request)
	if err != nil {
		return dataProbeAttempt{result: dataProbeResult{endpoint: endpoint}, err: err}
	}
	defer response.Body.Close()
	received, bodyErr := io.Copy(io.Discard, io.LimitReader(response.Body, 1024))
	if bodyErr != nil {
		return dataProbeAttempt{result: dataProbeResult{endpoint: endpoint}, err: bodyErr}
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return dataProbeAttempt{
			result: dataProbeResult{endpoint: endpoint},
			err:    fmt.Errorf("HTTP status %d", response.StatusCode),
		}
	}
	return dataProbeAttempt{
		result: dataProbeResult{endpoint: response.Request.URL.Host, rtt: time.Since(started), receivedBytes: received},
	}
}

// socks5DialContext implements SOCKS5 CONNECT without authentication. It
// sends host names to the SOCKS server so DNS resolution follows the tunnel.
func socks5DialContext(ctx context.Context, proxyAddress, targetAddress string) (net.Conn, error) {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", proxyAddress)
	if err != nil {
		return nil, fmt.Errorf("connect local SOCKS5: %w", err)
	}
	fail := func(err error) (net.Conn, error) {
		_ = conn.Close()
		return nil, err
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := writeAll(conn, []byte{0x05, 0x01, 0x00}); err != nil {
		return fail(fmt.Errorf("SOCKS5 greeting: %w", err))
	}
	var method [2]byte
	if _, err := io.ReadFull(conn, method[:]); err != nil {
		return fail(fmt.Errorf("SOCKS5 method response: %w", err))
	}
	if method[0] != 0x05 || method[1] != 0x00 {
		return fail(fmt.Errorf("SOCKS5 requires unsupported authentication method %d", method[1]))
	}

	host, portText, err := net.SplitHostPort(targetAddress)
	if err != nil {
		return fail(fmt.Errorf("invalid SOCKS5 target %q: %w", targetAddress, err))
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return fail(fmt.Errorf("invalid SOCKS5 target port %q", portText))
	}
	request := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if ipv4 := ip.To4(); ipv4 != nil {
			request = append(request, 0x01)
			request = append(request, ipv4...)
		} else {
			request = append(request, 0x04)
			request = append(request, ip.To16()...)
		}
	} else {
		if len(host) == 0 || len(host) > 255 {
			return fail(fmt.Errorf("invalid SOCKS5 target hostname length"))
		}
		request = append(request, 0x03, byte(len(host)))
		request = append(request, []byte(host)...)
	}
	request = append(request, byte(port>>8), byte(port))
	if err := writeAll(conn, request); err != nil {
		return fail(fmt.Errorf("SOCKS5 CONNECT request: %w", err))
	}
	var reply [4]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return fail(fmt.Errorf("SOCKS5 CONNECT response: %w", err))
	}
	if reply[0] != 0x05 || reply[1] != 0x00 {
		return fail(fmt.Errorf("SOCKS5 CONNECT rejected with code %d", reply[1]))
	}
	var tailLength int
	switch reply[3] {
	case 0x01:
		tailLength = 6
	case 0x03:
		var length [1]byte
		if _, err := io.ReadFull(conn, length[:]); err != nil {
			return fail(fmt.Errorf("SOCKS5 bound address: %w", err))
		}
		tailLength = int(length[0]) + 2
	case 0x04:
		tailLength = 18
	default:
		return fail(fmt.Errorf("SOCKS5 returned unknown address type %d", reply[3]))
	}
	if _, err := io.CopyN(io.Discard, conn, int64(tailLength)); err != nil {
		return fail(fmt.Errorf("SOCKS5 bound address: %w", err))
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return fail(fmt.Errorf("clear SOCKS5 deadline: %w", err))
	}
	return conn, nil
}

func writeAll(writer io.Writer, value []byte) error {
	for len(value) > 0 {
		written, err := writer.Write(value)
		if err != nil {
			return err
		}
		if written == 0 {
			return io.ErrShortWrite
		}
		value = value[written:]
	}
	return nil
}
