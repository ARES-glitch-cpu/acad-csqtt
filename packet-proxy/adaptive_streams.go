package main

import (
	"context"
	"net"
	"sync"
	"time"
)

// adaptiveStreamGate caps the number of live TCP tunnels across every
// VP8Channel. It starts conservatively, backs off quickly when upstream
// handshakes become slow or fail, and only grows after a sustained run of
// fast dials. This is intentionally a stream-admission controller, not a
// bandwidth estimator: it limits concurrency but never throttles bytes on
// established streams.
type adaptiveStreamGate struct {
	mu sync.Mutex

	active  int
	waiting int
	limit   int
	ceiling int
	floor   int
	good    int

	lastChange time.Time
	changed    chan struct{}
}

const (
	adaptiveStableStart       = 6
	adaptiveStableCeiling     = 12
	adaptiveBalancedStart    = 12
	adaptiveBalancedCeiling  = 32
	adaptivePerformanceStart = 24
	adaptiveGoodDialsToGrow  = 8
	adaptiveGrowInterval     = 5 * time.Second
	adaptiveFastDial         = 800 * time.Millisecond
	adaptiveSlowDial         = 1500 * time.Millisecond
	adaptiveSevereDial       = 2500 * time.Millisecond
)

func newAdaptiveStreamGate(maximum int, profile string) *adaptiveStreamGate {
	if maximum < 1 {
		maximum = 32
	}
	ceiling, start, floor := maximum, adaptiveStableStart, 2
	switch profile {
	case "balanced":
		ceiling = min(maximum, adaptiveBalancedCeiling)
		start = adaptiveBalancedStart
		floor = 3
	case "performance":
		start = adaptivePerformanceStart
		floor = 4
	default:
		ceiling = min(maximum, adaptiveStableCeiling)
	}
	ceiling = max(1, ceiling)
	start = min(start, ceiling)
	floor = min(floor, ceiling)
	return &adaptiveStreamGate{
		limit: start, ceiling: ceiling, floor: floor,
		lastChange: time.Now(), changed: make(chan struct{}),
	}
}

func (g *adaptiveStreamGate) signalLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// acquire reserves one live-tunnel slot. Waiting requests are cancellable
// and are woken whenever a slot is released or the adaptive limit changes.
func (g *adaptiveStreamGate) acquire(ctx context.Context) (time.Duration, error) {
	started := time.Now()
	queued := false
	for {
		g.mu.Lock()
		if g.active < g.limit {
			g.active++
			if queued {
				g.waiting--
				g.signalLocked()
			}
			g.mu.Unlock()
			return time.Since(started), nil
		}
		if !queued {
			g.waiting++
			queued = true
		}
		changed := g.changed
		g.mu.Unlock()

		select {
		case <-ctx.Done():
			if queued {
				g.mu.Lock()
				g.waiting--
				g.signalLocked()
				g.mu.Unlock()
			}
			return 0, ctx.Err()
		case <-changed:
		}
	}
}

func (g *adaptiveStreamGate) release() {
	g.mu.Lock()
	if g.active > 0 {
		g.active--
	}
	g.signalLocked()
	g.mu.Unlock()
}

// observeDial adjusts admission based only on the local upstream handshake.
// Destination-level SOCKS failures are deliberately ignored: they do not
// prove that the VP8Channel itself is congested.
func (g *adaptiveStreamGate) observeDial(elapsed time.Duration, err error) {
	now := time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()

	transportFailure := isMTSChannelFailure(err)
	if transportFailure || (err == nil && elapsed >= adaptiveSevereDial) {
		next := max(g.floor, g.limit/2)
		if next < g.limit {
			g.limit = next
			g.lastChange = now
		}
		g.good = 0
		g.signalLocked()
		return
	}

	if err != nil {
		return
	}
	if elapsed > adaptiveSlowDial {
		g.good = 0
		return
	}
	if elapsed <= adaptiveFastDial {
		g.good++
		if g.good >= adaptiveGoodDialsToGrow &&
			g.limit < g.ceiling && now.Sub(g.lastChange) >= adaptiveGrowInterval {
			g.limit++
			g.good = 0
			g.lastChange = now
			g.signalLocked()
		}
		return
	}
	// A merely middling dial is not a reason to cut capacity, but it breaks
	// the consecutive-fast-dial streak required before growing the limit.
	g.good = 0
}

func (g *adaptiveStreamGate) snapshot() (active, limit, ceiling, waiting int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active, g.limit, g.ceiling, g.waiting
}

func withAdaptiveStreamGate(base dialer, gate *adaptiveStreamGate) dialer {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		_, err := gate.acquire(ctx)
		if err != nil {
			return nil, err
		}
		started := time.Now()
		conn, dialErr := base(ctx, network, address)
		// If the caller cancelled while the upstream dial was in progress,
		// this is not evidence that the shared MTS path is congested.
		if ctx.Err() == nil {
			gate.observeDial(time.Since(started), dialErr)
		}
		if dialErr != nil {
			gate.release()
			return nil, dialErr
		}
		return &limitedConn{Conn: conn, release: gate.release}, nil
	}
}
