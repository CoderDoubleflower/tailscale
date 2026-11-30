// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build ts_omit_outboundproxy

package magicsock

import (
	"errors"

	"tailscale.com/net/netmon"
	"tailscale.com/types/nettype"
)

var errSOCKSAddressFamily = errors.ErrUnsupported

func socksDatagramTruncated(error) bool                      { return false }
func asSOCKSAssociation(nettype.PacketConn) socksAssociation { return nil }
func (*Conn) initUpstreamSOCKS(*netmon.Monitor) error        { return nil }
