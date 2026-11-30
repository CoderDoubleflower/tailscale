// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package magicsock

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"time"

	"tailscale.com/tailcfg"
	"tailscale.com/types/nettype"
)

// socksAssociation is a live proxy socket. The concrete pointer is also its
// identity, used to reject packets and probes from a replaced association.
type socksAssociation interface {
	nettype.PacketConn
	Done() <-chan struct{}
}

type openSOCKSAssociation func(context.Context, string, uint16) (socksAssociation, error)

// socksUDPState is guarded by Conn.mu. A generation changes on network or
// bind replacement. Within a generation, a single worker replaces expired
// associations. Each association has a distinct identity for endpoint probes.
type socksUDPState struct {
	gen          *socksUDPGeneration
	assoc        socksAssociation
	workers      int
	cancelReport context.CancelFunc
	suspended    bool
	withdraw     bool // lastEndpoints was cleared; notify from the endpoint updater
}

type socksUDPGeneration struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// unavailableSOCKSUDP keeps the receive function alive while UDP is down and
// prevents callers from treating the discarded writes as successful sends.
type unavailableSOCKSUDP struct{ *blockForeverConn }

func (unavailableSOCKSUDP) WriteToUDPAddrPort([]byte, netip.AddrPort) (int, error) {
	return 0, errNoUDP
}

func (c *Conn) rebindSOCKS() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	if c.socksUDP.suspended {
		return nil
	}
	if c.pconn6.groupAtomic.Load() == nil {
		c.initSOCKSIPv6Locked()
	}
	c.restartSOCKSUDPLocked()
	return nil
}

func (c *Conn) initSOCKSIPv6Locked() {
	c.pconn6.mu.Lock()
	defer c.pconn6.mu.Unlock()
	c.pconn6.setConnLocked(nil, 1, "", nil)
	metricUDPSocketsIPv6.Set(0)
}

func (c *Conn) suspendSOCKSUDP() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.socksUDP.suspended = true
		c.restartSOCKSUDPLocked()
	}
}

func (c *Conn) resumeSOCKSUDP() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed && c.socksUDP.suspended {
		c.socksUDP.suspended = false
		c.initSOCKSIPv6Locked()
		c.restartSOCKSUDPLocked()
	}
}

func (c *Conn) restartSOCKSUDPLocked() {
	if gen := c.socksUDP.gen; gen != nil {
		gen.cancel()
		c.socksUDP.gen = nil
	}
	c.invalidateSOCKSUDPLocked()
	if !hasUDPTransport || debugAlwaysDERP() || c.onlyTCP443.Load() || c.networkDown() || c.socksUDP.suspended {
		return
	}
	ctx, cancel := context.WithCancel(c.connCtx)
	gen := &socksUDPGeneration{ctx, cancel}
	c.socksUDP.gen = gen
	c.socksUDP.workers++
	go c.runSOCKSUDP(gen)
}

func (c *Conn) setSOCKSUDPSocketLocked(assoc socksAssociation) {
	c.socksUDP.assoc = assoc
	ruc := &c.pconn4
	ruc.mu.Lock()
	defer ruc.mu.Unlock()
	ruc.closeLocked()
	if assoc == nil {
		g := socketGroup{conns: []nettype.PacketConn{unavailableSOCKSUDP{newBlockForeverConn()}}}
		ruc.group = g
		ruc.groupAtomic.Store(&g)
		metricUDPSocketsIPv4.Set(0)
	} else {
		ruc.setConnLocked([]nettype.PacketConn{assoc}, 1, "udp4", nil)
		metricUDPSocketsIPv4.Set(1)
	}
	c.health.SetUDP4Unbound(assoc == nil && !debugAlwaysDERP() && !c.onlyTCP443.Load())
}

func (c *Conn) invalidateSOCKSUDPLocked() {
	hadAssociation := c.socksUDP.assoc != nil
	if c.socksUDP.cancelReport != nil {
		c.socksUDP.cancelReport()
	}
	if hadAssociation || c.pconn4.groupAtomic.Load() == nil || !c.socksUDP.suspended {
		c.setSOCKSUDPSocketLocked(nil)
	}
	if len(c.lastEndpoints) != 0 {
		c.socksUDP.withdraw = true
	}
	c.lastEndpoints = nil
	c.lastEndpointsTime = time.Time{}
	c.lastNetCheckReport.Store(nil)
	c.noV4.Store(true)
	c.noV6.Store(true)
	c.noV4Send.Store(true)
	if hadAssociation {
		for _, pi := range c.peerMap.byNodeKey {
			pi.ep.mu.Lock()
			pi.ep.resetLocked()
			for _, es := range pi.ep.endpointState {
				es.clear()
			}
			pi.ep.mu.Unlock()
			clear(pi.epAddrs)
		}
		clear(c.peerMap.byEpAddr)
		clear(c.peerMap.relayEpAddrByNodeKey)
		go c.ReSTUN("socks5-udp-lost")
	}
}

func (c *Conn) runSOCKSUDP(gen *socksUDPGeneration) {
	defer func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.socksUDP.workers--
		c.muCond.Broadcast()
	}()
	const minRetry = 250 * time.Millisecond
	const maxRetry = 15 * time.Second
	delay := minRetry
	for gen.ctx.Err() == nil {
		ctx, cancel := context.WithTimeout(gen.ctx, 5*time.Second)
		port := uint16(c.port.Load())
		group, _, err := c.listenGroup(ctx, "udp4", port)
		if port != 0 && ctx.Err() == nil && socksUDPPortInUse(err) {
			group, _, err = c.listenGroup(ctx, "udp4", 0)
		}
		cancel()
		if err == nil {
			assoc := asSOCKSAssociation(group[0])
			c.mu.Lock()
			if c.closed || c.socksUDP.gen != gen {
				c.mu.Unlock()
				assoc.Close()
				return
			}
			if socksAssociationAlive(assoc) {
				c.setSOCKSUDPSocketLocked(assoc)
				c.netChecker.MakeNextReportFull()
			}
			c.mu.Unlock()
			go c.ReSTUN("socks5-udp-associated")
			start := time.Now()
			select {
			case <-gen.ctx.Done():
				return
			case <-assoc.Done():
			}
			c.mu.Lock()
			if c.closed || c.socksUDP.gen != gen {
				c.mu.Unlock()
				return
			}
			if c.socksUDP.assoc == assoc {
				c.invalidateSOCKSUDPLocked()
			}
			c.mu.Unlock()
			if time.Since(start) >= maxRetry {
				delay = minRetry
			}
		} else if gen.ctx.Err() == nil {
			c.logf("magicsock: SOCKS5 UDP association unavailable; retrying in %v: %v", delay, err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-gen.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, maxRetry)
	}
}

func socksUDPPortInUse(err error) bool {
	var op *net.OpError
	if !errors.As(err, &op) || (op.Net != "udp4" && op.Net != "udp6") {
		return false
	}
	return isAddrInUse(err)
}

// c.mu must be held. The receive socket itself identifies the association,
// including replacements made by a single recovery worker after EOF.
func (c *Conn) socksAssociationCurrentLocked(assoc socksAssociation) bool {
	return !c.closed && c.socksUDP.assoc == assoc && socksAssociationAlive(assoc)
}

func socksAssociationAlive(assoc socksAssociation) bool {
	select {
	case <-assoc.Done():
		return false
	default:
		return true
	}
}

func (c *Conn) socksUDPReady() bool {
	group := c.pconn4.groupAtomic.Load()
	if group == nil {
		return false
	}
	assoc := asSOCKSAssociation(group.conns[0])
	return assoc != nil && socksAssociationAlive(assoc) && !c.onlyTCP443.Load()
}

// updateSOCKSEndpoints runs in the same serialized worker that invokes epFunc
// for native endpoints. A report can advertise only its live association's
// STUN results, without the local-address candidates or historical cache.
// Both addition and withdrawal callbacks are delivered by this updater. The
// commit under c.mu orders each addition relative to invalidation. If an
// invalidation follows a commit, its withdrawal must follow that notification
// even if invalidation happens before the callback returns (or inside it).
// An invalidation before commit makes the old report ineligible to publish.
func (c *Conn) updateSOCKSEndpoints() {
	c.mu.Lock()
	withdraw := c.takeSOCKSWithdrawalLocked()
	ctx, cancel := context.WithCancel(c.connCtx)
	c.socksUDP.cancelReport = cancel
	defer cancel()
	assoc := c.socksUDP.assoc
	c.mu.Unlock()
	if withdraw {
		c.notifySOCKSEndpoints(nil)
	}
	defer c.flushSOCKSWithdrawal()
	report, err := c.updateNetInfo(ctx, assoc)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		c.logf("magicsock: SOCKS5 netcheck: %v", err)
		return
	}
	var endpoints []tailcfg.Endpoint
	if assoc != nil && !c.onlyTCP443.Load() {
		v4, _ := report.GetGlobalAddrs()
		for _, ap := range v4 {
			if ap.Addr().Is4() && ap.Port() != 0 {
				endpoints = append(endpoints, tailcfg.Endpoint{Addr: ap, Type: tailcfg.EndpointSTUN})
			}
		}
	}
	c.mu.Lock()
	current := assoc == nil && c.socksUDP.assoc == nil || assoc != nil && c.socksAssociationCurrentLocked(assoc)
	changed := ctx.Err() == nil && !c.closed && current && c.setEndpointsLocked(endpoints, len(endpoints) != 0)
	c.mu.Unlock()
	if changed {
		c.notifySOCKSEndpoints(endpoints)
	}
}

func (c *Conn) takeSOCKSWithdrawalLocked() bool {
	withdraw := c.socksUDP.withdraw
	c.socksUDP.withdraw = false
	return withdraw
}

func (c *Conn) flushSOCKSWithdrawal() {
	c.mu.Lock()
	withdraw := c.takeSOCKSWithdrawalLocked()
	c.mu.Unlock()
	if withdraw {
		c.notifySOCKSEndpoints(nil)
	}
}

func (c *Conn) notifySOCKSEndpoints(endpoints []tailcfg.Endpoint) {
	c.epFunc(endpoints)
	c.logEndpointChange(endpoints)
}
