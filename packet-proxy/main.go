// CSQTT local TCP proxies over a user-space IP stack. No OS adapter or routes.
package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/tun/netstack"
)

type dialer func(context.Context, string, string) (net.Conn, error)
type udpAssociationFactory func(context.Context) (net.Conn, net.Conn, error)

var bypassUpdates = make(chan netip.Addr, 128)

type trafficCounters struct {
	active   atomic.Int64
	upload   atomic.Uint64
	download atomic.Uint64
}

var mtsTraffic trafficCounters


func main() {
	core := flag.String("core", "127.0.0.1:9000", "Local CSQTT packet socket")
	ip := flag.String("ip", "", "IPv4 assigned by TUNCONF")
	dns := flag.String("dns", "1.1.1.1", "Tunnel DNS IPv4, comma separated")
	socks := flag.String("socks", "127.0.0.1:1080", "SOCKS5 listener")
	web := flag.String("http", "127.0.0.1:8080", "HTTP proxy listener")
	mode := flag.String("mode", "proxy", "proxy, tun, or mts-proxy")
	upstreamSocks := flag.String("upstream-socks", "", "Loopback SOCKS5 server used by MTS Link proxy mode")
	maxStreams := flag.Int("max-streams", 32, "Maximum simultaneous MTS Link TCP streams (1-2048)")
	networkProfile := flag.String("network-profile", "stable", "MTS Link stream admission profile: stable, balanced, or performance")
	bypass := flag.String("bypass-ip", "", "Physical IPv4 destinations outside TUN")
	parent := flag.Int("parent-pid", 0, "Parent GUI process")
	systemProxy := flag.Bool("system-proxy", false, "Set Windows system proxy after readiness")
	recoverTUN := flag.Bool("recover-tun", false, "Recover an interrupted TUN session")
	recoverMTSTUN := flag.Bool("recover-mts-tun", false, "Recover an interrupted MTS Link TUN session")
	tunUDS := flag.String("tun-uds", "", "Linux abstract Unix socket for passing the TUN file descriptor")
	recoverProxy := flag.Bool("recover-proxy", false, "Restore an orphaned Windows proxy")
	flag.Parse()
	if *recoverProxy {
		if err := recoverProxyState(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *recoverTUN {
		if _, err := recoverTunState(); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *recoverMTSTUN {
		if _, err := recoverMtsTunState(); err != nil {
			log.Fatal(err)
		}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	controller := newProxyController(*web, *systemProxy)
	defer controller.restore()
	go watchCommands(cancel, controller)
	go watchParentProcess(uint32(*parent), cancel)
	var err error
	if *mode == "mts-proxy" {
		if *maxStreams < 1 || *maxStreams > 2048 {
			err = fmt.Errorf("--max-streams must be between 1 and 2048")
		} else if !validMTSNetworkProfile(*networkProfile) {
			err = fmt.Errorf("--network-profile must be stable, balanced, or performance")
		} else {
			err = runMTSProxyMode(ctx, cancel, *upstreamSocks, *socks, *web, *maxStreams, controller, *networkProfile)
		}
	} else if *mode == "mts-tun" {
		if *maxStreams < 1 || *maxStreams > 2048 {
			err = fmt.Errorf("--max-streams must be between 1 and 2048")
		} else if !validMTSNetworkProfile(*networkProfile) {
			err = fmt.Errorf("--network-profile must be stable, balanced, or performance")
		} else {
			err = runMTSProxyTUNMode(ctx, cancel, *upstreamSocks, *socks, *web, *bypass, *dns, *maxStreams, controller, *networkProfile)
		}
	} else {
		ready := func(dial dialer) error { return runProxies(ctx, cancel, *socks, *web, dial, controller, "PROXY_READY", nil) }
		if *mode == "tun" {
			err = runTunMode(ctx, *core, *ip, *dns, *bypass, *tunUDS, *parent, func() error {
				d := &net.Dialer{Timeout: 25 * time.Second}
				return ready(d.DialContext)
			})
		} else if *mode == "proxy" {
			err = runProxyMode(ctx, cancel, core, ip, dns, socks, web, ready)
		} else {
			err = fmt.Errorf("unknown mode %q", *mode)
		}
	}
	if err != nil {
		log.Print(err)
		controller.restore()
		os.Exit(1)
	}
}



// runMTSProxyMode keeps the helper process alive after its listeners are ready.
// runProxies intentionally returns after startup because the regular CSQTT
// TUN modes continue their own lifecycle loop. The standalone MTS proxy mode
// has no such outer loop, so it must wait here until STOP or parent exit.
func runMTSProxyMode(ctx context.Context, cancel context.CancelFunc, upstreamSocks, socks, web string, maxStreams int, controller *proxyController, profiles ...string) error {
	profile := "stable"
	if len(profiles) > 0 && profiles[0] != "" {
		profile = profiles[0]
	}
	upstreams, err := parseMTSUpstreams(upstreamSocks)
	if err != nil {
		return err
	}
	mtsNetworkProfile = profile
	pool := newMTSUpstreamPool(upstreams)
	streamGate := newAdaptiveStreamGate(maxStreams, profile)
	baseDial := withAdaptiveStreamGate(pool.dial, streamGate)
	err = runProxies(
		ctx,
		cancel,
		socks,
		web,
		baseDial,
		controller,
		"MTS_PROXY_READY",
		pool.udpAssociate,
	)
	if err != nil {
		return err
	}
	go reportMTSStats(ctx, pool, streamGate)
	active, limit, ceiling, waiting := streamGate.snapshot()
	fmt.Printf("MTS_STREAM_POLICY profile=%s active=%d limit=%d ceiling=%d waiting=%d\n", profile, active, limit, ceiling, waiting)
	<-ctx.Done()
	return nil
}

func parseMTSUpstreams(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, errors.New("MTS Link: no upstream VP8Channel SOCKS endpoints were supplied")
	}
	parts := strings.Split(raw, ",")
	if len(parts) < 1 || len(parts) > 4 {
		return nil, errors.New("MTS Link: upstream VP8Channel count must be between 1 and 4")
	}
	endpoints := make([]string, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		endpoint := strings.TrimSpace(part)
		if err := loopback(endpoint); err != nil {
			return nil, err
		}
		if seen[endpoint] {
			return nil, fmt.Errorf("MTS Link: duplicate upstream SOCKS endpoint %s", endpoint)
		}
		seen[endpoint] = true
		endpoints = append(endpoints, endpoint)
	}
	return endpoints, nil
}

var mtsNetworkProfile = "stable"

func validMTSNetworkProfile(profile string) bool {
	switch profile {
	case "stable", "balanced", "performance":
		return true
	default:
		return false
	}
}

const (
	mtsEndpointDialTimeout       = 8 * time.Second
	mtsEndpointCooldown          = 2 * time.Second
	mtsEndpointMaxCooldown       = 15 * time.Second
	mtsEndpointRecoverySuccesses = 3
	mtsEndpointRecoveryProbeDelay = time.Second
	mtsEndpointRecoveryPenalty   = 8
	mtsEndpointHedgeDelay         = 1500 * time.Millisecond
	mtsEndpointMaxParallelDials   = 2
	mtsMaxConcurrentUpstreamOpens      = 12
)

type mtsEndpointHealth struct {
	active      int
	pending     int
	failures    int
	successes   int
	openUntil   time.Time
	lastConnect time.Duration
}

type mtsUpstreamPool struct {
	endpoints    []string
	mu           sync.Mutex
	health       []mtsEndpointHealth
	next         int
	upstreamOpenSlots chan struct{}
	openWaiting  atomic.Int64
}

func newMTSUpstreamPool(endpoints []string) *mtsUpstreamPool {
	return &mtsUpstreamPool{
		endpoints:    append([]string(nil), endpoints...),
		health:       make([]mtsEndpointHealth, len(endpoints)),
		upstreamOpenSlots: make(chan struct{}, mtsMaxConcurrentUpstreamOpens),
	}
}

// acquireUpstreamOpenSlot bounds new upstream SOCKS handshakes for both TCP
// CONNECT and UDP ASSOCIATE. Established tunnels and UDP relays keep flowing;
// excess opens wait locally rather than flooding smux/KCP with control frames.
func (p *mtsUpstreamPool) acquireUpstreamOpenSlot(ctx context.Context) (func(), error) {
	p.openWaiting.Add(1)
	select {
	case p.upstreamOpenSlots <- struct{}{}:
		p.openWaiting.Add(-1)
		var once sync.Once
		return func() {
			once.Do(func() { <-p.upstreamOpenSlots })
		}, nil
	case <-ctx.Done():
		p.openWaiting.Add(-1)
		return nil, ctx.Err()
	}
}

// pickEndpoint prefers a channel with fewer live tunnels and skips channels
// whose local SOCKS/KCP path has recently failed. If every channel is cooling
// down, it probes the one whose cooldown expires first.
func (p *mtsUpstreamPool) pickEndpoint(excluded map[int]bool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.endpoints) == 0 {
		return -1
	}
	if len(p.health) != len(p.endpoints) {
		p.health = make([]mtsEndpointHealth, len(p.endpoints))
	}

	now := time.Now()
	best, bestActive, bestDistance := -1, int(^uint(0)>>1), len(p.endpoints)+1
	for i, state := range p.health {
		if excluded[i] || state.openUntil.After(now) {
			continue
		}
		distance := (i - p.next + len(p.endpoints)) % len(p.endpoints)
		if state.active < bestActive || (state.active == bestActive && distance < bestDistance) {
			best, bestActive, bestDistance = i, state.active, distance
		}
	}
	if best < 0 {
		// All remaining paths are cooling down. Make one half-open probe
		// against the earliest one rather than waiting for every timer.
		var earliest time.Time
		for i, state := range p.health {
			if excluded[i] {
				continue
			}
			if best < 0 || state.openUntil.Before(earliest) {
				best, earliest = i, state.openUntil
			}
		}
	}
	if best >= 0 {
		p.next = (best + 1) % len(p.endpoints)
	}
	return best
}

// reserveEndpoint selects and reserves a channel atomically. Pending SOCKS
// handshakes count as load, so a burst of new connections cannot all choose
// the same idle-looking channel. A recovering endpoint is eligible for one
// half-open probe at a time and carries a penalty until it proves healthy.
func (p *mtsUpstreamPool) reserveEndpoint(excluded map[int]bool) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.endpoints) == 0 {
		return -1
	}
	if len(p.health) != len(p.endpoints) {
		p.health = make([]mtsEndpointHealth, len(p.endpoints))
	}

	now := time.Now()
	best, bestScore, bestDistance := -1, int(^uint(0)>>1), len(p.endpoints)+1
	for i, state := range p.health {
		if excluded[i] || state.openUntil.After(now) {
			continue
		}
		if state.failures > 0 && state.pending > 0 {
			continue
		}
		// One additional active/pending tunnel is a much larger penalty
		// than ordinary RTT variation. Among equally loaded channels, prefer
		// the one whose recent SOCKS handshake completed faster.
		score := (state.active + state.pending) * 1000
		if state.lastConnect > 0 {
			score += min(int(state.lastConnect/(100*time.Millisecond)), 999)
		}
		if state.failures > 0 {
			score += mtsEndpointRecoveryPenalty * 1000
		}
		distance := (i - p.next + len(p.endpoints)) % len(p.endpoints)
		if score < bestScore || (score == bestScore && distance < bestDistance) {
			best, bestScore, bestDistance = i, score, distance
		}
	}
	if best < 0 {
		return -1
	}
	p.health[best].pending++
	p.next = (best + 1) % len(p.endpoints)
	return best
}

// reserveEndpointWhenReady waits for the earliest circuit-breaker window
// instead of failing new SOCKS requests while every channel is cooling down.
// A recovering endpoint is still limited to one half-open probe at a time.
func (p *mtsUpstreamPool) reserveEndpointWhenReady(ctx context.Context, excluded map[int]bool) (int, error) {
	for {
		if err := ctx.Err(); err != nil {
			return -1, err
		}
		if index := p.reserveEndpoint(excluded); index >= 0 {
			return index, nil
		}

		p.mu.Lock()
		now := time.Now()
		found := false
		wait := time.Duration(0)
		for index, state := range p.health {
			if excluded[index] {
				continue
			}
			found = true
			candidate := time.Duration(0)
			switch {
			case state.openUntil.After(now):
				candidate = time.Until(state.openUntil)
			case state.failures > 0 && state.pending > 0:
				// A half-open probe is already in flight. Poll slowly enough
				// to avoid a spin, then observe its success or next cooldown.
				candidate = 500 * time.Millisecond
			default:
				// No eligible channel should normally reach this branch; a
				// short recheck handles a concurrent reservation safely.
				candidate = 250 * time.Millisecond
			}
			if wait == 0 || candidate < wait {
				wait = candidate
			}
		}
		p.mu.Unlock()

		if !found {
			return -1, nil // every endpoint was already attempted by this request
		}
		if wait < 100*time.Millisecond {
			wait = 100 * time.Millisecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return -1, ctx.Err()
		case <-timer.C:
		}
	}
}

func (p *mtsUpstreamPool) releasePending(index int) {
	p.mu.Lock()
	if index >= 0 && index < len(p.health) && p.health[index].pending > 0 {
		p.health[index].pending--
	}
	p.mu.Unlock()
}

func (p *mtsUpstreamPool) markAttemptConnected(index int, elapsed time.Duration) {
	p.mu.Lock()
	if index < 0 || index >= len(p.health) {
		p.mu.Unlock()
		return
	}
	state := &p.health[index]
	if state.pending > 0 {
		state.pending--
	}
	state.active++
	if elapsed > 0 {
		state.lastConnect = elapsed
	}
	recovered := false
	if state.failures > 0 {
		state.successes++
		if state.successes >= mtsEndpointRecoverySuccesses {
			state.failures = 0
			state.successes = 0
			state.openUntil = time.Time{}
			recovered = true
		} else {
			// Space half-open probes apart; one successful dial is not enough
			// evidence to send the full workload back to a recently bad path.
			state.openUntil = time.Now().Add(mtsEndpointRecoveryProbeDelay)
		}
	} else {
		state.successes = 0
		state.openUntil = time.Time{}
	}
	p.mu.Unlock()
	if recovered {
		log.Printf("MTS Link VP8Channel %d recovered after %d successful probes; returning it to the healthy pool",
			index+1, mtsEndpointRecoverySuccesses)
	}
}

func (p *mtsUpstreamPool) markAttemptFailed(index int, cause error, elapsed time.Duration) {
	p.mu.Lock()
	if index < 0 || index >= len(p.health) {
		p.mu.Unlock()
		return
	}
	state := &p.health[index]
	if state.pending > 0 {
		state.pending--
	}
	state.failures++
	state.successes = 0
	if elapsed > 0 {
		state.lastConnect = elapsed
	}
	shift := state.failures - 1
	if shift > 4 {
		shift = 4
	}
	cooldown := mtsEndpointCooldown * time.Duration(1<<shift)
	if cooldown > mtsEndpointMaxCooldown {
		cooldown = mtsEndpointMaxCooldown
	}
	state.openUntil = time.Now().Add(cooldown)
	failures := state.failures
	p.mu.Unlock()
	log.Printf("MTS Link VP8Channel %d temporarily deprioritized for %s after transport failure (%d consecutive): %v",
		index+1, cooldown, failures, cause)
}

func (p *mtsUpstreamPool) markConnected(index int) {
	p.markConnectedLatency(index, 0)
}

func (p *mtsUpstreamPool) markConnectedLatency(index int, elapsed time.Duration) {
	p.mu.Lock()
	if index < 0 || index >= len(p.health) {
		p.mu.Unlock()
		return
	}
	state := &p.health[index]
	state.active++
	state.openUntil = time.Time{}
	if elapsed > 0 {
		state.lastConnect = elapsed
	}
	recovered := false
	if state.failures > 0 {
		state.successes++
		if state.successes >= mtsEndpointRecoverySuccesses {
			state.failures = 0
			state.successes = 0
			recovered = true
		}
	} else {
		state.successes = 0
	}
	p.mu.Unlock()
	if recovered {
		log.Printf("MTS Link VP8Channel %d recovered after %d successful connections; returning it to the healthy pool",
			index+1, mtsEndpointRecoverySuccesses)
	}
}

func (p *mtsUpstreamPool) markReleased(index int) {
	p.mu.Lock()
	if index >= 0 && index < len(p.health) && p.health[index].active > 0 {
		p.health[index].active--
	}
	p.mu.Unlock()
}

func (p *mtsUpstreamPool) markFailed(index int, cause error) {
	p.markFailedLatency(index, cause, 0)
}

func (p *mtsUpstreamPool) markFailedLatency(index int, cause error, elapsed time.Duration) {
	p.mu.Lock()
	if index < 0 || index >= len(p.health) {
		p.mu.Unlock()
		return
	}
	state := &p.health[index]
	state.failures++
	state.successes = 0
	if elapsed > 0 {
		state.lastConnect = elapsed
	}
	shift := state.failures - 1
	if shift > 4 {
		shift = 4
	}
	cooldown := mtsEndpointCooldown * time.Duration(1<<shift)
	if cooldown > mtsEndpointMaxCooldown {
		cooldown = mtsEndpointMaxCooldown
	}
	state.openUntil = time.Now().Add(cooldown)
	failures := state.failures
	p.mu.Unlock()
	log.Printf("MTS Link VP8Channel %d temporarily deprioritized for %s after transport failure (%d consecutive): %v",
		index+1, cooldown, failures, cause)
}

func (p *mtsUpstreamPool) healthSummary() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	parts := make([]string, 0, len(p.health))
	for index, state := range p.health {
		status := "ready"
		remaining := time.Duration(0)
		if state.openUntil.After(now) {
			status = "cooldown"
			remaining = time.Until(state.openUntil).Round(10 * time.Millisecond)
		} else if state.failures > 0 {
			status = "recovering"
		}
		parts = append(parts, fmt.Sprintf("ch%d=%s active=%d pending=%d socks_connect_ms=%d failures=%d cooldown_ms=%d",
			index+1, status, state.active, state.pending, state.lastConnect.Milliseconds(), state.failures, remaining.Milliseconds()))
	}
	return fmt.Sprintf("%s | upstream_opens=%d/%d waiting=%d",
		strings.Join(parts, " | "), len(p.upstreamOpenSlots), cap(p.upstreamOpenSlots), p.openWaiting.Load())
}

// isMTSChannelFailure deliberately excludes a SOCKS CONNECT rejection returned
// by the egress server: host-unreachable/refused can describe the destination,
// not a broken VP8Channel. Only failed local SOCKS handshakes and transport
// timeouts/closures trip the channel circuit breaker.
func isMTSChannelFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var networkErr net.Error
	if errors.As(err, &networkErr) && networkErr.Timeout() {
		return true
	}
	var operationErr *net.OpError
	if errors.As(err, &operationErr) {
		return true
	}
	message := err.Error()
	for _, marker := range []string{
		"MTS Link SOCKS5 unavailable",
		"MTS Link SOCKS5 greeting",
		"MTS Link SOCKS5 CONNECT:",
		"MTS Link SOCKS5 CONNECT reply:",
		"MTS Link SOCKS5 UDP control connect",
		"MTS Link SOCKS5 UDP greeting",
	} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

type trackedMTSConn struct {
	net.Conn
	once        sync.Once
	failureOnce sync.Once
	release     func()
	onFailure   func(error)
	closed      atomic.Bool
}

func (c *trackedMTSConn) reportFailure(err error) {
	if err == nil || c.onFailure == nil || c.closed.Load() {
		return
	}
	c.failureOnce.Do(func() { c.onFailure(err) })
}

func (c *trackedMTSConn) Read(buffer []byte) (int, error) {
	n, err := c.Conn.Read(buffer)
	if err != nil {
		c.reportFailure(err)
	}
	return n, err
}

func (c *trackedMTSConn) Write(buffer []byte) (int, error) {
	n, err := c.Conn.Write(buffer)
	if err != nil {
		c.reportFailure(err)
	}
	return n, err
}

func (c *trackedMTSConn) Close() error {
	c.closed.Store(true)
	err := c.Conn.Close()
	c.once.Do(func() {
		if c.release != nil {
			c.release()
		}
	})
	return err
}

func (c *trackedMTSConn) CloseWrite() error {
	if closer, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return closer.CloseWrite()
	}
	return nil
}

// trackedMTSUDPConn attributes failures of an established UDP relay to the
// VP8Channel that owns it. Closing it during ordinary recovery is not a
// channel failure.
type trackedMTSUDPConn struct {
	net.Conn
	failureOnce sync.Once
	onFailure   func(error)
	closed      atomic.Bool
}

func (c *trackedMTSUDPConn) reportFailure(err error) {
	if err == nil || c.onFailure == nil || c.closed.Load() {
		return
	}
	c.failureOnce.Do(func() { c.onFailure(err) })
}

func (c *trackedMTSUDPConn) Read(buffer []byte) (int, error) {
	n, err := c.Conn.Read(buffer)
	if err != nil {
		c.reportFailure(err)
	}
	return n, err
}

func (c *trackedMTSUDPConn) Write(buffer []byte) (int, error) {
	n, err := c.Conn.Write(buffer)
	if err != nil {
		c.reportFailure(err)
	}
	return n, err
}

func (c *trackedMTSUDPConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// dial distributes new tunnels to the least-loaded healthy VP8Channel. A
// short, bounded SOCKS handshake lets a slow/dead runtime fail over to another
// channel instead of making a browser connection wait through the old
// per-endpoint 25-second timeout.
func (p *mtsUpstreamPool) dial(ctx context.Context, network, address string) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	type dialResult struct {
		index   int
		conn    net.Conn
		err     error
		elapsed time.Duration
	}

	if len(p.endpoints) == 0 {
		return nil, errors.New("no upstream SOCKS endpoints")
	}

	// Start with the least-loaded healthy channel. If it is slow, launch one
	// bounded backup attempt rather than making every browser connection wait
	// for the full SOCKS deadline. The first successful handshake wins.
	dialCtx, cancelAll := context.WithCancel(ctx)
	results := make(chan dialResult, len(p.endpoints))
	var workers sync.WaitGroup
	attempted := make(map[int]bool, len(p.endpoints))
	active := 0
	var lastErr error

	startAttempt := func(waitForRecovery bool) bool {
		index := p.reserveEndpoint(attempted)
		if index < 0 && waitForRecovery && active == 0 {
			var waitErr error
			index, waitErr = p.reserveEndpointWhenReady(dialCtx, attempted)
			if waitErr != nil {
				lastErr = waitErr
				return false
			}
		}
		if index < 0 {
			return false
		}
		attempted[index] = true
		active++
		endpoint := p.endpoints[index]
		workers.Add(1)
		go func() {
			defer workers.Done()
			releaseOpenSlot, slotErr := p.acquireUpstreamOpenSlot(dialCtx)
			if slotErr != nil {
				results <- dialResult{index: index, err: slotErr}
				return
			}
			defer releaseOpenSlot()

			// Start the endpoint handshake timeout only after a shared
			// upstream-open slot is available. Waiting for capacity is not
			// evidence that this VP8Channel itself is slow.
			attemptStarted := time.Now()
			attemptCtx, cancel := context.WithTimeout(dialCtx, mtsEndpointDialTimeout)
			conn, err := socks5Dialer(endpoint)(attemptCtx, network, address)
			// A caller closing its browser flow is not evidence that the
			// underlying VP8Channel is unhealthy. Only the per-attempt timer
			// should count as a transport failure.
			if ctx.Err() != nil {
				if conn != nil {
					_ = conn.Close()
					conn = nil
				}
				err = ctx.Err()
			} else if attemptErr := attemptCtx.Err(); attemptErr != nil {
				if conn != nil {
					_ = conn.Close()
					conn = nil
				}
				// Replace the socket-close error caused by a hedged loser with
				// the actual context cancellation. Otherwise a healthy channel
				// is incorrectly quarantined for "use of closed network connection".
				err = attemptErr
			}
			cancel()
			results <- dialResult{index: index, conn: conn, err: err, elapsed: time.Since(attemptStarted)}
		}()
		return true
	}

	stopAndDrain := func() {
		cancelAll()
		// Workers can finish at nearly the same instant. Drain every losing
		// result so a second successful socket is never leaked.
		go func() {
			workers.Wait()
			close(results)
			for result := range results {
				if result.conn != nil {
					_ = result.conn.Close()
				}
				// The winner has already converted its reservation to active.
				// Every result still in this channel is a cancelled loser.
				p.releasePending(result.index)
			}
		}()
	}

	timer := time.NewTimer(mtsEndpointHedgeDelay)
	defer timer.Stop()
	timerC := timer.C

	armHedgeTimer := func() {
		if active >= mtsEndpointMaxParallelDials || len(attempted) >= len(p.endpoints) {
			timerC = nil
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(mtsEndpointHedgeDelay)
		timerC = timer.C
	}

	if !startAttempt(true) {
		cancelAll()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, errors.New("no healthy upstream SOCKS endpoints")
	}

	for active > 0 {
		select {
		case <-ctx.Done():
			stopAndDrain()
			return nil, ctx.Err()

		case <-timerC:
			timerC = nil
			if active < mtsEndpointMaxParallelDials && len(attempted) < len(p.endpoints) {
				if startAttempt(false) {
					log.Printf("MTS Link SOCKS CONNECT to %s is still pending; probing a backup VP8Channel", address)
					armHedgeTimer()
				}
			}

		case result := <-results:
			active--
			if ctx.Err() != nil {
				if result.conn != nil {
					_ = result.conn.Close()
				}
				p.releasePending(result.index)
				stopAndDrain()
				return nil, ctx.Err()
			}
			if result.err == nil && result.conn != nil {
				p.markAttemptConnected(result.index, result.elapsed)
				stopAndDrain()
				return &trackedMTSConn{
					Conn: result.conn,
					release: func() { p.markReleased(result.index) },
				}, nil
			}

			if result.conn != nil {
				_ = result.conn.Close()
			}
			if result.err != nil {
				lastErr = result.err
				// Every reservation is released. Only a genuine transport
				// failure affects channel health; cancelled hedges and remote
				// destination rejections do not.
				if errors.Is(result.err, context.Canceled) {
					p.releasePending(result.index)
				} else if isMTSChannelFailure(result.err) {
					p.markAttemptFailed(result.index, result.err, result.elapsed)
				} else {
					p.releasePending(result.index)
				}
			} else {
				p.releasePending(result.index)
			}

			// A fast rejection/timeout immediately frees a slot for another
			// channel; otherwise the hedge timer keeps the number of active
			// handshakes bounded at two.
			if active < mtsEndpointMaxParallelDials && len(attempted) < len(p.endpoints) {
				if startAttempt(active == 0) {
					armHedgeTimer()
				}
			}
		}
	}

	cancelAll()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if lastErr == nil {
		lastErr = errors.New("no upstream SOCKS endpoints")
	}
	return nil, fmt.Errorf("all MTS Link VP8Channel endpoints failed: %w", lastErr)
}

// Each UDP association is pinned to one VP8Channel. Established relay errors
// are attributed to that channel so the pool can cool it down before retrying.
func (p *mtsUpstreamPool) udpAssociate(ctx context.Context) (net.Conn, net.Conn, error) {
	attempted := make(map[int]bool, len(p.endpoints))
	var lastErr error
	for len(attempted) < len(p.endpoints) {
		index, waitErr := p.reserveEndpointWhenReady(ctx, attempted)
		if waitErr != nil {
			return nil, nil, waitErr
		}
		if index < 0 {
			break
		}
		attempted[index] = true
		releaseOpenSlot, slotErr := p.acquireUpstreamOpenSlot(ctx)
		if slotErr != nil {
			p.releasePending(index)
			return nil, nil, slotErr
		}
		attemptStarted := time.Now()
		attemptCtx, cancel := context.WithTimeout(ctx, mtsEndpointDialTimeout)
		control, udp, err := socks5UDPAssociate(attemptCtx, p.endpoints[index])
		attemptErr := attemptCtx.Err()
		cancel()
		releaseOpenSlot()
		elapsed := time.Since(attemptStarted)
		if attemptErr != nil {
			if control != nil {
				_ = control.Close()
				control = nil
			}
			if udp != nil {
				_ = udp.Close()
				udp = nil
			}
			err = attemptErr
		}
		if ctx.Err() != nil {
			if control != nil {
				_ = control.Close()
			}
			if udp != nil {
				_ = udp.Close()
			}
			p.releasePending(index)
			return nil, nil, ctx.Err()
		}
		if err == nil {
			p.markAttemptConnected(index, elapsed)
			var associationFailureOnce sync.Once
			fail := func(cause error) {
				if isMTSChannelFailure(cause) {
					associationFailureOnce.Do(func() { p.markFailed(index, cause) })
				}
			}
			trackedControl := &trackedMTSConn{
				Conn: control,
				release: func() { p.markReleased(index) },
				onFailure: fail,
			}
			trackedRelay := &trackedMTSUDPConn{Conn: udp, onFailure: fail}
			return trackedControl, trackedRelay, nil
		}
		lastErr = err
		if errors.Is(err, context.Canceled) {
			p.releasePending(index)
		} else if isMTSChannelFailure(err) {
			p.markAttemptFailed(index, err, elapsed)
		} else {
			p.releasePending(index)
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no upstream SOCKS endpoints")
	}
	return nil, nil, fmt.Errorf("all MTS Link VP8Channel UDP endpoints failed: %w", lastErr)
}

// reportMTSStats sends live byte counters and per-channel SOCKS handshake health.
func reportMTSStats(ctx context.Context, pool *mtsUpstreamPool, gate *adaptiveStreamGate) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	lastAt := time.Now()
	lastUpload, lastDownload := mtsTraffic.upload.Load(), mtsTraffic.download.Load()
	ticks := 0
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			upload, download := mtsTraffic.upload.Load(), mtsTraffic.download.Load()
			elapsed := now.Sub(lastAt).Seconds()
			var uploadKbps, downloadKbps float64
			if elapsed > 0 {
				uploadKbps = float64(upload-lastUpload) * 8 / elapsed / 1000
				downloadKbps = float64(download-lastDownload) * 8 / elapsed / 1000
			}
			lastAt, lastUpload, lastDownload = now, upload, download
			active, limit, ceiling, waiting := gate.snapshot()
			fmt.Printf("MTS_STATS active=%d upload=%d download=%d upload_kbps=%.1f download_kbps=%.1f streams_active=%d streams_limit=%d streams_ceiling=%d streams_waiting=%d\n",
				mtsTraffic.active.Load(), upload, download, uploadKbps, downloadKbps, active, limit, ceiling, waiting)
			ticks++
			if pool != nil && ticks%5 == 0 {
				fmt.Printf("MTS_CHANNELS %s\n", pool.healthSummary())
			}
		}
	}
}

// withStreamLimit is retained for tests and non-profile callers. Production
// MTS modes pass a shared adaptive gate to all TCP dials.
func withStreamLimit(base dialer, maximum int) dialer {
	return withAdaptiveStreamGate(base, newAdaptiveStreamGate(maximum, "stable"))
}

type limitedConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitedConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

func (c *limitedConn) CloseWrite() error {
	if closer, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return closer.CloseWrite()
	}
	return nil
}

func socks5Dialer(upstream string) dialer {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: 25 * time.Second}).DialContext(ctx, "tcp4", upstream)
		if err != nil {
			return nil, fmt.Errorf("MTS Link SOCKS5 unavailable: %w", err)
		}
		fail := func(err error) (net.Conn, error) {
			conn.Close()
			return nil, err
		}
		stopCancel := context.AfterFunc(ctx, func() { _ = conn.Close() })
		defer stopCancel()
		deadline := time.Now().Add(25 * time.Second)
		if value, ok := ctx.Deadline(); ok && value.Before(deadline) {
			deadline = value
		}
		if err := conn.SetDeadline(deadline); err != nil {
			return fail(err)
		}
		if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
			return fail(fmt.Errorf("MTS Link SOCKS5 greeting: %w", err))
		}
		var greeting [2]byte
		if _, err := io.ReadFull(conn, greeting[:]); err != nil {
			return fail(fmt.Errorf("MTS Link SOCKS5 greeting reply: %w", err))
		}
		if greeting[0] != 5 || greeting[1] != 0 {
			return fail(errors.New("MTS Link SOCKS5 does not accept unauthenticated local clients"))
		}
		host, portText, err := net.SplitHostPort(address)
		if err != nil || host == "" {
			return fail(fmt.Errorf("invalid SOCKS5 destination"))
		}
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			return fail(fmt.Errorf("invalid destination port"))
		}
		request := []byte{5, 1, 0}
		if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
			request = append(request, 1)
			request = append(request, ip.To4()...)
		} else if ip := net.ParseIP(host); ip != nil && ip.To16() != nil {
			request = append(request, 4)
			request = append(request, ip.To16()...)
		} else {
			if len(host) == 0 || len(host) > 255 {
				return fail(errors.New("invalid destination hostname"))
			}
			request = append(request, 3, byte(len(host)))
			request = append(request, host...)
		}
		request = append(request, byte(port>>8), byte(port))
		if _, err := conn.Write(request); err != nil {
			return fail(fmt.Errorf("MTS Link SOCKS5 CONNECT: %w", err))
		}
		var response [4]byte
		if _, err := io.ReadFull(conn, response[:]); err != nil {
			return fail(fmt.Errorf("MTS Link SOCKS5 CONNECT reply: %w", err))
		}
		if response[0] != 5 || response[1] != 0 {
			return fail(fmt.Errorf("MTS Link SOCKS5 CONNECT rejected (code %d)", response[1]))
		}
		switch response[3] {
		case 1:
			var bound [4]byte
			if _, err := io.ReadFull(conn, bound[:]); err != nil {
				return fail(err)
			}
		case 4:
			var bound [16]byte
			if _, err := io.ReadFull(conn, bound[:]); err != nil {
				return fail(err)
			}
		case 3:
			var size [1]byte
			if _, err := io.ReadFull(conn, size[:]); err != nil {
				return fail(err)
			}
			bound := make([]byte, int(size[0]))
			if _, err := io.ReadFull(conn, bound); err != nil {
				return fail(err)
			}
		default:
			return fail(errors.New("MTS Link SOCKS5 returned an unknown address type"))
		}
		var boundPort [2]byte
		if _, err := io.ReadFull(conn, boundPort[:]); err != nil {
			return fail(err)
		}
		// A hedged dial may be cancelled while waiting for the SOCKS reply.
		// Close the pending socket immediately on context cancellation, but
		// detach the callback before returning a live tunnel connection.
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if !stopCancel() {
			if err := ctx.Err(); err != nil {
				return fail(err)
			}
			return fail(context.Canceled)
		}
		if err := conn.SetDeadline(time.Time{}); err != nil {
			return fail(err)
		}
		return conn, nil
	}
}

func socks5UDPAssociate(ctx context.Context, upstream string) (net.Conn, net.Conn, error) {
	control, err := (&net.Dialer{Timeout: 15 * time.Second}).DialContext(ctx, "tcp4", upstream)
	if err != nil {
		return nil, nil, fmt.Errorf("MTS Link SOCKS5 UDP control connect: %w", err)
	}
	fail := func(err error) (net.Conn, *net.UDPConn, error) {
		control.Close()
		return nil, nil, err
	}
	deadline := time.Now().Add(15 * time.Second)
	if value, ok := ctx.Deadline(); ok && value.Before(deadline) {
		deadline = value
	}
	if err := control.SetDeadline(deadline); err != nil {
		return fail(err)
	}
	if _, err := control.Write([]byte{5, 1, 0}); err != nil {
		return fail(err)
	}
	var greeting [2]byte
	if _, err := io.ReadFull(control, greeting[:]); err != nil {
		return fail(err)
	}
	if greeting[0] != 5 || greeting[1] != 0 {
		return fail(errors.New("MTS Link SOCKS5 UDP greeting rejected"))
	}
	if _, err := control.Write([]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
		return fail(err)
	}
	var response [4]byte
	if _, err := io.ReadFull(control, response[:]); err != nil {
		return fail(err)
	}
	if response[0] != 5 || response[1] != 0 || response[3] != 1 {
		return fail(fmt.Errorf("MTS Link SOCKS5 UDP ASSOCIATE rejected (code %d, type %d)", response[1], response[3]))
	}
	var bound [6]byte
	if _, err := io.ReadFull(control, bound[:]); err != nil {
		return fail(err)
	}
	port := int(binary.BigEndian.Uint16(bound[4:]))
	ip := net.IPv4(bound[0], bound[1], bound[2], bound[3])
	if ip.IsUnspecified() {
		host, _, splitErr := net.SplitHostPort(upstream)
		if splitErr != nil {
			return fail(splitErr)
		}
		ip = net.ParseIP(host)
		if ip == nil || ip.To4() == nil {
			return fail(errors.New("MTS Link SOCKS5 returned an unspecified UDP relay address"))
		}
	}
	if port == 0 {
		return fail(errors.New("MTS Link SOCKS5 returned an invalid UDP relay port"))
	}
	if err := control.SetDeadline(time.Time{}); err != nil {
		return fail(err)
	}
	// The UDP relay is accompanied by a TCP control connection that may sit
	// idle for long periods. TCP keepalives help detect a dead VP8Channel path
	// so the association manager can rebuild it instead of waiting forever.
	if tcp, ok := control.(*net.TCPConn); ok {
		_ = tcp.SetKeepAlive(true)
		_ = tcp.SetKeepAlivePeriod(15 * time.Second)
	}
	udp, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: ip.To4(), Port: port})
	if err != nil {
		return fail(fmt.Errorf("MTS Link SOCKS5 UDP relay socket: %w", err))
	}
	return control, udp, nil
}

func runProxyMode(ctx context.Context, cancel context.CancelFunc, core, ip, dns, socks, web *string, ready func(dialer) error) error {
	localIP, err := netip.ParseAddr(*ip)
	if err != nil || !localIP.Is4() {
		return fmt.Errorf("packet proxy: %v", "--ip must be an IPv4 assigned by CSQTT")
	}
	var servers []netip.Addr
	for _, value := range strings.Split(*dns, ",") {
		address, err := netip.ParseAddr(strings.TrimSpace(value))
		if err == nil && address.Is4() {
			servers = append(servers, address)
		}
	}
	if len(servers) == 0 {
		return fmt.Errorf("packet proxy: %v", "No valid tunnel DNS IPv4")
	}
	if err := loopback(*core); err != nil {
		return fmt.Errorf("packet proxy: %v", err)
	}
	if err := loopback(*socks); err != nil {
		return fmt.Errorf("packet proxy: %v", err)
	}
	if err := loopback(*web); err != nil {
		return fmt.Errorf("packet proxy: %v", err)
	}
	dev, network, err := netstack.CreateNetTUN([]netip.Addr{localIP}, servers, 1280)
	if err != nil {
		return fmt.Errorf("packet proxy: %v", err)
	}
	address, _ := net.ResolveUDPAddr("udp4", *core)
	wire, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, address)
	if err != nil {
		return fmt.Errorf("packet proxy: %v", err)
	}
	defer dev.Close()
	defer wire.Close()
	go func() {
		buffers := [][]byte{make([]byte, 65535)}
		sizes := make([]int, 1)
		for {
			count, err := dev.Read(buffers, sizes, 0)
			if err != nil {
				log.Print("Packet stack read: ", err)
				cancel()
				return
			}
			for i := 0; i < count; i++ {
				if _, err := wire.Write(buffers[i][:sizes[i]]); err != nil {
					log.Print(err)
					cancel()
					return
				}
			}
		}
	}()
	go func() {
		buffer := make([]byte, 65535)
		for {
			size, err := wire.Read(buffer)
			// Windows can report ICMP port unreachable until the core finishes binding.
			if err != nil {
				time.Sleep(100 * time.Millisecond)
				continue
			}
			if _, err := dev.Write([][]byte{buffer[:size]}, 0); err != nil {
				log.Print(err)
				cancel()
				return
			}
		}
	}()

	if err := ready(network.DialContext); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func runProxies(ctx context.Context, cancel context.CancelFunc, socks, web string, dial dialer, controller *proxyController, readyMessage string, udpFactory udpAssociationFactory) error {
	if err := loopback(socks); err != nil {
		return err
	}
	if err := loopback(web); err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", socks)
	if err != nil {
		return err
	}
	httpListener, err := net.Listen("tcp4", web)
	if err != nil {
		listener.Close()
		return err
	}
	go func() { <-ctx.Done(); listener.Close(); httpListener.Close() }()
	go func() {
		if err := http.Serve(httpListener, proxyHandler(dial)); err != nil && ctx.Err() == nil {
			log.Print(err)
			cancel()
		}
	}()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				if ctx.Err() == nil {
					cancel()
				}
				return
			}
			go serveSOCKS(ctx, conn, dial, udpFactory)
		}
	}()
	if err := controller.setReady(); err != nil {
		cancel()
		return err
	}
	fmt.Printf("%s SOCKS5=%s HTTP=%s\n", readyMessage, socks, web)
	return nil
}

func watchCommands(cancel context.CancelFunc, controller *proxyController) {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "BYPASS ") {
			if address, err := netip.ParseAddr(strings.TrimPrefix(line, "BYPASS ")); err == nil && address.Is4() {
				bypassUpdates <- address
			}
			continue
		}
		switch line {
		case "STOP":
			cancel()
			return
		case "SYSTEM_PROXY_ON", "SYSTEM_PROXY_OFF":
			if err := controller.setEnabled(line == "SYSTEM_PROXY_ON"); err != nil {
				fmt.Printf("SYSTEM_PROXY_ERROR %v\n", err)
			}
		}
	}
	cancel() // A dead GUI closes the pipe even if the parent handle cannot be opened.
}

func loopback(value string) error {
	address, err := netip.ParseAddrPort(value)
	if err != nil || !address.Addr().IsLoopback() || address.Port() == 0 {
		return fmt.Errorf("only a loopback IP:port is permitted: %s", value)
	}
	return nil
}

func bridge(client net.Conn, remote net.Conn) {
	mtsTraffic.active.Add(1)
	defer mtsTraffic.active.Add(-1)
	defer remote.Close()
	done := make(chan struct{})
	go func() {
		copyTraffic(remote, client, &mtsTraffic.upload)
		if closer, ok := remote.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		}
		close(done)
	}()
	copyTraffic(client, remote, &mtsTraffic.download)
	_ = client.Close()
	_ = remote.Close()
	<-done
}

func copyTraffic(dst net.Conn, src net.Conn, counter *atomic.Uint64) {
	buffer := make([]byte, 32*1024)
	for {
		n, readErr := src.Read(buffer)
		if n > 0 {
			written, writeErr := dst.Write(buffer[:n])
			if written > 0 {
				counter.Add(uint64(written))
			}
			if writeErr != nil || written != n {
				return
			}
		}
		if readErr != nil {
			return
		}
	}
}

func serveSOCKS(parent context.Context, client net.Conn, dial dialer, udpFactory udpAssociationFactory) {
	defer client.Close()
	client.SetDeadline(time.Now().Add(30 * time.Second))
	var head [2]byte
	if _, err := io.ReadFull(client, head[:]); err != nil || head[0] != 5 || head[1] == 0 {
		return
	}
	methods := make([]byte, int(head[1]))
	if _, err := io.ReadFull(client, methods); err != nil {
		return
	}
	found := false
	for _, method := range methods {
		found = found || method == 0
	}
	if !found {
		client.Write([]byte{5, 255})
		return
	}
	if _, err := client.Write([]byte{5, 0}); err != nil {
		return
	}
	var req [4]byte
	if _, err := io.ReadFull(client, req[:]); err != nil || req[0] != 5 || req[2] != 0 {
		return
	}
	reply := func(code byte) { client.Write([]byte{5, code, 0, 1, 127, 0, 0, 1, 0, 0}) }
	if req[1] == 3 && udpFactory == nil {
		reply(7)
		return
	}
	var host string
	switch req[3] {
	case 1:
		var value [4]byte
		if _, err := io.ReadFull(client, value[:]); err != nil { return }
		host = net.IP(value[:]).String()
	case 3:
		var size [1]byte
		if _, err := io.ReadFull(client, size[:]); err != nil || size[0] == 0 { return }
		value := make([]byte, int(size[0]))
		if _, err := io.ReadFull(client, value); err != nil { return }
		host = string(value)
	case 4:
		var value [16]byte
		if _, err := io.ReadFull(client, value[:]); err != nil { return }
		host = net.IP(value[:]).String()
	default:
		reply(8)
		return
	}
	var portBytes [2]byte
	if _, err := io.ReadFull(client, portBytes[:]); err != nil { return }
	port := int(binary.BigEndian.Uint16(portBytes[:]))
	// The MTS Link server egress currently dials tcp4 only. Reject IPv6 literals
	// locally and immediately so browsers can fall back to their IPv4 address
	// without queueing an unsupported stream on the VP8Channel connection pool.
	if req[1] == 1 {
		if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
			log.Printf("MTS Link IPv6 CONNECT rejected (IPv4-only egress): %s:%d", host, port)
			reply(4) // Host unreachable; IPv6 is intentionally fail-closed inside TUN.
			return
		}
	}
	switch req[1] {
	case 1:
		ctx, cancel := context.WithTimeout(parent, 25*time.Second)
		defer cancel()
		remote, err := dial(ctx, "tcp4", net.JoinHostPort(host, strconv.Itoa(port)))
		if err != nil {
			reply(4)
			return
		}
		reply(0)
		client.SetDeadline(time.Time{})
		bridge(client, remote)
	case 3:
		if udpFactory == nil {
			reply(7)
			return
		}
		client.SetDeadline(time.Time{})
		serveSOCKSUDP(parent, client, host, port, udpFactory, reply)
	default:
		reply(7) // BIND is not supported.
	}
}

// ipv4OnlyDNSNoData recognizes an IPv4 SOCKS5 UDP datagram carrying a DNS
// AAAA question and returns a synthetic NOERROR/NODATA response. It leaves
// all other UDP traffic untouched. The SOCKS5 UDP envelope is preserved so
// tun2socks receives the response from the expected relay endpoint.
func ipv4OnlyDNSNoData(packet []byte) ([]byte, bool) {
	if len(packet) < 10 || packet[0] != 0 || packet[1] != 0 || packet[2] != 0 {
		return nil, false
	}

	addrEnd := 0
	switch packet[3] {
	case 1: // IPv4
		addrEnd = 8
	case 3: // Domain name
		if len(packet) < 5 {
			return nil, false
		}
		nameLen := int(packet[4])
		addrEnd = 5 + nameLen
	case 4: // IPv6
		addrEnd = 20
	default:
		return nil, false
	}
	if addrEnd+2 > len(packet) {
		return nil, false
	}
	if binary.BigEndian.Uint16(packet[addrEnd:addrEnd+2]) != 53 {
		return nil, false
	}
	dnsOffset := addrEnd + 2
	dns := packet[dnsOffset:]
	if len(dns) < 17 || binary.BigEndian.Uint16(dns[4:6]) == 0 {
		return nil, false
	}

	// DNS question names in client queries are normally uncompressed. Reject
	// malformed or compressed names rather than modifying an ambiguous packet.
	cursor := 12
	for {
		if cursor >= len(dns) {
			return nil, false
		}
		labelLen := int(dns[cursor])
		cursor++
		if labelLen == 0 {
			break
		}
		if labelLen&0xc0 != 0 || labelLen > 63 || cursor+labelLen > len(dns) {
			return nil, false
		}
		cursor += labelLen
	}
	if cursor+4 > len(dns) {
		return nil, false
	}
	qtype := binary.BigEndian.Uint16(dns[cursor : cursor+2])
	qclass := binary.BigEndian.Uint16(dns[cursor+2 : cursor+4])
	if qtype != 28 || qclass != 1 { // AAAA / IN
		return nil, false
	}

	responseDNS := append([]byte(nil), dns...)
	flags := binary.BigEndian.Uint16(responseDNS[2:4])
	flags |= 0x8000 | 0x0080 // QR=1, RA=1
	flags &^= 0x020f          // TC=0, RCODE=NOERROR
	binary.BigEndian.PutUint16(responseDNS[2:4], flags)
	binary.BigEndian.PutUint16(responseDNS[6:8], 0)  // ANCOUNT
	binary.BigEndian.PutUint16(responseDNS[8:10], 0) // NSCOUNT
	response := append([]byte(nil), packet[:dnsOffset]...)
	response = append(response, responseDNS...)
	return response, true
}

// Preserve bytes already buffered by net/http after CONNECT (e.g. TLS ClientHello).
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func proxyHandler(dial dialer) http.Handler {
	transport := &http.Transport{DialContext: dial, Proxy: nil, ResponseHeaderTimeout: 30 * time.Second}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			host, port, err := net.SplitHostPort(r.Host)
			if err != nil || host == "" || port == "" {
				http.Error(w, "CONNECT requires host:port", 400)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
			defer cancel()
			remote, err := dial(ctx, "tcp4", r.Host)
			if err != nil {
				log.Printf("HTTP CONNECT %s failed: %v", r.Host, err)
				http.Error(w, "Tunnel connection failed", 502)
				return
			}
			log.Printf("HTTP CONNECT %s established through upstream SOCKS5", r.Host)
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				remote.Close()
				http.Error(w, "Hijack unavailable", 500)
				return
			}
			client, buffer, err := hijacker.Hijack()
			if err != nil {
				remote.Close()
				return
			}
			if _, err = buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
				client.Close()
				remote.Close()
				return
			}
			if err = buffer.Flush(); err != nil {
				client.Close()
				remote.Close()
				return
			}
			bridge(&bufferedConn{client, buffer.Reader}, remote)
			return
		}
		if !r.URL.IsAbs() || (r.URL.Scheme != "http" && r.URL.Scheme != "https") {
			http.Error(w, "Absolute proxy URL required", 400)
			return
		}
		out := r.Clone(r.Context())
		out.RequestURI = ""
		out.Header = out.Header.Clone()
		removeHopHeaders(out.Header)
		response, err := transport.RoundTrip(out)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				http.Error(w, "Tunnel request failed", 502)
			}
			return
		}
		defer response.Body.Close()
		removeHopHeaders(response.Header)
		for key, values := range response.Header {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(response.StatusCode)
		io.Copy(w, response.Body)
	})
}

func removeHopHeaders(h http.Header) {
	for _, line := range h.Values("Connection") {
		for _, key := range strings.Split(line, ",") {
			h.Del(strings.TrimSpace(key))
		}
	}
	for _, key := range []string{"Connection", "Proxy-Connection", "Proxy-Authorization", "Proxy-Authenticate", "Keep-Alive", "TE", "Trailer", "Transfer-Encoding", "Upgrade"} {
		h.Del(key)
	}
}
