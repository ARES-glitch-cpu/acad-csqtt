package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/openlibrecommunity/olcrtc/mobile"
)

const defaultSocksPort = 10808

type logWriter struct { secrets []string }

func (w logWriter) WriteLog(value string) {
	line := strings.TrimSpace(value)
	for _, secret := range w.secrets {
		if secret != "" { line = strings.ReplaceAll(line, secret, "[скрыто]") }
	}
	fmt.Println("OLCRTC " + line)
}

func envInt(name string, fallback, min, max int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" { return fallback, nil }
	value, err := strconv.Atoi(raw)
	if err != nil || value < min || value > max { return 0, fmt.Errorf("invalid %s", name) }
	return value, nil
}

func waitRetry(stop <-chan struct{}, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select { case <-stop: return false; case <-timer.C: return true }
}

func run() error {
	room := strings.TrimSpace(os.Getenv("OLCRTC_ROOM"))
	key := strings.TrimSpace(os.Getenv("OLCRTC_KEY"))
	if room == "" || len(key) != 64 { return errors.New("MTS Link profile is missing or invalid") }
	dns := strings.TrimSpace(os.Getenv("OLCRTC_DNS"))
	if dns == "" { dns = "8.8.8.8:53" }
	fps, err := envInt("OLCRTC_FPS", 30, 1, 120); if err != nil { return err }
	batch, err := envInt("OLCRTC_BATCH_SIZE", 64, 1, 4096); if err != nil { return err }
	port, err := envInt("OLCRTC_SOCKS_PORT", defaultSocksPort, 1024, 65535); if err != nil { return err }
	udpEnabled := os.Getenv("OLCRTC_UDP") != "0"

	mobile.SetLogWriter(logWriter{secrets: []string{key, os.Getenv("OLCRTC_PROXY_USER"), os.Getenv("OLCRTC_PROXY_PASSWORD")}})
	rt := mobile.NewDesktop()
	if err := rt.SetProvider("mtslink"); err != nil { return err }
	if err := rt.SetTransport("vp8channel"); err != nil { return err }
	if err := rt.SetRoom(room); err != nil { return err }
	if err := rt.SetKey(key); err != nil { return err }
	if err := rt.SetDNS(dns); err != nil { return err }
	if err := rt.SetSocksListenHost("127.0.0.1"); err != nil { return err }
	if err := rt.SetSocksPort(port); err != nil { return err }
	if err := rt.SetVP8Options(fps, batch); err != nil { return err }
	rt.SetUDP(udpEnabled)

	stop := make(chan struct{})
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() { if strings.TrimSpace(scanner.Text()) == "STOP" { break } }
		close(stop)
	}()
	stopped := false
	defer func() { if !stopped { _ = rt.Stop(10000) } }()

	backoff := 2 * time.Second
	for {
		select { case <-stop: stopped = true; return rt.Stop(10000); default: }
		if err := rt.Start(); err != nil {
			fmt.Println("MTS_RECONNECTING start failed; retrying:", err)
			if !waitRetry(stop, backoff) { stopped = true; return rt.Stop(10000) }
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		if err := rt.WaitReady(90000); err != nil {
			fmt.Println("MTS_RECONNECTING room is not ready; retrying:", err)
			_ = rt.Stop(10000)
			if !waitRetry(stop, backoff) { stopped = true; return rt.Stop(10000) }
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		fmt.Printf("MTS_READY SOCKS5=127.0.0.1:%d transport=vp8channel ice=%s\n", port, iceFromRoom(room))
		backoff = 2 * time.Second
		ticker := time.NewTicker(time.Second)
		connected := true
		for connected {
			select {
			case <-stop:
				ticker.Stop()
				stopped = true
				return rt.Stop(10000)
			case <-ticker.C:
				connected = rt.State() == "running"
			}
		}
		ticker.Stop()
		fmt.Println("MTS_RECONNECTING room session ended; rejoining the same room")
		if !waitRetry(stop, backoff) { stopped = true; return rt.Stop(10000) }
	}
}

func iceFromRoom(room string) string {
	switch {
	case strings.Contains(room, "ice=udp"): return "udp"
	case strings.Contains(room, "ice=both"): return "both"
	default: return "tcp"
	}
}

func main() {
	if err := run(); err != nil { fmt.Fprintln(os.Stderr, "MTS_ERROR "+err.Error()); os.Exit(1) }
}
