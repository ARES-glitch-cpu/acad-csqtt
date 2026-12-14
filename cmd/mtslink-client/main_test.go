package main

import (
	"context"
	"io"
	"net"
	"reflect"
	"testing"
	"time"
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


func TestSocks5DialContextConnectsDomainName(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	serverErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		var greeting [3]byte
		if _, err := io.ReadFull(conn, greeting[:]); err != nil {
			serverErr <- err
			return
		}
		if greeting != [3]byte{0x05, 0x01, 0x00} {
			serverErr <- io.ErrUnexpectedEOF
			return
		}
		if _, err := conn.Write([]byte{0x05, 0x00}); err != nil {
			serverErr <- err
			return
		}
		var header [4]byte
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			serverErr <- err
			return
		}
		if header != [4]byte{0x05, 0x01, 0x00, 0x03} {
			serverErr <- io.ErrUnexpectedEOF
			return
		}
		var hostLength [1]byte
		if _, err := io.ReadFull(conn, hostLength[:]); err != nil {
			serverErr <- err
			return
		}
		host := make([]byte, int(hostLength[0])+2)
		if _, err := io.ReadFull(conn, host); err != nil {
			serverErr <- err
			return
		}
		if string(host[:len(host)-2]) != "probe.invalid" || host[len(host)-2] != 0x01 || host[len(host)-1] != 0xbb {
			serverErr <- io.ErrUnexpectedEOF
			return
		}
		if _, err := conn.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0x12, 0x34}); err != nil {
			serverErr <- err
			return
		}
		_, err = conn.Write([]byte("hello"))
		serverErr <- err
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := socks5DialContext(ctx, listener.Addr().String(), "probe.invalid:443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 5)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatal(err)
	}
	if string(buf) != "hello" {
		t.Fatalf("unexpected tunnel payload %q", buf)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestSocks5DialContextRejectsUnsupportedAuthentication(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		var greeting [3]byte
		_, _ = io.ReadFull(conn, greeting[:])
		_, _ = conn.Write([]byte{0x05, 0x02})
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	conn, err := socks5DialContext(ctx, listener.Addr().String(), "probe.invalid:443")
	if err == nil {
		_ = conn.Close()
		t.Fatal("SOCKS5 proxy requiring authentication was accepted")
	}
}
