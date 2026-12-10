package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"
)

const (
	mtsUDPReconnectInitial = 250 * time.Millisecond
	mtsUDPReconnectMaximum = 8 * time.Second
	mtsUDPQueueSize         = 128
)

type mtsUDPAssociation struct {
	control net.Conn
	relay   net.Conn
}

type mtsUDPAssociationFailure struct {
	association *mtsUDPAssociation
	err         error
}

// serveSOCKSUDP keeps the client-facing UDP port alive while replacing a
// failed upstream SOCKS UDP association. DNS/QUIC clients therefore do not
// need a new SOCKS UDP ASSOCIATE after a temporary VP8Channel relay failure.
// connectInitialMTSUDPAssociation keeps trying while the SOCKS client still
// owns its control connection. A temporary outage of every VP8Channel must
// not turn a recoverable UDP ASSOCIATE into an immediate SOCKS failure.
func connectInitialMTSUDPAssociation(
	ctx context.Context,
	factory udpAssociationFactory,
) (net.Conn, net.Conn, error) {
	delay := mtsUDPReconnectInitial
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}

		control, relay, err := factory(ctx)
		if err == nil && control != nil && relay != nil {
			return control, relay, nil
		}
		if control != nil {
			_ = control.Close()
		}
		if relay != nil {
			_ = relay.Close()
		}
		if err == nil {
			err = fmt.Errorf("upstream UDP association returned an empty connection")
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}

		log.Printf("MTS Link initial UDP association failed; keeping the SOCKS request open and retrying in %s: %v", delay, err)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return nil, nil, ctx.Err()
		case <-timer.C:
		}

		delay *= 2
		if delay > mtsUDPReconnectMaximum {
			delay = mtsUDPReconnectMaximum
		}
	}
}

func serveSOCKSUDP(
	parent context.Context,
	clientControl net.Conn,
	requestedHost string,
	requestedPort int,
	factory udpAssociationFactory,
	reply func(byte),
) {
	remoteTCP, ok := clientControl.RemoteAddr().(*net.TCPAddr)
	if !ok || remoteTCP.IP == nil {
		reply(1)
		return
	}
	localRelay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		reply(1)
		return
	}
	defer localRelay.Close()

	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	// Observe the application's TCP control socket before waiting for a
	// recovering upstream endpoint. A browser may close UDP ASSOCIATE while
	// every VP8Channel is cooling down; that must cancel the wait immediately.
	go func() {
		var one [1]byte
		_, readErr := clientControl.Read(one[:])
		if readErr == nil {
			readErr = io.EOF
		}
		cancel()
	}()

	upstreamControl, upstreamRelay, err := connectInitialMTSUDPAssociation(ctx, factory)
	if err != nil {
		// The client closed its control socket or the helper is stopping.
		// Do not send a misleading SOCKS failure after cancellation.
		if upstreamControl != nil {
			_ = upstreamControl.Close()
		}
		if upstreamRelay != nil {
			_ = upstreamRelay.Close()
		}
		return
	}

	bound, ok := localRelay.LocalAddr().(*net.UDPAddr)
	if !ok || bound.Port < 1 || bound.Port > 65535 {
		_ = upstreamControl.Close()
		_ = upstreamRelay.Close()
		reply(1)
		return
	}
	response := []byte{5, 0, 0, 1, 127, 0, 0, 1, byte(bound.Port >> 8), byte(bound.Port)}
	if _, err := clientControl.Write(response); err != nil {
		_ = upstreamControl.Close()
		_ = upstreamRelay.Close()
		return
	}

	current := &mtsUDPAssociation{control: upstreamControl, relay: upstreamRelay}
	var associationMu sync.RWMutex
	failures := make(chan mtsUDPAssociationFailure, 8)
	sessionChanged := make(chan struct{}, 1)
	outbound := make(chan []byte, mtsUDPQueueSize)
	var peerMu sync.RWMutex
	var lastPeer *net.UDPAddr

	reportFailure := func(association *mtsUDPAssociation, cause error) {
		select {
		case failures <- mtsUDPAssociationFailure{association: association, err: cause}:
		default:
			// A second reader may notice the same close; the first queued
			// failure is sufficient to drive recovery.
		}
	}

	startReaders := func(association *mtsUDPAssociation) {
		go func() {
			var one [1]byte
			_, readErr := association.control.Read(one[:])
			if readErr == nil {
				readErr = io.EOF
			}
			reportFailure(association, fmt.Errorf("upstream UDP control connection closed: %w", readErr))
		}()
		go func() {
			buffer := make([]byte, 65535)
			for {
				n, readErr := association.relay.Read(buffer)
				if readErr != nil {
					reportFailure(association, fmt.Errorf("upstream UDP relay read failed: %w", readErr))
					return
				}
				peerMu.RLock()
				peer := lastPeer
				peerMu.RUnlock()
				if peer != nil {
					if _, writeErr := localRelay.WriteToUDP(buffer[:n], peer); writeErr != nil && ctx.Err() == nil {
						log.Printf("MTS Link local UDP delivery failed: %v", writeErr)
					}
				}
			}
		}()
	}

	// Receive datagrams from the application and preserve the local relay port.
	go func() {
		buffer := make([]byte, 65535)
		for {
			n, source, readErr := localRelay.ReadFromUDP(buffer)
			if readErr != nil {
				if ctx.Err() == nil {
					log.Printf("MTS Link local UDP socket failed: %v", readErr)
				}
				return
			}
			if !source.IP.Equal(remoteTCP.IP) {
				continue
			}
			if requestedPort != 0 && source.Port != requestedPort {
				continue
			}
			if requestedHost != "" {
				requestedIP := net.ParseIP(requestedHost)
				if requestedIP != nil && !requestedIP.IsUnspecified() && !requestedIP.Equal(source.IP) {
					continue
				}
			}
			peerMu.Lock()
			copyAddr := *source
			copyAddr.IP = append(net.IP(nil), source.IP...)
			lastPeer = &copyAddr
			peerMu.Unlock()

			packet := append([]byte(nil), buffer[:n]...)
			if response, handled := ipv4OnlyDNSNoData(packet); handled {
				if _, writeErr := localRelay.WriteToUDP(response, source); writeErr != nil && ctx.Err() == nil {
					log.Printf("MTS Link local DNS fallback failed: %v", writeErr)
				}
				continue
			}
			select {
			case outbound <- packet:
			default:
				// UDP is best-effort. A bounded queue prevents an outage from
				// turning into unbounded memory growth.
			}
		}
	}()

	// Keep queued datagrams while the upstream association is being replaced.
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case packet := <-outbound:
				for {
					associationMu.RLock()
					association := current
					if association != nil {
						_, writeErr := association.relay.Write(packet)
						associationMu.RUnlock()
						if writeErr != nil {
							reportFailure(association, fmt.Errorf("upstream UDP relay write failed: %w", writeErr))
						}
						break
					}
					associationMu.RUnlock()
					select {
					case <-sessionChanged:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()

	startReaders(current)
	reconnectDelay := mtsUDPReconnectInitial
	for {
		select {
		case <-ctx.Done():
			associationMu.Lock()
			old := current
			current = nil
			associationMu.Unlock()
			if old != nil {
				_ = old.control.Close()
				_ = old.relay.Close()
			}
			return

		case failure := <-failures:
			associationMu.Lock()
			if current != failure.association {
				associationMu.Unlock()
				continue
			}
			current = nil
			_ = failure.association.control.Close()
			_ = failure.association.relay.Close()
			associationMu.Unlock()

			log.Printf("MTS Link UDP relay lost; keeping the local UDP port and reconnecting: %v", failure.err)
			for {
				timer := time.NewTimer(reconnectDelay)
				select {
				case <-ctx.Done():
					if !timer.Stop() {
						select {
						case <-timer.C:
						default:
						}
					}
					return
				case <-timer.C:
				}

				nextControl, nextRelay, reconnectErr := factory(ctx)
				if reconnectErr == nil && nextControl != nil && nextRelay != nil {
					replacement := &mtsUDPAssociation{control: nextControl, relay: nextRelay}
					associationMu.Lock()
					if ctx.Err() != nil {
						associationMu.Unlock()
						_ = nextControl.Close()
						_ = nextRelay.Close()
						return
					}
					current = replacement
					associationMu.Unlock()
					select {
					case sessionChanged <- struct{}{}:
					default:
					}
					startReaders(replacement)
					log.Printf("MTS Link UDP relay recovered; local SOCKS UDP port is unchanged")
					reconnectDelay = mtsUDPReconnectInitial
					break
				}
				if reconnectErr == nil {
					reconnectErr = fmt.Errorf("upstream UDP association returned an empty connection")
				}
				if nextControl != nil {
					_ = nextControl.Close()
				}
				if nextRelay != nil {
					_ = nextRelay.Close()
				}
				log.Printf("MTS Link UDP relay reconnect failed; retrying in %s: %v", reconnectDelay, reconnectErr)
				reconnectDelay *= 2
				if reconnectDelay > mtsUDPReconnectMaximum {
					reconnectDelay = mtsUDPReconnectMaximum
				}
			}
		}
	}
}
