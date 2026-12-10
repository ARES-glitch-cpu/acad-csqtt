package main

import (
	"bufio"
	"errors"
	"fmt"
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
		backoff = 2 * time.Second
		ticker := time.NewTicker(time.Second)
		running := true
		for running {
			select {
			case <-stop:
				ticker.Stop()
				_ = channel.runtime.Stop(10000)
				return
			case <-ticker.C:
				running = channel.runtime.State() == "running"
			}
		}
		ticker.Stop()
		if !sendChannelEvent(stop, events, channelEvent{index: channel.index, ready: false}) {
			return
		}
		fmt.Printf("MTS_RECONNECTING channel=%d session ended; rejoining room\n", channel.index)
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
	fmt.Printf("MTS_NETWORK_PROFILE profile=%s effective_fps=%d aggregate_batch=%d channels=%d\\n",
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
