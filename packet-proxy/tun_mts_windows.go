//go:build windows

package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/xjasonlyu/tun2socks/v2/engine"
)

const (
	mtsTunName = "CSQTT-MTS"
	mtsTunIP   = "198.18.0.1"
)

// runMTSProxyTUNMode starts the local MTS SOCKS/HTTP endpoints and routes the
// Windows IP stack through tun2socks -> local SOCKS5 -> olcRTC. The corporate
// HTTP proxy remains outside TUN so olcRTC's signaling/ICE sockets cannot
// loop back into their own tunnel.
func runMTSProxyTUNMode(
	ctx context.Context,
	cancel context.CancelFunc,
	upstreamSocks, socks, web, bypassIP, dns string,
	maxStreams int,
	controller *proxyController,
	profiles ...string,
) error {
	if err := requireElevated(); err != nil {
		return err
	}
	if err := recoverMtsTunStateOnlyIfOrphaned(); err != nil {
		return fmt.Errorf("не удалось очистить предыдущую TUN-сессию MTS: %w", err)
	}
	upstreams, err := parseMTSUpstreams(upstreamSocks)
	if err != nil {
		return err
	}
	for _, endpoint := range append(upstreams, socks, web) {
		if err := loopback(endpoint); err != nil {
			return err
		}
	}
	bypassIPs, err := parseBypassIPs(bypassIP)
	if err != nil {
		return fmt.Errorf("корпоративный прокси должен быть исключён из TUN: %w", err)
	}
	dnsServers, err := parseDNSServers(dns)
	if err != nil {
		return err
	}
	if maxStreams < 1 || maxStreams > 2048 {
		return errors.New("лимит одновременных потоков должен быть от 1 до 2048")
	}
	if err := requireWintunDLL(); err != nil {
		return err
	}
	profile := "stable"
	if len(profiles) > 0 && profiles[0] != "" {
		profile = profiles[0]
	}
	pool := newMTSUpstreamPool(upstreams)
	streamGate := newAdaptiveStreamGate(maxStreams, profile)

	// TUN and the Windows system-proxy registry setting are mutually exclusive.
	if err := controller.setEnabled(false); err != nil {
		return fmt.Errorf("не удалось отключить системный прокси перед TUN: %w", err)
	}
	baseDial := withAdaptiveStreamGate(pool.dial, streamGate)
	err = runProxies(
		ctx,
		cancel,
		socks,
		web,
		baseDial,
		controller,
		"MTS_PROXY_LISTENING",
		pool.udpAssociate,
	)
	if err != nil {
		return err
	}

	// The tun2socks engine uses the helper's own loopback SOCKS listener. This
	// keeps stream limits, counters, TCP and UDP relay handling on one path.
	engine.Insert(&engine.Key{
		MTU:      tunMTU,
		Proxy:    "socks5://" + socks,
		Device:   "tun://" + mtsTunName,
		LogLevel: "error",
	})
	engine.Start()
	engineStarted := true
	defer func() {
		if engineStarted {
			engine.Stop()
		}
	}()

	iface, err := waitForInterface(mtsTunName, 15*time.Second)
	if err != nil {
		return fmt.Errorf("Windows не зарегистрировала Wintun для MTS Link: %w", err)
	}

	bypassRoutes, err := buildMTSBypassRoutes(bypassIPs)
	if err != nil {
		return fmt.Errorf("не удалось подготовить физические маршруты обхода MTS TUN: %w", err)
	}

	state := tunRecoveryState{
		InterfaceName:  iface.Name,
		InterfaceIndex: iface.Index,
		BypassRoutes:   bypassRoutes,
		DNSIPs:         dnsServers,
		HelperPID:      uint32(os.Getpid()),
	}
	stateFile, err := writeMtsTunRecoveryState(state)
	if err != nil {
		return err
	}
	cleanupNeeded := true
	defer func() {
		if cleanupNeeded {
			if cleanupErr := cleanupTunState(state, stateFile); cleanupErr != nil {
				fmt.Fprintln(os.Stderr, "MTS TUN cleanup warning:", cleanupErr)
			}
		}
	}()

	if err := runNetsh("interface", "ipv4", "set", "address",
		"name="+iface.Name, "source=static", "address="+mtsTunIP,
		"mask=255.255.255.255", "gateway=none", "store=active"); err != nil {
		return fmt.Errorf("не удалось назначить IPv4 для MTS TUN: %w", err)
	}
	if err := setTunDNS(iface.Name, dnsServers); err != nil {
		return fmt.Errorf("не удалось настроить DNS MTS TUN: %w", err)
	}
	if err := runNetsh("interface", "ipv4", "set", "interface", "interface="+iface.Name, "metric=1"); err != nil {
		return err
	}

	// Capture IPv6 too: the MTS carrier is IPv4/ICE-TCP here, so IPv6 packets
	// are kept inside the virtual adapter instead of silently bypassing TUN.
	if err := runNetsh("interface", "ipv6", "add", "address", "interface="+iface.Name, "address=fd73:6373:7174::2", "store=active"); err != nil {
		return err
	}
	for _, prefix := range []string{"::/1", "8000::/1"} {
		if err := runNetsh("interface", "ipv6", "add", "route", prefix, iface.Name, "metric=1", "store=active"); err != nil {
			return err
		}
	}
	if err := runNetsh("interface", "ipv6", "set", "interface", "interface="+iface.Name, "metric=1", "store=active"); err != nil {
		return err
	}

	// Pin the corporate proxy to its original physical gateway before adding
	// the default routes through Wintun. This avoids a route-to-self loop.
	for _, route := range bypassRoutes {
		if !route.AddRoute {
			continue
		}
		gateway := route.Gateway
		if gateway == "" {
			gateway = "0.0.0.0"
		}
		mask := route.Mask
		if mask == "" {
			mask = "255.255.255.255"
		}
		if err := runRoute("ADD", route.IP, "MASK", mask,
			gateway, "METRIC", "1", "IF", strconv.Itoa(route.InterfaceIndex)); err != nil {
			return fmt.Errorf("не удалось закрепить маршрут %s/%s вне TUN: %w", route.IP, mask, err)
		}
	}

	if err := runRoute("ADD", "0.0.0.0", "MASK", "128.0.0.0",
		"0.0.0.0", "METRIC", "1", "IF", strconv.Itoa(iface.Index)); err != nil {
		return fmt.Errorf("не удалось добавить первый маршрут MTS TUN: %w", err)
	}
	if err := runRoute("ADD", "128.0.0.0", "MASK", "128.0.0.0",
		"0.0.0.0", "METRIC", "1", "IF", strconv.Itoa(iface.Index)); err != nil {
		return fmt.Errorf("не удалось добавить второй маршрут MTS TUN: %w", err)
	}
	for _, server := range dnsServers {
		if bypassIPContains(bypassIPs, server) {
			continue
		}
		if err := runRoute("ADD", server, "MASK", "255.255.255.255",
			"0.0.0.0", "METRIC", "1", "IF", strconv.Itoa(iface.Index)); err != nil {
			return fmt.Errorf("не удалось направить DNS %s в MTS TUN: %w", server, err)
		}
	}

	go reportMTSStats(ctx, pool, streamGate)
	activeStreams, streamLimit, streamCeiling, waitingStreams := streamGate.snapshot()
	fmt.Printf("MTS_TUN_READY interface=%s socks=%s dns=%s bypass=%s private_bypass=%s max_streams=%d profile=%s adaptive_limit=%d waiting=%d\n",
		iface.Name, socks, strings.Join(dnsServers, ","), strings.Join(bypassIPStrings(bypassIPs), ","),
		strings.Join(mtsPrivateBypassPrefixStrings(), ","), maxStreams, profile, streamLimit, waitingStreams)
	fmt.Printf("MTS_STREAM_POLICY profile=%s active=%d limit=%d ceiling=%d waiting=%d\n",
		profile, activeStreams, streamLimit, streamCeiling, waitingStreams)

	watchdogErr := make(chan error, 1)
	go watchMTSLocalServices(ctx, iface.Name, socks, watchdogErr)
	select {
	case <-ctx.Done():
	case watchdogFailure := <-watchdogErr:
		cancel()
		return fmt.Errorf("MTS TUN watchdog: %w", watchdogFailure)
	}

	// Remove routes and reset the adapter while it is still present. Then stop
	// the userspace stack, which closes the Wintun device.
	if err := cleanupTunState(state, stateFile); err != nil {
		return fmt.Errorf("ошибка восстановления сетевых настроек после MTS TUN: %w", err)
	}
	cleanupNeeded = false
	engine.Stop()
	engineStarted = false
	fmt.Println("MTS_TUN_STOPPED")
	return nil
}


// Throne's default TUN policy keeps RFC1918, link-local and multicast traffic
// outside the tunnel. MTS egress is internet-only, so private LAN destinations
// must use the physical adapter instead of being sent to the remote SOCKS peer.
func mtsPrivateBypassPrefixes() []netip.Prefix {
	return []netip.Prefix{
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("224.0.0.0/4"),
	}
}

func mtsPrivateBypassPrefixStrings() []string {
	prefixes := mtsPrivateBypassPrefixes()
	out := make([]string, 0, len(prefixes))
	for _, prefix := range prefixes {
		out = append(out, prefix.String())
	}
	return out
}

func buildMTSBypassRoutes(proxyIPs []netip.Addr) ([]tunBypassRoute, error) {
	routes := make([]tunBypassRoute, 0, len(proxyIPs)+len(mtsPrivateBypassPrefixes()))
	seen := make(map[netip.Prefix]bool)

	// Exact proxy /32 routes retain the route Windows already uses to reach
	// the corporate proxy, including a more-specific LAN gateway route.
	for _, address := range proxyIPs {
		prefix := netip.PrefixFrom(address, 32).Masked()
		if seen[prefix] {
			continue
		}
		seen[prefix] = true
		physical, err := findBestIPv4Route(address)
		if err != nil {
			return nil, fmt.Errorf("не найден физический маршрут к корпоративному прокси %s: %w", address, err)
		}
		routes = append(routes, tunBypassRoute{
			IP: prefix.Addr().String(),
			Mask: routeMaskString(prefix),
			Gateway: physical.Gateway,
			InterfaceIndex: physical.InterfaceIndex,
			AddRoute: physical.PrefixLength < 32,
		})
	}

	// For broad private ranges, use an exact physical route if one already
	// exists. Otherwise install the range through the physical default gateway.
	// More-specific LAN routes remain preferred by Windows over this fallback.
	for _, prefix := range mtsPrivateBypassPrefixes() {
		prefix = prefix.Masked()
		if seen[prefix] {
			continue
		}
		seen[prefix] = true
		physical, err := findBestIPv4Route(prefix.Addr())
		if err != nil {
			return nil, fmt.Errorf("не найден физический маршрут для %s: %w", prefix, err)
		}
		addRoute := physical.Prefix != prefix
		if addRoute {
			physical, err = findDefaultIPv4Route()
			if err != nil {
				return nil, fmt.Errorf("не найден физический default route для обхода %s: %w", prefix, err)
			}
		}
		routes = append(routes, tunBypassRoute{
			IP: prefix.Addr().String(),
			Mask: routeMaskString(prefix),
			Gateway: physical.Gateway,
			InterfaceIndex: physical.InterfaceIndex,
			AddRoute: addRoute,
		})
	}
	return routes, nil
}

func requireWintunDLL() error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("не удалось определить путь packet-proxy.exe для проверки Wintun: %w", err)
	}
	path := filepath.Join(filepath.Dir(executable), "wintun.dll")
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return fmt.Errorf("не найдена официальная Wintun DLL рядом с packet-proxy.exe: %s. Распакуйте полный архив CSQTT-MTS или положите официальный AMD64 wintun.dll в эту папку", path)
	}
	return nil
}

func bypassIPStrings(values []netip.Addr) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, value.String())
	}
	return out
}

func mtsTunStatePath() (string, error) {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		var err error
		base, err = os.UserConfigDir()
		if err != nil {
			return "", err
		}
	}
	directory := filepath.Join(base, "CSQTT-MTS")
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", err
	}
	return filepath.Join(directory, "tun-state.json"), nil
}

func writeMtsTunRecoveryState(state tunRecoveryState) (string, error) {
	path, err := mtsTunStatePath()
	if err != nil {
		return "", err
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return "", err
	}
	temp := path + ".tmp"
	if err := os.WriteFile(temp, data, 0600); err != nil {
		return "", err
	}
	if err := os.Rename(temp, path); err != nil {
		_ = os.Remove(temp)
		return "", err
	}
	return path, nil
}

func recoverMtsTunState() (bool, error) {
	path, err := mtsTunStatePath()
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var state tunRecoveryState
	if err := json.Unmarshal(data, &state); err != nil {
		return false, fmt.Errorf("повреждён файл восстановления MTS TUN: %w", err)
	}
	if state.HelperPID != 0 && processIsRunning(state.HelperPID) {
		return false, nil
	}
	if err := cleanupTunState(state, path); err != nil {
		return false, err
	}
	return true, nil
}

func recoverMtsTunStateOnlyIfOrphaned() error {
	recovered, err := recoverMtsTunState()
	if err != nil || recovered {
		return err
	}
	path, pathErr := mtsTunStatePath()
	if pathErr != nil {
		return pathErr
	}
	data, readErr := os.ReadFile(path)
	if errors.Is(readErr, os.ErrNotExist) {
		return nil
	}
	if readErr != nil {
		return readErr
	}
	var state tunRecoveryState
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	if state.HelperPID != 0 && processIsRunning(state.HelperPID) {
		return errors.New("обнаружен другой активный MTS TUN-сеанс")
	}
	return nil
}


// watchMTSLocalServices is a fail-safe watchdog, not an internet reachability
// probe: it checks that the Wintun adapter still exists and that the local
// SOCKS listener is accepting SOCKS5 handshakes. Three consecutive local
// failures stop this helper so the deferred route cleanup can restore Windows
// networking instead of leaving a broken default route in place.
func watchMTSLocalServices(ctx context.Context, interfaceName, socks string, failures chan<- error) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	consecutiveFailures := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := net.InterfaceByName(interfaceName); err != nil {
				select {
				case failures <- fmt.Errorf("Wintun interface %q disappeared: %w", interfaceName, err):
				default:
				}
				return
			}
			if err := probeMTSLocalSOCKS(socks); err != nil {
				consecutiveFailures++
				if consecutiveFailures >= 3 {
					select {
					case failures <- fmt.Errorf("local SOCKS listener failed %d consecutive health checks: %w", consecutiveFailures, err):
					default:
					}
					return
				}
				continue
			}
			consecutiveFailures = 0
		}
	}
}

func probeMTSLocalSOCKS(address string) error {
	conn, err := net.DialTimeout("tcp4", address, 750*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(750 * time.Millisecond)); err != nil {
		return err
	}
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		return err
	}
	var reply [2]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil {
		return err
	}
	if reply != [2]byte{5, 0} {
		return fmt.Errorf("unexpected SOCKS5 greeting reply %v", reply)
	}
	return nil
}
