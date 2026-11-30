// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build !ts_omit_outboundproxy

package magicsock

import (
	"context"
	"errors"
	"net"

	"tailscale.com/net/netmon"
	"tailscale.com/net/netns"
	"tailscale.com/net/socks5client"
	"tailscale.com/types/nettype"
)

var errSOCKSAddressFamily = socks5client.ErrAddressFamily

func socksDatagramTruncated(err error) bool {
	return errors.Is(err, socks5client.ErrDatagramTruncated)
}

func asSOCKSAssociation(socket nettype.PacketConn) socksAssociation {
	if assoc, ok := socket.(*socks5client.UDPConn); ok && assoc != nil {
		return assoc
	}
	return nil
}

func (c *Conn) initUpstreamSOCKS(netMon *netmon.Monitor) error {
	if !netns.UpstreamSOCKS5Enabled() {
		return nil
	}
	client, err := netns.NewUpstreamSOCKS5Client(c.logf, netMon, func(uc *net.UDPConn) {
		trySetUDPSocketOptions(uc, c.logf)
	})
	if err != nil {
		return err
	}
	c.upstreamSOCKS = func(ctx context.Context, network string, port uint16) (socksAssociation, error) {
		assoc, err := client.UDPAssociate(ctx, network, port)
		if err != nil {
			return nil, err
		}
		return assoc, nil
	}
	return nil
}
