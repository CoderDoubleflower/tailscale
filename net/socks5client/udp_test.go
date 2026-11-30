// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package socks5client

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"tailscale.com/types/nettype"
)

var _ nettype.PacketConn = (*UDPConn)(nil)

var udpRequestIPv4 = []byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0}

func listenRelay(t *testing.T, network string) (*net.UDPConn, netip.AddrPort) {
	t.Helper()
	ip := net.IP{127, 0, 0, 1}
	if network == "udp6" {
		ip = net.IPv6loopback
	}
	socket, err := net.ListenUDP(network, &net.UDPAddr{IP: ip})
	if err != nil {
		if network == "udp6" {
			t.Skipf("IPv6 UDP loopback unavailable: %v", err)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() { socket.Close() })
	if err := socket.SetDeadline(time.Now().Add(fixtureTimeout)); err != nil {
		t.Fatal(err)
	}
	addr := socket.LocalAddr().(*net.UDPAddr).AddrPort()
	return socket, netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
}

func offerRelay(conn net.Conn, reply []byte) error {
	if err := serveNoAuth(conn, udpRequestIPv4); err != nil {
		return err
	}
	_, err := conn.Write(reply)
	return err
}

func dialRelay(ctx context.Context, addr netip.AddrPort, port uint16) (*net.UDPConn, error) {
	network := "udp4"
	if addr.Addr().Is6() {
		network = "udp6"
	}
	d := net.Dialer{LocalAddr: &net.UDPAddr{Port: int(port)}}
	conn, err := d.DialContext(ctx, network, addr.String())
	if err != nil {
		return nil, err
	}
	return conn.(*net.UDPConn), nil
}

func TestUDPDatagrams(t *testing.T) {
	relay, relayAddr := listenRelay(t, "udp4")
	outsider, _ := listenRelay(t, "udp4")
	release := make(chan struct{})
	cfg := proxyFixture(t, "tcp4", func(conn net.Conn) error {
		reply := binary.BigEndian.AppendUint16([]byte{5, 0, 0, 1, 0, 0, 0, 0}, relayAddr.Port())
		if err := offerRelay(conn, reply); err != nil {
			return err
		}
		// A half-close must terminate the association and wake the reader.
		<-release
		if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
			return err
		}
		return expectEOF(conn)
	})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	cfg.DialUDP = func(ctx context.Context, addr netip.AddrPort, port uint16) (*net.UDPConn, error) {
		if addr != relayAddr || port != 0 {
			t.Errorf("DialUDP(%v, %d), want (%v, 0)", addr, port, relayAddr)
		}
		return dialRelay(ctx, addr, port)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	u, err := newTestClient(t, cfg).UDPAssociate(ctx, "udp6", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	cancel()
	local, ok := u.LocalAddr().(*net.UDPAddr)
	if !ok || local.Port == 0 || local.IP.To4() == nil {
		t.Fatalf("invalid underlying local address %v", u.LocalAddr())
	}
	if err := u.SetDeadline(time.Now().Add(fixtureTimeout)); err != nil {
		t.Fatal(err)
	}
	inner := netip.MustParseAddrPort("[2001:db8::1]:258")
	innerV4 := netip.MustParseAddrPort("192.0.2.1:258")
	innerHeader := []byte{0, 0, 0, 4, 0x20, 1, 0xd, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 2}
	if _, err := u.WriteToUDPAddrPort(nil, innerV4); !errors.Is(err, ErrAddressFamily) {
		t.Fatalf("write to wrong family: %v", err)
	}
	if n, err := u.WriteToUDPAddrPort([]byte("hello"), inner); err != nil || n != 5 {
		t.Fatalf("write returned %d, %v", n, err)
	}
	var outerBuf [128]byte
	n, peer, err := relay.ReadFromUDP(outerBuf[:])
	if err != nil || !bytes.Equal(outerBuf[:n], append(bytes.Clone(innerHeader), "hello"...)) || peer.Port != local.Port {
		t.Fatalf("relay received invalid datagram: %d bytes, %v", n, err)
	}
	if n, err := u.WriteToUDPAddrPort(make([]byte, 65507-len(innerHeader)+1), inner); n != 0 || err == nil {
		t.Fatalf("oversize write returned %d, %v", n, err)
	}
	send := func(socket *net.UDPConn, b []byte) {
		t.Helper()
		if _, err := socket.WriteToUDP(b, peer); err != nil {
			t.Fatal(err)
		}
	}
	send(outsider, append(bytes.Clone(innerHeader), "wrong outer source"...))
	frag := append(bytes.Clone(innerHeader), "fragment"...)
	frag[2] = 1
	send(relay, frag)
	send(relay, []byte{1, 0, 0, 4})
	send(relay, []byte{0, 0, 0, 4, 1})
	send(relay, []byte{0, 0, 0, 3, 1, 'a', 1, 2})
	send(relay, []byte{0, 0, 0, 1, 192, 0, 2, 1, 1, 2})
	if err := u.SetReadDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var payload [8]byte
	if n, _, err := u.ReadFromUDPAddrPort(payload[:]); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read after invalid datagrams returned %d, %v", n, err)
	}
	if err := u.SetReadDeadline(time.Now().Add(fixtureTimeout)); err != nil {
		t.Fatal(err)
	}
	// Exercise the full IPv4 outer limit so SOCKS framing cannot hide truncation.
	send(relay, append(bytes.Clone(innerHeader), make([]byte, 65507-len(innerHeader))...))
	if n, src, err := u.ReadFromUDPAddrPort(payload[:]); n != 0 || !errors.Is(err, ErrDatagramTruncated) || src != inner {
		t.Fatalf("truncated read returned %d, %v, %v", n, src, err)
	}
	send(relay, append(bytes.Clone(innerHeader), "reply"...))
	if n, src, err := u.ReadFromUDPAddrPort(payload[:]); err != nil || src != inner || string(payload[:n]) != "reply" {
		t.Fatalf("read returned %q, %v, %v", payload[:n], src, err)
	}
	send(relay, innerHeader)
	if n, src, err := u.ReadFromUDPAddrPort(nil); err != nil || n != 0 || src != inner {
		t.Fatalf("empty datagram returned %d, %v, %v", n, src, err)
	}
	if err := u.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	readDone := startPacketRead(u)
	close(release)
	waitPacketRead(t, readDone, ErrAssociationClosed)
	waitAssociation(t, u)
	if _, err := u.WriteToUDPAddrPort(nil, inner); !errors.Is(err, ErrAssociationClosed) {
		t.Fatalf("write after control EOF: %v", err)
	}
}

func startPacketRead(u *UDPConn) <-chan error {
	result := make(chan error, 1)
	go func() {
		var b [64]byte
		_, _, err := u.ReadFromUDPAddrPort(b[:])
		result <- err
	}()
	return result
}

func waitPacketRead(t *testing.T, result <-chan error, wantErr error) {
	t.Helper()
	select {
	case err := <-result:
		if !errors.Is(err, wantErr) {
			t.Fatalf("read returned %v, want %v", err, wantErr)
		}
	case <-time.After(fixtureTimeout):
		t.Fatal("blocked UDP read did not exit")
	}
}

func waitAssociation(t *testing.T, u *UDPConn) {
	t.Helper()
	select {
	case <-u.Done():
	case <-time.After(fixtureTimeout):
		t.Fatal("association did not shut down")
	}
}

func TestIPv6RelayAndConcurrentClose(t *testing.T) {
	relay, relayAddr := listenRelay(t, "udp6")
	probe, localAddr := listenRelay(t, "udp6")
	probe.Close()
	cfg := proxyFixture(t, "tcp4", func(conn net.Conn) error {
		reply := append([]byte{5, 0, 0, 4}, net.IPv6loopback...)
		if err := offerRelay(conn, binary.BigEndian.AppendUint16(reply, relayAddr.Port())); err != nil {
			return err
		}
		return expectEOF(conn)
	})
	cfg.DialUDP = func(ctx context.Context, addr netip.AddrPort, port uint16) (*net.UDPConn, error) {
		if addr != relayAddr || port != localAddr.Port() {
			t.Errorf("DialUDP(%v, %d), want (%v, %d)", addr, port, relayAddr, localAddr.Port())
		}
		return dialRelay(ctx, addr, port)
	}
	u, err := newTestClient(t, cfg).UDPAssociate(t.Context(), "udp4", localAddr.Port())
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if got := u.LocalAddr().(*net.UDPAddr).AddrPort(); got != localAddr {
		t.Errorf("LocalAddr = %v, want %v", got, localAddr)
	}
	inner := netip.MustParseAddrPort("192.0.2.1:258")
	if n, err := u.WriteToUDPAddrPort([]byte{7}, inner); err != nil || n != 1 {
		t.Fatalf("IPv4 write over IPv6 relay returned %d, %v", n, err)
	}
	var buf [32]byte
	n, peer, err := relay.ReadFromUDP(buf[:])
	if err != nil || !bytes.Equal(buf[:n], []byte{0, 0, 0, 1, 192, 0, 2, 1, 1, 2, 7}) {
		t.Fatalf("IPv6 relay read returned %d bytes, %v", n, err)
	}
	if _, err := relay.WriteToUDP(buf[:n], peer); err != nil {
		t.Fatal(err)
	}
	if err := u.SetReadDeadline(time.Now().Add(fixtureTimeout)); err != nil {
		t.Fatal(err)
	}
	if n, src, err := u.ReadFromUDPAddrPort(buf[:]); err != nil || n != 1 || src != inner || buf[0] != 7 {
		t.Fatalf("IPv4 read over IPv6 relay returned %d, %v, %v", n, src, err)
	}
	if err := u.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	readDone := startPacketRead(u)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := u.Close(); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
	}
	wg.Wait()
	waitPacketRead(t, readDone, net.ErrClosed)
	waitAssociation(t, u)
	if err := u.SetWriteDeadline(time.Time{}); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("deadline after Close: %v", err)
	}
}

func TestUDPAssociateLinkLocalRelay(t *testing.T) {
	proxy := netip.MustParseAddrPort("[fe80::1%test-zone]:1080")
	dialErr := errors.New("stop before opening a UDP socket")
	for _, tc := range []struct {
		name string
		ip   netip.Addr
		want netip.AddrPort
	}{
		{"proxy address", netip.MustParseAddr("fe80::1"), netip.MustParseAddrPort("[fe80::1%test-zone]:258")},
		{"different address", netip.MustParseAddr("fe80::2"), netip.AddrPort{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := net.Pipe()
			result := make(chan error, 1)
			go func() {
				defer server.Close()
				request := appendAddr([]byte{5, 3, 0}, netip.AddrPortFrom(netip.IPv6Unspecified(), 0))
				if err := serveNoAuth(server, request); err != nil {
					result <- err
					return
				}
				result <- writeFull(server, appendAddr([]byte{5, 0, 0}, netip.AddrPortFrom(tc.ip, 258)))
			}()
			t.Cleanup(func() {
				client.Close()
				if err := <-result; err != nil {
					t.Errorf("proxy fixture: %v", err)
				}
			})
			var got netip.AddrPort
			cfg := Config{
				ProxyAddr: proxy,
				DialTCP: func(_ context.Context, network, addr string) (net.Conn, error) {
					if network != "tcp6" || addr != proxy.String() {
						t.Errorf("DialTCP(%q, %q), want (tcp6, %v)", network, addr, proxy)
					}
					return client, nil
				},
				DialUDP: func(_ context.Context, relay netip.AddrPort, _ uint16) (*net.UDPConn, error) {
					got = relay
					return nil, dialErr
				},
			}
			u, err := newTestClient(t, cfg).UDPAssociate(t.Context(), "udp4", 0)
			if u != nil {
				u.Close()
				t.Fatalf("association unexpectedly succeeded")
			}
			if got != tc.want {
				t.Errorf("relay passed to DialUDP = %v, want %v", got, tc.want)
			}
			if tc.want.IsValid() {
				if !errors.Is(err, dialErr) {
					t.Fatalf("associate returned %v, want %v", err, dialErr)
				}
			} else if err == nil || !strings.Contains(err.Error(), "invalid UDP relay endpoint") {
				t.Fatalf("associate returned %v, want invalid UDP relay endpoint", err)
			}
		})
	}
}

func TestUDPAssociateRejectsBadRelay(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reply   []byte
		errText string
	}{
		{"domain", []byte{5, 0, 0, 3, 4, 't', 'e', 's', 't', 1, 2}, "domain UDP relay"},
		{"zero port", []byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}, "invalid UDP relay"},
		{"multicast", []byte{5, 0, 0, 1, 224, 0, 0, 1, 1, 2}, "invalid UDP relay"},
		{"wrong wildcard family", []byte{5, 0, 0, 4, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 2}, "address does not match"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := proxyFixture(t, "tcp4", func(conn net.Conn) error {
				if err := offerRelay(conn, tc.reply); err != nil {
					return err
				}
				return expectEOF(conn)
			})
			cfg.DialUDP = func(context.Context, netip.AddrPort, uint16) (*net.UDPConn, error) {
				t.Error("unexpected UDP dial")
				return nil, errors.New("unexpected dial")
			}
			u, err := newTestClient(t, cfg).UDPAssociate(t.Context(), "udp4", 0)
			if u != nil {
				u.Close()
			}
			if err == nil || !strings.Contains(err.Error(), tc.errText) {
				t.Fatalf("associate returned %v, want %q", err, tc.errText)
			}
		})
	}
}

func TestUDPAssociateClosesBothSocketsOnCancellation(t *testing.T) {
	_, relayAddr := listenRelay(t, "udp4")
	cfg := proxyFixture(t, "tcp4", func(conn net.Conn) error {
		reply := binary.BigEndian.AppendUint16([]byte{5, 0, 0, 1, 127, 0, 0, 1}, relayAddr.Port())
		if err := offerRelay(conn, reply); err != nil {
			return err
		}
		return expectEOF(conn)
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var socket *net.UDPConn
	cfg.DialUDP = func(ctx context.Context, relay netip.AddrPort, port uint16) (*net.UDPConn, error) {
		var err error
		socket, err = dialRelay(ctx, relay, port)
		cancel()
		return socket, err
	}
	u, err := newTestClient(t, cfg).UDPAssociate(ctx, "udp4", 0)
	if u != nil {
		u.Close()
	}
	if !errors.Is(err, context.Canceled) || socket == nil {
		t.Fatalf("association returned %v, socket opened=%t", err, socket != nil)
	}
	if _, err := socket.Write([]byte("closed")); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("failed association leaked UDP socket: %v", err)
	}
}
