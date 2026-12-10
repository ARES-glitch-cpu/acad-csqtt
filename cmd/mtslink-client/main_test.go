package main

import (
	"time"
	"reflect"
	"testing"
)

func TestBatchForChannelSharesAggregateBudget(t *testing.T) {
	tests := []struct {
		name     string
		total    int
		channels int
		want     []int
	}{
		{name: "one channel unchanged", total: 64, channels: 1, want: []int{64}},
		{name: "four channels split evenly", total: 64, channels: 4, want: []int{16, 16, 16, 16}},
		{name: "remainder is distributed", total: 64, channels: 3, want: []int{22, 21, 21}},
		{name: "minimum one packet per channel", total: 2, channels: 4, want: []int{1, 1, 1, 1}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := make([]int, tt.channels)
			for i := range got {
				got[i] = batchForChannel(tt.total, tt.channels, i)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("batch allocation = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBatchForChannelHandlesInvalidIndicesSafely(t *testing.T) {
	if got := batchForChannel(64, 0, 0); got != 64 {
		t.Fatalf("zero channel count produced %d, want 64", got)
	}
	if got := batchForChannel(64, 4, -1); got != 16 {
		t.Fatalf("negative channel index produced %d, want 16", got)
	}
	if got := batchForChannel(0, 4, 3); got != 1 {
		t.Fatalf("zero batch produced %d, want 1", got)
	}
}


func TestChannelStaggerAndRetryDelay(t *testing.T) {
	want := []time.Duration{0, 350 * time.Millisecond, 700 * time.Millisecond, 1050 * time.Millisecond}
	for i, expected := range want {
		index := i + 1
		if got := channelStagger(index); got != expected {
			t.Fatalf("channel %d stagger = %s, want %s", index, got, expected)
		}
		backoff := 2 * time.Second
		if got := channelRetryDelay(index, backoff); got != backoff+expected {
			t.Fatalf("channel %d retry delay = %s, want %s", index, got, backoff+expected)
		}
	}
	if got := channelStagger(0); got != 0 {
		t.Fatalf("invalid channel index stagger = %s, want 0", got)
	}
}
