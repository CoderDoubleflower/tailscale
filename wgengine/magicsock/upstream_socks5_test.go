// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build !ts_omit_outboundproxy

package magicsock

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	wgconn "github.com/tailscale/wireguard-go/conn"
	"tailscale.com/derp/derphttp"
	"tailscale.com/health"
	"tailscale.com/net/batching"
	"tailscale.com/net/netmon"
	"tailscale.com/net/netns"
	"tailscale.com/net/packet"
	"tailscale.com/net/socks5client"
	"tailscale.com/net/stun"
	"tailscale.com/tailcfg"
	"tailscale.com/tstime/mono"
	"tailscale.com/types/key"
	"tailscale.com/types/views"
	"tailscale.com/util/eventbus/eventbustest"
	"tailscale.com/util/usermetric"
)

type magicsockSOCKSFixture struct {
	listener net.Listener
	udp      *net.UDPConn
	allowUDP atomic.Bool
	attempts atomic.Int32
	stuns    atomic.Int32
	connects atomic.Int32
	controls chan net.Conn
	mapped   atomic.Uint32
	derpPort int
}

func newMagicsockSOCKSFixture(t *testing.T, derpPort int) *magicsockSOCKSFixture {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { udp.Close() })
	f := &magicsockSOCKSFixture{listener: ln, udp: udp, controls: make(chan net.Conn, 64), derpPort: derpPort}
	f.mapped.Store(37001)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.handleTCP(c)
		}
	}()
	go f.handleUDP()
	return f
}

func (f *magicsockSOCKSFixture) handleTCP(c net.Conn) {
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	var buf [10]byte
	if _, err := io.ReadFull(c, buf[:2]); err != nil || buf[0] != 5 || buf[1] == 0 || buf[1] > 10 {
		return
	}
	if _, err := io.ReadFull(c, buf[:buf[1]]); err != nil {
		return
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return
	}
	if _, err := io.ReadFull(c, buf[:4]); err != nil || buf[0] != 5 || buf[3] != 1 {
		return
	}
	if _, err := io.ReadFull(c, buf[4:]); err != nil {
		return
	}
	switch buf[1] {
	case 3: // UDP ASSOCIATE
		f.attempts.Add(1)
		reply := []byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}
		if !f.allowUDP.Load() {
			reply[1] = 7
			c.Write(reply)
			return
		}
		binary.BigEndian.PutUint16(reply[8:], uint16(f.udp.LocalAddr().(*net.UDPAddr).Port))
		if _, err := c.Write(reply); err != nil {
			return
		}
		c.SetDeadline(time.Time{})
		f.controls <- c
		io.Copy(io.Discard, c)
	case 1: // CONNECT, restricted to the local test DERP server.
		if !bytes.Equal(buf[4:8], []byte{127, 0, 0, 1}) || int(binary.BigEndian.Uint16(buf[8:])) != f.derpPort {
			return
		}
		upstream, err := net.DialTimeout("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(f.derpPort)), time.Second)
		if err != nil {
			return
		}
		defer upstream.Close()
		if _, err := c.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}); err != nil {
			return
		}
		c.SetDeadline(time.Time{})
		done := make(chan struct{})
		f.connects.Add(1)
		go func() {
			defer close(done)
			io.Copy(upstream, c)
			upstream.Close()
		}()
		io.Copy(c, upstream)
		c.Close()
		<-done
	}
}

func (f *magicsockSOCKSFixture) handleUDP() {
	var buf [65536]byte
	for {
		n, client, err := f.udp.ReadFromUDPAddrPort(buf[:])
		if err != nil {
			return
		}
		if n < 10 || !bytes.Equal(buf[:4], []byte{0, 0, 0, 1}) {
			continue
		}
		packet := buf[:n]
		if id, err := stun.ParseBindingRequest(packet[10:]); err == nil {
			f.stuns.Add(1)
			mapped := netip.AddrPortFrom(netip.MustParseAddr("192.0.2.10"), uint16(f.mapped.Load()))
			packet = append(packet[:10], stun.Response(id, mapped)...)
		}
		f.udp.WriteToUDPAddrPort(packet, client)
	}
}

func eventuallySOCKS(t *testing.T, message string, fn func() bool) {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if fn() {
			return
		}
	}
	t.Fatal(message)
}

func TestUpstreamSOCKSMagicsockUDP(t *testing.T) {
	if !hasUDPTransport {
		t.Skip("UDP transport unavailable")
	}
	t.Cleanup(func() {
		if err := netns.ConfigureUpstreamSOCKS5FromEnv(); err != nil {
			t.Error(err)
		}
	})
	bus := eventbustest.NewBus(t)
	mon := netmon.NewStatic()
	dm, closeDERP := runDERPAndStun(t, t.Logf, new(net.ListenConfig), netip.MustParseAddr("127.0.0.1"))
	defer closeDERP()
	region := dm.Regions[1]
	f := newMagicsockSOCKSFixture(t, region.Nodes[0].DERPPort)
	t.Setenv("TS_UPSTREAM_SOCKS5", f.listener.Addr().String())
	t.Setenv("TS_UPSTREAM_SOCKS5_AUTH_FILE", "")
	if err := netns.ConfigureUpstreamSOCKS5FromEnv(); err != nil {
		t.Fatal(err)
	}
	occupied, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	preferredPort := uint16(occupied.LocalAddr().(*net.UDPAddr).Port)
	var rebindOnPublish atomic.Pointer[Conn]
	var native atomic.Int32
	updates := make(chan []tailcfg.Endpoint, 64)
	derpRecv := make(chan string, 8)
	c, err := NewConn(Options{
		NetMon: mon, EventBus: bus, Logf: t.Logf, HealthTracker: health.NewTracker(bus), UDPSockets: 4,
		Port:    preferredPort,
		Metrics: new(usermetric.Registry),
		EndpointsFunc: func(eps []tailcfg.Endpoint) {
			if len(eps) != 0 && eps[0].Addr.Port() == 37003 {
				if c := rebindOnPublish.Swap(nil); c != nil {
					f.mapped.Store(37004)
					c.Rebind() // Re-enter from the endpoint callback.
				}
			}
			updates <- eps
		},
		OnDERPRecv: func(_ tailcfg.DERPRegionID, _ key.NodePublic, b []byte) bool {
			derpRecv <- string(b)
			return true
		},
		TestOnlyPacketListener: socksNativeListener{&native},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fns, _, err := c.Bind().Open(0)
	if err != nil {
		t.Fatal(err)
	}
	var readers sync.WaitGroup
	defer func() {
		c.Close()
		c.Bind().Close()
		readers.Wait()
	}()
	startReceive := func(fn wgconn.ReceiveFunc) {
		readers.Go(func() {
			slab := make([]byte, batching.ReadSlabMultiple)
			packets := make([]wgconn.ReceivedPacket, batching.MinimumReadBatchSize)
			for {
				if _, err := fn(slab, packets); err != nil {
					return
				}
			}
		})
	}
	startReceive(fns[len(fns)-1])
	c.SetDERPMap(dm)
	priv := key.NewNode()
	if err := c.SetPrivateKey(priv); err != nil {
		t.Fatal(err)
	}
	eventuallySOCKS(t, "initial UDP association wasn't attempted", func() bool { return f.attempts.Load() > 0 })
	if c.socksUDPReady() || c.LocalPort() != 0 || c.portMapper != nil || c.closeDisco4 != nil || c.closeDisco6 != nil {
		t.Fatal("UDP failure did not leave the proxy-only sockets disabled")
	}
	v4 := netip.MustParseAddrPort("198.51.100.100:1234")
	v6 := netip.MustParseAddrPort("[2001:db8::1]:1234")
	if _, err := c.sendUDPNetcheck([]byte("no native fallback"), v4); !errors.Is(err, errNoUDP) {
		t.Fatalf("unavailable STUN send: %v", err)
	}
	if _, err := c.sendUDPNetcheck([]byte("IPv6"), v6); !errors.Is(err, socks5client.ErrAddressFamily) {
		t.Fatalf("IPv6 STUN send: %v", err)
	}

	peer := derphttp.NewRegionClient(key.NewNode(), t.Logf, mon, func() *tailcfg.DERPRegion { return region })
	defer peer.Close()
	c.WaitReady(t)
	sendDERP := func(payload string) {
		t.Helper()
		if err := peer.Send(priv.Public(), []byte(payload)); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-derpRecv:
			if got != payload {
				t.Fatalf("DERP payload %q, want %q", got, payload)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("DERP packet did not arrive while proxy UDP was unavailable")
		}
	}
	sendDERP("initial UDP unavailable")
	if f.connects.Load() < 3 {
		t.Fatal("expected both DERP clients and netcheck HTTPS to use SOCKS CONNECT")
	}

	f.allowUDP.Store(true)
	eventuallySOCKS(t, "UDP association did not recover", c.socksUDPReady)
	if got := c.LocalPort(); got == 0 || got == preferredPort {
		t.Fatalf("expected a temporary port with %d occupied, got %d", preferredPort, got)
	}
	// Port fallback establishes two control connections. Close both to
	// terminate the live association regardless of handler scheduling.
	controls := []net.Conn{<-f.controls, <-f.controls}
	for _, control := range controls {
		defer control.Close()
	}
	assoc := c.pconn4.connAt(0).(*socks5client.UDPConn)
	assoc.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	// A deadline can race with STUN, so read until the deadline is observed.
	for {
		if _, _, err := assoc.ReadFromUDPAddrPort(make([]byte, 256)); err != nil {
			if !errors.Is(err, net.ErrClosed) && !errors.Is(err, socks5client.ErrAssociationClosed) && c.socksUDPReady() {
				break
			}
			t.Fatalf("ordinary deadline invalidated association: %v", err)
		}
	}
	assoc.SetReadDeadline(time.Now().Add(time.Second))
	for _, geneve := range []bool{false, true} {
		dst := epAddr{ap: v4}
		payload := []byte("wireguard payload")
		buf := append(make([]byte, packet.GeneveFixedHeaderLength), payload...)
		if geneve {
			dst.vni.Set(17)
		}
		if sent, err := c.sendUDPBatch(0, dst, [][]byte{buf}, packet.GeneveFixedHeaderLength); err != nil || !sent {
			t.Fatalf("sendUDPBatch(geneve=%v) = %v, %v", geneve, sent, err)
		}
		want := payload
		if geneve {
			want = buf // sendUDPBatch writes the Geneve header into its headroom.
			if bytes.Equal(want[:packet.GeneveFixedHeaderLength], make([]byte, packet.GeneveFixedHeaderLength)) {
				t.Fatal("Geneve header was not encoded")
			}
		}
		for {
			slab := make([]byte, 256)
			pkts := make([]batching.ReceivedPacket, 1)
			n, err := c.pconn4.ReadBatch(0, slab, pkts)
			if err != nil || n != 1 {
				t.Fatalf("ReadBatch = %d, %v", n, err)
			}
			if pkts[0].Source == v4 {
				if !bytes.Equal(slab[:pkts[0].Size], want) {
					t.Fatalf("UDP payload = %x, want %x", slab[:pkts[0].Size], want)
				}
				break
			}
		}
	}
	peerKey := key.NewNode().Public()
	peerEP := &endpoint{c: c, publicKey: peerKey, isWireguardOnly: true, endpointState: map[netip.AddrPort]*endpointState{
		v4: {}, netip.MustParseAddrPort("198.51.100.101:1234"): {}, v6: {},
	}}
	peerEP.endpointState[v6].addPongReplyLocked(pongReply{latency: time.Millisecond, pongAt: mono.Now()})
	for range 10 {
		peerEP.clearBestAddrLocked()
		addr, _, probe := peerEP.addrForSendLocked(mono.Now(), false)
		if !addr.ap.Addr().Is4() || probe {
			t.Fatalf("WireGuard-only proxy path selected %v, native ICMP=%v", addr, probe)
		}
	}
	peerEP.sendWireGuardOnlyPingsLocked(mono.Now())
	if !peerEP.lastFullPing.IsZero() {
		t.Fatal("WireGuard-only peer started a native ICMP probe")
	}
	// Read an unknown-source WG packet using the same receiver as WireGuard.
	// Keep its endpoint past the association's lifetime before authenticating.
	c.mu.Lock()
	c.peerMap.byNodeKey[peerKey] = newPeerInfo(peerEP)
	c.mu.Unlock()
	if _, err := c.sendUDPNetcheck([]byte("delayed WireGuard packet"), v4); err != nil {
		t.Fatal(err)
	}
	var queued [batching.MinimumReadBatchSize]wgconn.ReceivedPacket
	if n, err := fns[0](make([]byte, batching.ReadSlabMultiple), queued[:]); n != 1 || err != nil {
		t.Fatalf("WireGuard receive = %d, %v", n, err)
	}
	lazy, ok := queued[0].Endpoint.(*lazyEndpoint)
	if !ok || lazy.assoc != assoc {
		t.Fatalf("received endpoint missing association identity: %T", queued[0].Endpoint)
	}
	assoc.SetReadDeadline(time.Time{})
	startReceive(fns[0])
	c.SetStaticEndpoints(views.SliceOf([]netip.AddrPort{v4}))
	waitEndpoint := func(port uint16) {
		t.Helper()
		eventuallySOCKS(t, "missing SOCKS-only STUN endpoint update", func() bool {
			select {
			case eps := <-updates:
				if port == 0 {
					return len(eps) == 0
				}
				return len(eps) == 1 && eps[0].Addr == netip.AddrPortFrom(netip.MustParseAddr("192.0.2.10"), port) && eps[0].Type == tailcfg.EndpointSTUN
			default:
				return false
			}
		})
	}
	waitEndpoint(37001)
	f.allowUDP.Store(false)
	for _, control := range controls {
		control.Close()
	}
	select {
	case <-assoc.Done():
	case <-time.After(time.Second):
		t.Fatal("EOF did not terminate the UDP association")
	}
	waitEndpoint(0)
	if c.socksUDPReady() {
		t.Fatal("dead association is still active")
	}
	sendDERP("control EOF")
	f.mapped.Store(37002)
	f.allowUDP.Store(true)
	waitEndpoint(37002)
	newAssoc := c.pconn4.connAt(0).(*socks5client.UDPConn)
	if newAssoc == assoc || f.stuns.Load() < 2 {
		t.Fatal("recovery did not use a new association and reprobe STUN")
	}
	lazy.InitiationMessagePublicKey(peerKey.Raw32())
	lazy.FromPeer(peerKey.Raw32())
	c.mu.Lock()
	_, staleMapping := c.peerMap.endpointForEpAddr(epAddr{ap: v4})
	c.mu.Unlock()
	if staleMapping || !peerEP.lastRecvUDPAny.Load().IsZero() {
		t.Fatal("late authentication of a packet from the old association restored peer state")
	}
	if err := c.SendTo(0, [][]byte{make([]byte, packet.GeneveFixedHeaderLength+1)}, lazy, packet.GeneveFixedHeaderLength); !errors.Is(err, errNoUDP) {
		t.Fatalf("cookie reply using stale association = %v", err)
	}
	// Verify ordering when invalidation occurs inside an in-flight callback.
	rebindOnPublish.Store(c)
	f.mapped.Store(37003)
	c.ReSTUN("test-reentrant-publication")
	waitEndpoint(37003)
	for _, want := range []uint16{0, 37004} {
		select {
		case eps := <-updates:
			var got uint16
			if len(eps) != 0 {
				got = eps[0].Addr.Port()
			}
			if got != want {
				t.Fatalf("publication after reentrant rebind = %v, want port %d", eps, want)
			}
		case <-time.After(8 * time.Second):
			t.Fatalf("publication after reentrant rebind timed out, want port %d", want)
		}
	}
	c.Rebind()
	eventuallySOCKS(t, "network rebind did not replace the association", func() bool {
		return c.socksUDPReady() && c.pconn4.connAt(0) != newAssoc
	})
	if native.Load() != 0 {
		t.Fatalf("opened %d native UDP sockets", native.Load())
	}
	var concurrent sync.WaitGroup
	concurrent.Go(func() { c.Rebind() })
	concurrent.Go(func() { c.Close() })
	concurrent.Wait()
	if c.socksUDPReady() {
		t.Fatal("daemon close left an active association")
	}
}

type socksNativeListener struct{ calls *atomic.Int32 }

func (l socksNativeListener) ListenPacket(ctx context.Context, network, addr string) (net.PacketConn, error) {
	l.calls.Add(1)
	return (&net.ListenConfig{}).ListenPacket(ctx, network, addr)
}
