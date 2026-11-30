// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package socks5client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// ErrAssociationClosed means the proxy closed the TCP control connection.
var ErrAssociationClosed = errors.New("socks5: UDP association closed by proxy")

// ErrDatagramTruncated means a datagram exceeded the supplied read buffer.
// The datagram is discarded in full.
var ErrDatagramTruncated = errors.New("socks5: datagram exceeds read buffer")

const (
	udpOpen = iota
	udpClosedLocally
	udpClosedByProxy
)

// A full-size buffer prevents the kernel from truncating ordinary IPv4 or IPv6
// UDP packets before we can compare the unwrapped payload to the caller buffer.
var udpBufferPool = sync.Pool{New: func() any { return new([1 << 16]byte) }}

// UDPConn is a packet connection over one SOCKS5 UDP association. Its methods
// may be called concurrently. An association is never automatically replaced.
type UDPConn struct {
	control   net.Conn
	socket    *net.UDPConn
	network   string
	maxPacket int
	done      chan struct{}
	closeOnce sync.Once
	state     atomic.Uint32
}

// UDPAssociate opens a UDP association. network ("udp", "udp4", or "udp6")
// selects the inner packet family, independently of the proxy and relay family.
func (c *Client) UDPAssociate(ctx context.Context, network string, localPort uint16) (*UDPConn, error) {
	if network != "udp" && network != "udp4" && network != "udp6" {
		return nil, net.UnknownNetworkError(network)
	}
	if c.cfg.DialUDP == nil {
		return nil, errors.New("socks5: DialUDP callback is required for UDP association")
	}
	var socket *net.UDPConn
	var relay netip.AddrPort
	control, err := c.establish(ctx, cmdUDPAssociate, nil, func(ctx context.Context, conn net.Conn, bound netip.AddrPort) error {
		ip := bound.Addr()
		if ip.IsUnspecified() {
			peer, ok := conn.RemoteAddr().(*net.TCPAddr)
			if !ok || peer == nil {
				return errors.New("socks5: wildcard relay requires a numeric TCP peer")
			}
			peerIP := peer.AddrPort().Addr().Unmap()
			if !peerIP.IsValid() || peerIP.Is4() != ip.Is4() {
				return fmt.Errorf("socks5: wildcard relay and control peer: %w", ErrAddressFamily)
			}
			ip = peerIP
		} else if ip.Is6() && ip.IsLinkLocalUnicast() {
			// SOCKS5 carries no zone. Reuse the configured scope only if
			// the relay IP matches the proxy IP exactly.
			if proxy := c.cfg.ProxyAddr.Addr(); ip == proxy.WithZone("") {
				ip = proxy
			}
		}
		relay = netip.AddrPortFrom(ip, bound.Port())
		if !validEndpoint(relay) {
			return errors.New("socks5: invalid UDP relay endpoint")
		}
		var err error
		socket, err = c.cfg.DialUDP(ctx, relay, localPort)
		if err != nil {
			return fmt.Errorf("socks5: dial UDP relay: %w", err)
		}
		if socket == nil {
			return errors.New("socks5: DialUDP returned a nil connection")
		}
		peer, ok := socket.RemoteAddr().(*net.UDPAddr)
		if !ok || peer == nil || peer.AddrPort().Addr().Unmap().WithZone("") != ip.WithZone("") || peer.Port != int(relay.Port()) {
			return errors.New("socks5: DialUDP must return a socket connected to the UDP relay")
		}
		return nil
	})
	if err != nil {
		if socket != nil {
			socket.Close()
		}
		return nil, err
	}
	// The UDP length field includes its 8-byte header. IPv4 also counts
	// the IP header against its 16-bit total packet length.
	maxPacket := 65535 - 8
	if relay.Addr().Is4() {
		maxPacket -= 20
	}
	u := &UDPConn{control: control, socket: socket, network: network, maxPacket: maxPacket, done: make(chan struct{})}
	go func() {
		io.Copy(io.Discard, control)
		u.shutdown(udpClosedByProxy)
	}()
	return u, nil
}

// ReadFromUDPAddrPort reads a packet and returns its payload and inner source.
// Malformed packets and packets with an unsupported source family are dropped.
func (u *UDPConn) ReadFromUDPAddrPort(p []byte) (int, netip.AddrPort, error) {
	buf := udpBufferPool.Get().(*[1 << 16]byte)
	defer udpBufferPool.Put(buf)
	for {
		if err := u.closedError(); err != nil {
			return 0, netip.AddrPort{}, err
		}
		n, err := u.socket.Read(buf[:])
		if err = u.operationError(err); err != nil {
			return 0, netip.AddrPort{}, err
		}
		if n < 4 || n > u.maxPacket || buf[0] != 0 || buf[1] != 0 || buf[2] != 0 {
			continue
		}
		addrBytes := addrLen(buf[3])
		headerLen := 4 + addrBytes + 2
		if addrBytes == 0 || n < headerLen {
			continue
		}
		src := numericAddr(buf[4:headerLen], addrBytes)
		if src.Port() == 0 || src.Addr().IsUnspecified() || !matchesFamily(u.network, src.Addr()) {
			continue
		}
		payload := buf[headerLen:n]
		if len(payload) > len(p) {
			return 0, src, ErrDatagramTruncated
		}
		return copy(p, payload), src, nil
	}
}

// WriteToUDPAddrPort sends a packet to a numeric inner destination.
func (u *UDPConn) WriteToUDPAddrPort(p []byte, dst netip.AddrPort) (int, error) {
	if err := u.closedError(); err != nil {
		return 0, err
	}
	ip := dst.Addr().Unmap()
	if !ip.IsValid() || ip.IsUnspecified() || dst.Port() == 0 {
		return 0, errors.New("socks5: invalid UDP destination")
	}
	if ip.Zone() != "" || !matchesFamily(u.network, ip) {
		return 0, ErrAddressFamily
	}
	dst = netip.AddrPortFrom(ip, dst.Port())
	headerLen := 22
	if ip.Is4() {
		headerLen = 10
	}
	if len(p) > u.maxPacket-headerLen {
		return 0, errors.New("socks5: encapsulated datagram exceeds relay UDP size limit")
	}
	buf := udpBufferPool.Get().(*[1 << 16]byte)
	defer udpBufferPool.Put(buf)
	clear(buf[:3])
	packet := appendAddr(buf[:3], dst)
	packet = append(packet, p...)
	n, err := u.socket.Write(packet)
	if err = u.operationError(err); err != nil {
		return 0, err
	}
	if n != len(packet) {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}

// LocalAddr returns the underlying socket's local *net.UDPAddr.
func (u *UDPConn) LocalAddr() net.Addr { return u.socket.LocalAddr() }

// SetDeadline sets both deadlines on the underlying UDP socket.
func (u *UDPConn) SetDeadline(t time.Time) error { return u.operationError(u.socket.SetDeadline(t)) }

// SetReadDeadline sets the read deadline on the underlying UDP socket.
func (u *UDPConn) SetReadDeadline(t time.Time) error {
	return u.operationError(u.socket.SetReadDeadline(t))
}

// SetWriteDeadline sets the write deadline on the underlying UDP socket.
func (u *UDPConn) SetWriteDeadline(t time.Time) error {
	return u.operationError(u.socket.SetWriteDeadline(t))
}

// Done is closed when the association shuts down and both sockets are closed.
func (u *UDPConn) Done() <-chan struct{} { return u.done }

// Close releases both sockets. It can be called more than once. If Close and
// control EOF race, whichever starts shutdown determines the terminal error.
func (u *UDPConn) Close() error {
	u.shutdown(udpClosedLocally)
	return nil
}

func (u *UDPConn) shutdown(state uint32) {
	u.closeOnce.Do(func() {
		// Publish the reason before the socket close wakes blocked operations.
		u.state.Store(state)
		u.socket.Close()
		u.control.Close()
		close(u.done)
	})
}

func (u *UDPConn) closedError() error {
	switch u.state.Load() {
	case udpClosedLocally:
		return net.ErrClosed
	case udpClosedByProxy:
		return ErrAssociationClosed
	default:
		return nil
	}
}

func (u *UDPConn) operationError(err error) error {
	if closed := u.closedError(); closed != nil {
		return closed
	}
	return err
}
