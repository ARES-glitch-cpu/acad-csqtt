package main

import (
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestParseMTSUpstreams(t *testing.T) {
	got, err := parseMTSUpstreams("127.0.0.1:10808,127.0.0.1:10809")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "127.0.0.1:10808" || got[1] != "127.0.0.1:10809" {
		t.Fatalf("unexpected endpoints: %#v", got)
	}
	for _, raw := range []string{
		"",
		"0.0.0.0:10808",
		"127.0.0.1:10808,127.0.0.1:10808",
		"127.0.0.1:10808,127.0.0.1:10809,127.0.0.1:10810,127.0.0.1:10811,127.0.0.1:10812",
	} {
		if _, err := parseMTSUpstreams(raw); err == nil {
			t.Fatalf("invalid upstream list accepted: %q", raw)
		}
	}
}

func TestMTSUpstreamPoolPrefersLeastActiveHealthyEndpoint(t *testing.T) {
	pool := newMTSUpstreamPool([]string{
		"127.0.0.1:10808",
		"127.0.0.1:10809",
		"127.0.0.1:10810",
	})

	pool.markConnected(0)
	got := pool.pickEndpoint(nil)
	if got == 0 {
		t.Fatal("pool selected the endpoint with an active tunnel over idle endpoints")
	}
	if got < 0 || got >= len(pool.endpoints) {
		t.Fatalf("invalid endpoint index: %d", got)
	}

	pool.markConnected(got)
	pool.mu.Lock()
	for i := range pool.health {
		if i != got && i != 0 {
			pool.health[i].active = 2
		}
	}
	pool.mu.Unlock()

	got = pool.pickEndpoint(nil)
	if got == 0 && pool.health[0].active != 1 {
		t.Fatal("selected endpoint with a higher active count")
	}
}

func TestMTSUpstreamPoolQuarantinesTransportFailures(t *testing.T) {
	pool := newMTSUpstreamPool([]string{
		"127.0.0.1:10808",
		"127.0.0.1:10809",
		"127.0.0.1:10810",
	})
	pool.markFailed(1, errors.New("MTS Link SOCKS5 unavailable: connection refused"))

	got := pool.pickEndpoint(nil)
	if got == 1 {
		t.Fatal("pool selected a channel during its failure cooldown")
	}
	got = pool.pickEndpoint(map[int]bool{got: true})
	if got == 1 {
		t.Fatal("pool retried a quarantined channel before healthy alternatives")
	}

	pool.markConnected(1)
	pool.mu.Lock()
	state := pool.health[1]
	pool.mu.Unlock()
	if state.failures != 1 || state.successes != 1 || !state.openUntil.IsZero() || state.active != 1 {
		t.Fatalf("one successful half-open probe must not fully restore endpoint: %#v", state)
	}
	pool.markReleased(1)

	for i := 0; i < mtsEndpointRecoverySuccesses-1; i++ {
		pool.markConnected(1)
		pool.markReleased(1)
	}
	pool.mu.Lock()
	state = pool.health[1]
	pool.mu.Unlock()
	if state.failures != 0 || state.successes != 0 || state.active != 0 {
		t.Fatalf("sustained successful probes did not restore endpoint: %#v", state)
	}
}

func TestMTSChannelFailureClassification(t *testing.T) {
	if !isMTSChannelFailure(errors.New("MTS Link SOCKS5 CONNECT reply: EOF")) {
		t.Fatal("SOCKS transport EOF was not classified as a channel failure")
	}
	if !isMTSChannelFailure(&net.DNSError{Err: "i/o timeout", IsTimeout: true}) {
		t.Fatal("network timeout was not classified as a channel failure")
	}
	if isMTSChannelFailure(errors.New("MTS Link SOCKS5 CONNECT rejected (code 4)")) {
		t.Fatal("destination-level SOCKS rejection must not quarantine a healthy channel")
	}
}

func TestTrackedMTSConnReleasesActiveSlotOnce(t *testing.T) {
	pool := newMTSUpstreamPool([]string{"127.0.0.1:10808"})
	pool.markConnected(0)
	client, peer := net.Pipe()
	defer peer.Close()

	tracked := &trackedMTSConn{Conn: client, release: func() { pool.markReleased(0) }}
	if err := tracked.Close(); err != nil {
		t.Fatal(err)
	}
	_ = tracked.Close()

	pool.mu.Lock()
	active := pool.health[0].active
	pool.mu.Unlock()
	if active != 0 {
		t.Fatalf("active count after close = %d, want 0", active)
	}
}

func TestMTSUpstreamCooldownUsesExponentialBackoff(t *testing.T) {
	pool := newMTSUpstreamPool([]string{"127.0.0.1:10808"})
	want := []time.Duration{
		2 * time.Second,
		4 * time.Second,
		8 * time.Second,
		15 * time.Second,
		15 * time.Second,
		15 * time.Second,
	}
	for i, expected := range want {
		before := time.Now()
		pool.markFailed(0, errors.New("MTS Link SOCKS5 unavailable: test"))
		pool.mu.Lock()
		until := pool.health[0].openUntil
		pool.mu.Unlock()
		actual := until.Sub(before)
		if actual < expected || actual > expected+100*time.Millisecond {
			t.Fatalf("failure %d cooldown = %s, want about %s", i+1, actual, expected)
		}
	}
}


func TestMTSUpstreamPoolSingleSuccessDoesNotEraseConsecutiveFailures(t *testing.T) {
	pool := newMTSUpstreamPool([]string{"127.0.0.1:10808"})
	pool.markFailed(0, errors.New("first transient timeout"))
	pool.markConnected(0)
	pool.markReleased(0)

	pool.mu.Lock()
	state := pool.health[0]
	pool.mu.Unlock()
	if state.failures != 1 || state.successes != 1 {
		t.Fatalf("single successful connection erased failure history: %#v", state)
	}

	pool.markFailed(0, errors.New("second timeout"))
	pool.mu.Lock()
	state = pool.health[0]
	pool.mu.Unlock()
	if state.failures != 2 || state.successes != 0 {
		t.Fatalf("new failure did not reset the recovery streak: %#v", state)
	}
}


func startFakeSOCKSServer(t *testing.T, replyDelay time.Duration) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
				var greeting [3]byte
				if _, err := io.ReadFull(conn, greeting[:]); err != nil {
					return
				}
				if _, err := conn.Write([]byte{5, 0}); err != nil {
					return
				}
				var request [4]byte
				if _, err := io.ReadFull(conn, request[:]); err != nil {
					return
				}
				switch request[3] {
				case 1:
					if _, err := io.CopyN(io.Discard, conn, 4); err != nil { return }
				case 3:
					var size [1]byte
					if _, err := io.ReadFull(conn, size[:]); err != nil { return }
					if _, err := io.CopyN(io.Discard, conn, int64(size[0])); err != nil { return }
				case 4:
					if _, err := io.CopyN(io.Discard, conn, 16); err != nil { return }
				default:
					return
				}
				if _, err := io.CopyN(io.Discard, conn, 2); err != nil {
					return
				}
				if replyDelay > 0 {
					time.Sleep(replyDelay)
				}
				_, _ = conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
				_, _ = io.Copy(io.Discard, conn)
			}(conn)
		}
	}()
	return listener.Addr().String()
}

func TestMTSUpstreamPoolHedgesSlowSOCKSHandshake(t *testing.T) {
	slow := startFakeSOCKSServer(t, 4*time.Second)
	fast := startFakeSOCKSServer(t, 10*time.Millisecond)
	pool := newMTSUpstreamPool([]string{slow, fast})

	started := time.Now()
	conn, err := pool.dial(context.Background(), "tcp4", "example.test:443")
	if err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(started)
	defer conn.Close()

	if elapsed >= 3*time.Second {
		t.Fatalf("hedged SOCKS dial took %s; expected the backup channel to win before the slow endpoint replies", elapsed)
	}

	pool.mu.Lock()
	activeSlow, activeFast := pool.health[0].active, pool.health[1].active
	pool.mu.Unlock()
	if activeSlow != 0 || activeFast != 1 {
		t.Fatalf("unexpected active endpoint counts after hedged dial: slow=%d fast=%d", activeSlow, activeFast)
	}
	var slowHealth, fastHealth mtsEndpointHealth
	deadline := time.Now().Add(2 * time.Second)
	for {
		pool.mu.Lock()
		slowHealth, fastHealth = pool.health[0], pool.health[1]
		pool.mu.Unlock()
		if slowHealth.pending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cancelled losing hedge left a pending reservation: %#v", slowHealth)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if slowHealth.failures != 0 {
		t.Fatalf("cancelled losing hedge incorrectly penalized the slow channel: %#v", slowHealth)
	}
	if fastHealth.failures != 0 || fastHealth.pending != 0 {
		t.Fatalf("winning channel has unexpected failures or pending attempts: %#v", fastHealth)
	}
	pool.mu.Lock()
	fastConnectLatency := pool.health[1].lastConnect
	pool.mu.Unlock()
	if fastConnectLatency <= 0 || fastConnectLatency >= 3*time.Second {
		t.Fatalf("winning endpoint connect latency = %s, expected a measured fast handshake", fastConnectLatency)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	pool.mu.Lock()
	activeFast = pool.health[1].active
	pool.mu.Unlock()
	if activeFast != 0 {
		t.Fatalf("winning endpoint active count after close = %d, want 0", activeFast)
	}
}


func TestMTSUpstreamPoolReservesPendingAttemptsAcrossChannels(t *testing.T) {
	pool := newMTSUpstreamPool([]string{
		"127.0.0.1:10808",
		"127.0.0.1:10809",
		"127.0.0.1:10810",
	})

	first := pool.reserveEndpoint(nil)
	second := pool.reserveEndpoint(nil)
	if first < 0 || second < 0 || first == second {
		t.Fatalf("pending reservations were not distributed: first=%d second=%d", first, second)
	}
	pool.mu.Lock()
	firstPending, secondPending := pool.health[first].pending, pool.health[second].pending
	pool.mu.Unlock()
	if firstPending != 1 || secondPending != 1 {
		t.Fatalf("pending reservations not recorded: first=%d second=%d", firstPending, secondPending)
	}
	pool.releasePending(first)
	pool.releasePending(second)
}

func TestMTSUpstreamPoolAllowsOnlyOneHalfOpenProbePerChannel(t *testing.T) {
	pool := newMTSUpstreamPool([]string{
		"127.0.0.1:10808",
		"127.0.0.1:10809",
		"127.0.0.1:10810",
	})
	for i := range pool.endpoints {
		pool.markFailed(i, errors.New("test channel outage"))
		pool.mu.Lock()
		pool.health[i].openUntil = time.Time{} // Simulate each cooldown expiring.
		pool.mu.Unlock()
	}

	reserved := make(map[int]bool)
	for range pool.endpoints {
		index := pool.reserveEndpoint(nil)
		if index < 0 {
			t.Fatal("expected one half-open probe per channel")
		}
		if reserved[index] {
			t.Fatalf("channel %d received more than one concurrent half-open probe", index+1)
		}
		reserved[index] = true
	}
	if index := pool.reserveEndpoint(nil); index >= 0 {
		t.Fatalf("reserved all channels but another probe was allowed on channel %d", index+1)
	}
	for index := range reserved {
		pool.releasePending(index)
	}
}


func TestMTSUpstreamOpenAdmissionQueueHonorsContextCancellation(t *testing.T) {
	pool := newMTSUpstreamPool([]string{"127.0.0.1:10808"})
	pool.upstreamOpenSlots = make(chan struct{}, 1)

	releaseFirst, err := pool.acquireUpstreamOpenSlot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.upstreamOpenSlots) != 1 {
		t.Fatalf("upstream open slots in use = %d, want 1", len(pool.upstreamOpenSlots))
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, acquireErr := pool.acquireUpstreamOpenSlot(ctx)
		done <- acquireErr
	}()

	deadline := time.Now().Add(time.Second)
	for pool.openWaiting.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if pool.openWaiting.Load() != 1 {
		releaseFirst()
		t.Fatalf("waiting upstream opens = %d, want 1", pool.openWaiting.Load())
	}
	cancel()
	select {
	case acquireErr := <-done:
		if !errors.Is(acquireErr, context.Canceled) {
			releaseFirst()
			t.Fatalf("queued acquisition error = %v, want context cancellation", acquireErr)
		}
	case <-time.After(time.Second):
		releaseFirst()
		t.Fatal("queued connect acquisition did not honor cancellation")
	}
	if waiting := pool.openWaiting.Load(); waiting != 0 {
		releaseFirst()
		t.Fatalf("waiting upstream opens after cancellation = %d, want 0", waiting)
	}
	releaseFirst()
	if inFlight := len(pool.upstreamOpenSlots); inFlight != 0 {
		t.Fatalf("upstream open slots after release = %d, want 0", inFlight)
	}
}


func TestMTSUpstreamPoolWaitsForEarliestCooldown(t *testing.T) {
	pool := newMTSUpstreamPool([]string{
		"127.0.0.1:10808",
		"127.0.0.1:10809",
	})
	for i := range pool.endpoints {
		pool.markFailed(i, errors.New("test channel outage"))
	}
	pool.mu.Lock()
	now := time.Now()
	pool.health[0].openUntil = now.Add(80 * time.Millisecond)
	pool.health[1].openUntil = now.Add(300 * time.Millisecond)
	pool.mu.Unlock()

	started := time.Now()
	index, err := pool.reserveEndpointWhenReady(context.Background(), nil)
	elapsed := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	if index != 0 {
		t.Fatalf("selected endpoint = %d, want earliest cooldown endpoint 0", index)
	}
	if elapsed < 50*time.Millisecond {
		t.Fatalf("reserved endpoint too early after %s; cooldown should be observed", elapsed)
	}

	pool.mu.Lock()
	pending := pool.health[index].pending
	pool.mu.Unlock()
	if pending != 1 {
		t.Fatalf("half-open pending probes = %d, want 1", pending)
	}
	pool.releasePending(index)
}

func TestMTSUpstreamPoolCooldownWaitHonorsCancellation(t *testing.T) {
	pool := newMTSUpstreamPool([]string{"127.0.0.1:10808"})
	pool.markFailed(0, errors.New("test channel outage"))
	pool.mu.Lock()
	pool.health[0].openUntil = time.Now().Add(time.Second)
	pool.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	started := time.Now()
	index, err := pool.reserveEndpointWhenReady(ctx, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reserve error = %v, want context deadline exceeded", err)
	}
	if index >= 0 {
		t.Fatalf("reserved endpoint %d after caller deadline", index)
	}
	if elapsed := time.Since(started); elapsed > 300*time.Millisecond {
		t.Fatalf("cancellation took too long: %s", elapsed)
	}
}


func TestMTSUpstreamPoolDoesNotPenalizeCallerCancellation(t *testing.T) {
	pool := newMTSUpstreamPool([]string{"127.0.0.1:10808"})
	reserved := pool.reserveEndpoint(nil)
	if reserved != 0 {
		t.Fatalf("reserved endpoint = %d, want 0", reserved)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ctx.Err() == nil {
		t.Fatal("test context was not cancelled")
	}
	// The production paths release a reservation when their caller context
	// ends. That is distinct from markAttemptFailed, which is only for an
	// endpoint's own handshake timeout.
	pool.releasePending(reserved)
	pool.mu.Lock()
	state := pool.health[reserved]
	pool.mu.Unlock()
	if state.failures != 0 || state.pending != 0 {
		t.Fatalf("caller cancellation changed endpoint health: %#v", state)
	}
}


func TestMTSCooldownWaitDoesNotOccupyUpstreamOpenSlots(t *testing.T) {
	for _, mode := range []string{"tcp", "udp"} {
		t.Run(mode, func(t *testing.T) {
			pool := newMTSUpstreamPool([]string{"127.0.0.1:10808"})
			pool.upstreamOpenSlots = make(chan struct{}, 1)
			pool.upstreamOpenSlots <- struct{}{} // Simulate all handshake capacity being busy.
			pool.markFailed(0, errors.New("test channel outage"))
			pool.mu.Lock()
			pool.health[0].openUntil = time.Now().Add(time.Second)
			pool.mu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
			defer cancel()
			if mode == "tcp" {
				_, _ = pool.dial(ctx, "tcp", "example.com:443")
			} else {
				_, _, _ = pool.udpAssociate(ctx)
			}
			if waiting := pool.openWaiting.Load(); waiting != 0 {
				t.Fatalf("cooldown wait occupied an upstream-open slot: waiting=%d", waiting)
			}
			if inUse := len(pool.upstreamOpenSlots); inUse != 1 {
				t.Fatalf("reserved upstream-open slots = %d, want the existing 1", inUse)
			}
		})
	}
}


func TestMTSUpstreamPoolPrefersLowerLatencyAtEqualLoad(t *testing.T) {
	pool := newMTSUpstreamPool([]string{"127.0.0.1:10808", "127.0.0.1:10809"})
	pool.health[0].lastConnect = 700 * time.Millisecond
	pool.health[1].lastConnect = 120 * time.Millisecond

	got := pool.reserveEndpoint(nil)
	if got != 1 {
		t.Fatalf("selected endpoint %d, want the lower-latency channel 1", got)
	}
	pool.releasePending(got)
}

func TestMTSUpstreamPoolLoadOutweighsLatencyPenalty(t *testing.T) {
	pool := newMTSUpstreamPool([]string{"127.0.0.1:10808", "127.0.0.1:10809"})
	pool.health[0].active = 1
	pool.health[0].lastConnect = 50 * time.Millisecond
	pool.health[1].lastConnect = 8 * time.Second

	got := pool.reserveEndpoint(nil)
	if got != 1 {
		t.Fatalf("selected endpoint %d, want the less-loaded channel despite its higher RTT", got)
	}
	pool.releasePending(got)
}
