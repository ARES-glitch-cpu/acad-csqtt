package main

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestAdaptiveStreamGateStartsConservativelyByProfile(t *testing.T) {
	tests := []struct {
		profile string
		maximum int
		want    int
		ceiling int
	}{
		{profile: "stable", maximum: 2048, want: 6, ceiling: 12},
		{profile: "balanced", maximum: 2048, want: 12, ceiling: 32},
		{profile: "performance", maximum: 2048, want: 24, ceiling: 2048},
		{profile: "stable", maximum: 4, want: 4, ceiling: 4},
		{profile: "balanced", maximum: 1, want: 1, ceiling: 1},
	}
	for _, tt := range tests {
		t.Run(tt.profile, func(t *testing.T) {
			gate := newAdaptiveStreamGate(tt.maximum, tt.profile)
			_, limit, ceiling, _ := gate.snapshot()
			if limit != tt.want || ceiling != tt.ceiling {
				t.Fatalf("initial limit=%d ceiling=%d, want %d/%d", limit, ceiling, tt.want, tt.ceiling)
			}
		})
	}
}

func TestAdaptiveStreamGateHalvesAfterTransportFailure(t *testing.T) {
	gate := newAdaptiveStreamGate(128, "balanced")
	_, before, _, _ := gate.snapshot()
	gate.observeDial(100*time.Millisecond, errors.New("MTS Link SOCKS5 unavailable: connection refused"))
	_, after, _, _ := gate.snapshot()
	if after >= before || after < 3 {
		t.Fatalf("limit after transport failure = %d, want a halved limit not below floor (before=%d)", after, before)
	}
}

func TestAdaptiveStreamGateGrowsOnlyAfterSustainedFastDials(t *testing.T) {
	gate := newAdaptiveStreamGate(64, "stable")
	gate.mu.Lock()
	gate.lastChange = time.Now().Add(-adaptiveGrowInterval - time.Second)
	gate.mu.Unlock()

	_, before, ceiling, _ := gate.snapshot()
	for i := 0; i < adaptiveGoodDialsToGrow-1; i++ {
		gate.observeDial(100*time.Millisecond, nil)
	}
	_, stillBefore, _, _ := gate.snapshot()
	if stillBefore != before {
		t.Fatalf("limit grew before enough healthy dials: %d -> %d", before, stillBefore)
	}
	gate.observeDial(100*time.Millisecond, nil)
	_, after, _, _ := gate.snapshot()
	if after != before+1 || after > ceiling {
		t.Fatalf("limit after healthy streak = %d, want %d (ceiling %d)", after, before+1, ceiling)
	}
}

func TestAdaptiveStreamGateDoesNotPunishDestinationRejection(t *testing.T) {
	gate := newAdaptiveStreamGate(64, "balanced")
	_, before, _, _ := gate.snapshot()
	gate.observeDial(100*time.Millisecond, errors.New("MTS Link SOCKS5 CONNECT rejected (code 4)"))
	_, after, _, _ := gate.snapshot()
	if after != before {
		t.Fatalf("destination rejection changed stream admission limit: %d -> %d", before, after)
	}
}

func TestAdaptiveStreamGateWaitingRequestHonorsCancellation(t *testing.T) {
	gate := newAdaptiveStreamGate(1, "stable")
	if _, err := gate.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := gate.acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("queued acquire error = %v, want context cancellation", err)
	}
	active, _, _, waiting := gate.snapshot()
	if active != 1 || waiting != 0 {
		t.Fatalf("gate leaked state after cancellation: active=%d waiting=%d", active, waiting)
	}
	gate.release()
	active, _, _, waiting = gate.snapshot()
	if active != 0 || waiting != 0 {
		t.Fatalf("gate leaked state after release: active=%d waiting=%d", active, waiting)
	}
}

func TestAdaptiveStreamGateQueuesThenReleasesLiveTunnel(t *testing.T) {
	gate := newAdaptiveStreamGate(1, "stable")
	serverConns := make(chan net.Conn, 2)
	base := func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		serverConns <- server
		return client, nil
	}
	dial := withAdaptiveStreamGate(base, gate)
	first, err := dial(context.Background(), "tcp", "example.test:443")
	if err != nil {
		t.Fatal(err)
	}
	secondResult := make(chan net.Conn, 1)
	secondErr := make(chan error, 1)
	go func() {
		conn, dialErr := dial(context.Background(), "tcp", "example.test:443")
		if dialErr != nil {
			secondErr <- dialErr
			return
		}
		secondResult <- conn
	}()
	select {
	case conn := <-secondResult:
		_ = conn.Close()
		t.Fatal("second tunnel bypassed the admission limit")
	case err := <-secondErr:
		t.Fatalf("queued tunnel failed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-secondErr:
		t.Fatalf("queued tunnel failed after release: %v", err)
	case second := <-secondResult:
		_ = second.Close()
	case <-time.After(time.Second):
		t.Fatal("queued tunnel did not start after a slot was released")
	}
	for i := 0; i < 2; i++ {
		select {
		case conn := <-serverConns:
			_ = conn.Close()
		default:
		}
	}
}


func TestAdaptiveStreamGateDoesNotPunishCallerCancellation(t *testing.T) {
	gate := newAdaptiveStreamGate(64, "balanced")
	_, before, _, _ := gate.snapshot()
	gate.observeDial(5*time.Second, context.Canceled)
	_, after, _, _ := gate.snapshot()
	if after != before {
		t.Fatalf("caller cancellation changed limit: %d -> %d", before, after)
	}
}

func TestAdaptiveStreamGateReducesLimitForSlowSuccessfulHandshake(t *testing.T) {
	gate := newAdaptiveStreamGate(64, "balanced")
	_, before, _, _ := gate.snapshot()
	gate.observeDial(adaptiveSevereDial, nil)
	_, after, _, _ := gate.snapshot()
	if after >= before {
		t.Fatalf("slow successful handshake did not lower admission limit: %d -> %d", before, after)
	}
}


func TestAdaptiveStreamGateDoesNotPenalizeCallerDeadlineDuringDial(t *testing.T) {
	gate := newAdaptiveStreamGate(64, "balanced")
	_, before, _, _ := gate.snapshot()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	base := func(ctx context.Context, _, _ string) (net.Conn, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if _, err := withAdaptiveStreamGate(base, gate)(ctx, "tcp", "example.test:443"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("dial error = %v, want caller deadline", err)
	}
	_, after, _, _ := gate.snapshot()
	if after != before {
		t.Fatalf("caller deadline changed limit: %d -> %d", before, after)
	}
}
