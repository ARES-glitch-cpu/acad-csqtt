package main

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestSOCKSUDPAssociationRecoversWithoutChangingLocalPort(t *testing.T) {
	localTCP, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer localTCP.Close()

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	firstPeer := make(chan net.Conn, 1)
	factory := func(context.Context) (net.Conn, net.Conn, error) {
		clientControl, serverControl := net.Pipe()
		relayServer, listenErr := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if listenErr != nil {
			_ = clientControl.Close()
			_ = serverControl.Close()
			return nil, nil, listenErr
		}
		relayClient, dialErr := net.DialUDP("udp4", nil, relayServer.LocalAddr().(*net.UDPAddr))
		if dialErr != nil {
			_ = clientControl.Close()
			_ = serverControl.Close()
			_ = relayServer.Close()
			return nil, nil, dialErr
		}
		go func() {
			buffer := make([]byte, 65535)
			for {
				n, source, readErr := relayServer.ReadFromUDP(buffer)
				if readErr != nil {
					return
				}
				_, _ = relayServer.WriteToUDP(buffer[:n], source)
			}
		}()
		go func() {
			_, _ = io.Copy(io.Discard, serverControl)
			_ = serverControl.Close()
			_ = relayServer.Close()
		}()
		if calls.Add(1) == 1 {
			firstPeer <- serverControl
		}
		return clientControl, relayClient, nil
	}

	go func() {
		conn, acceptErr := localTCP.Accept()
		if acceptErr == nil {
			serveSOCKS(parent, conn, func(context.Context, string, string) (net.Conn, error) {
				return nil, io.EOF
			}, factory)
		}
	}()

	clientUDP, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer clientUDP.Close()

	clientControl, err := net.DialTimeout("tcp4", localTCP.Addr().String(), 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer clientControl.Close()
	_ = clientControl.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := clientControl.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	var method [2]byte
	if _, err := io.ReadFull(clientControl, method[:]); err != nil || method != [2]byte{5, 0} {
		t.Fatalf("SOCKS greeting reply %v: %v", method, err)
	}
	clientPort := clientUDP.LocalAddr().(*net.UDPAddr).Port
	request := []byte{5, 3, 0, 1, 127, 0, 0, 1, byte(clientPort >> 8), byte(clientPort)}
	if _, err := clientControl.Write(request); err != nil {
		t.Fatal(err)
	}
	var bindReply [10]byte
	if _, err := io.ReadFull(clientControl, bindReply[:]); err != nil {
		t.Fatal(err)
	}
	if bindReply[0] != 5 || bindReply[1] != 0 {
		t.Fatalf("UDP ASSOCIATE failed: %v", bindReply)
	}
	localPort := int(bindReply[8])<<8 | int(bindReply[9])

	sendAndExpect := func(value string) {
		t.Helper()
		packet := append([]byte{0, 0, 0, 1, 8, 8, 8, 8, 1, 187}, []byte(value)...)
		if _, err := clientUDP.WriteToUDP(packet, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: localPort}); err != nil {
			t.Fatal(err)
		}
		_ = clientUDP.SetReadDeadline(time.Now().Add(4 * time.Second))
		buffer := make([]byte, 65535)
		n, _, readErr := clientUDP.ReadFromUDP(buffer)
		if readErr != nil {
			t.Fatalf("UDP relay did not return %q: %v", value, readErr)
		}
		if string(buffer[:n]) != string(packet) {
			t.Fatalf("UDP relay returned %q, want %q", buffer[:n], packet)
		}
	}

	sendAndExpect("first")
	select {
	case first := <-firstPeer:
		_ = first.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("first UDP control connection was not created")
	}

	deadline := time.Now().Add(4 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if calls.Load() < 2 {
		t.Fatal("UDP association was not recreated after the upstream control connection closed")
	}

	// The second datagram uses the same SOCKS UDP port returned by the first
	// association, proving that the application does not need to re-associate.
	sendAndExpect("after-recovery")
}


func TestSOCKSUDPAssociationWaitStopsWhenClientClosesControlSocket(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	client, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}

	parent, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	factoryStarted := make(chan struct{})
	finished := make(chan struct{})
	factory := func(ctx context.Context) (net.Conn, net.Conn, error) {
		close(factoryStarted)
		<-ctx.Done()
		return nil, nil, ctx.Err()
	}
	go func() {
		defer close(finished)
		serveSOCKSUDP(parent, server, "127.0.0.1", 0, factory, func(byte) {
			// A closed application control socket should cancel the pending
			// association, not attempt to send a SOCKS failure reply.
		})
	}()

	select {
	case <-factoryStarted:
	case <-time.After(time.Second):
		_ = server.Close()
		t.Fatal("UDP association factory did not start")
	}
	_ = client.Close()

	select {
	case <-finished:
	case <-time.After(time.Second):
		_ = server.Close()
		t.Fatal("UDP association continued waiting after the client closed its control socket")
	}
	_ = server.Close()
}

// A temporary outage during the first UDP ASSOCIATE must not permanently
// fail the client. The proxy retries until a VP8Channel becomes available.
func TestSOCKSUDPAssociationRetriesInitialUpstreamFailure(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()

	var calls atomic.Int32
	serverEnds := make(chan net.Conn, 2)
	factory := func(context.Context) (net.Conn, net.Conn, error) {
		if calls.Add(1) == 1 {
			return nil, nil, errors.New("temporary all-channel outage")
		}
		controlClient, controlServer := net.Pipe()
		relayClient, relayServer := net.Pipe()
		serverEnds <- controlServer
		serverEnds <- relayServer
		go func() { _, _ = io.Copy(io.Discard, controlServer); _ = controlServer.Close() }()
		return controlClient, relayClient, nil
	}

	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr == nil {
			serveSOCKS(parent, conn, func(context.Context, string, string) (net.Conn, error) {
				return nil, io.EOF
			}, factory)
		}
	}()

	client, err := net.DialTimeout("tcp4", listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(4 * time.Second))
	if _, err := client.Write([]byte{5, 1, 0}); err != nil {
		t.Fatal(err)
	}
	var method [2]byte
	if _, err := io.ReadFull(client, method[:]); err != nil || method != [2]byte{5, 0} {
		t.Fatalf("SOCKS greeting reply %v: %v", method, err)
	}
	if _, err := client.Write([]byte{5, 3, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
		t.Fatal(err)
	}
	var bindReply [10]byte
	if _, err := io.ReadFull(client, bindReply[:]); err != nil {
		t.Fatalf("UDP ASSOCIATE did not survive the initial outage: %v", err)
	}
	if bindReply[0] != 5 || bindReply[1] != 0 {
		t.Fatalf("UDP ASSOCIATE reply = %v, want success after retry", bindReply)
	}
	if localPort := int(bindReply[8])<<8 | int(bindReply[9]); localPort == 0 {
		t.Fatal("UDP ASSOCIATE returned an empty local relay port")
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("factory calls = %d, want retry after the first failure", got)
	}
	_ = client.Close()
	for i := 0; i < 2; i++ {
		select {
		case conn := <-serverEnds:
			_ = conn.Close()
		case <-time.After(time.Second):
			t.Fatal("upstream test connection was not created")
		}
	}
}
