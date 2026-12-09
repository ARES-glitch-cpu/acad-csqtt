package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/openlibrecommunity/olcrtc/mobile"
)

const defaultSocksPort = 10808

type logWriter struct {
	secrets []string
}

func (w logWriter) WriteLog(value string) {
	line := strings.TrimSpace(value)
	for _, secret := range w.secrets {
		if secret != "" {
			line = strings.ReplaceAll(line, secret, "[скрыто]")
		}
	}
	fmt.Println("OLCRTC " + line)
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
	port, err := envInt("OLCRTC_SOCKS_PORT", defaultSocksPort, 1024, 65535)
	if err != nil {
		return err
	}
	udpEnabled := os.Getenv("OLCRTC_UDP") != "0"

	mobile.SetLogWriter(logWriter{secrets: []string{key}})
	runtime := mobile.New()
	if err := runtime.SetProvider("mtslink"); err != nil {
		return err
	}
	if err := runtime.SetTransport("vp8channel"); err != nil {
		return err
	}
	if err := runtime.SetRoom(room); err != nil {
		return err
	}
	if err := runtime.SetKey(key); err != nil {
		return err
	}
	if err := runtime.SetDNS(dns); err != nil {
		return err
	}
	if err := runtime.SetSocksListenHost("127.0.0.1"); err != nil {
		return err
	}
	if err := runtime.SetSocksPort(port); err != nil {
		return err
	}
	if err := runtime.SetVP8Options(fps, batch); err != nil {
		return err
	}
	runtime.SetUDP(udpEnabled)

	if err := runtime.Start(); err != nil {
		return fmt.Errorf("start olcRTC: %w", err)
	}
	stopped := false
	stop := func() error {
		if stopped {
			return nil
		}
		stopped = true
		return runtime.Stop(10000)
	}
	defer stop()

	if err := runtime.WaitReady(90000); err != nil {
		return fmt.Errorf("MTS Link connection failed: %w", err)
	}
	fmt.Printf("MTS_READY SOCKS5=127.0.0.1:%d transport=vp8channel ice=%s\n", port, iceFromRoom(room))

	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		if strings.TrimSpace(scanner.Text()) == "STOP" {
			return stop()
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return stop()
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
