// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build !ts_omit_outboundproxy

package netns

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"unicode/utf8"

	"tailscale.com/net/netknob"
	"tailscale.com/net/netmon"
	"tailscale.com/net/socks5client"
	"tailscale.com/types/logger"
)

type upstreamSOCKS5Config struct {
	addr netip.AddrPort
	auth *socks5client.Auth
}

var upstreamSOCKS5 atomic.Pointer[upstreamSOCKS5Config]

// ConfigureUpstreamSOCKS5FromEnv atomically installs the explicit upstream
// proxy configuration. An empty endpoint disables the mode. On error the
// previous configuration is retained and the caller must abort startup.
func ConfigureUpstreamSOCKS5FromEnv() error {
	endpoint := os.Getenv("TS_UPSTREAM_SOCKS5")
	if endpoint == "" {
		upstreamSOCKS5.Store(nil)
		return nil
	}
	addr, err := netip.ParseAddrPort(endpoint)
	ip := addr.Addr().Unmap()
	if err != nil || addr.Port() == 0 || !(ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsLinkLocalUnicast()) {
		return errors.New("TS_UPSTREAM_SOCKS5 must be a numeric unicast IPv4 or IPv6 address and nonzero port")
	}
	if ip.Is6() && ip.IsLinkLocalUnicast() && ip.Zone() == "" {
		return errors.New("TS_UPSTREAM_SOCKS5 requires an IPv6 zone for a link-local proxy")
	}
	if runtime.GOOS == "js" {
		return errors.New("TS_UPSTREAM_SOCKS5 requires a platform with direct socket support")
	}
	cfg := &upstreamSOCKS5Config{addr: netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())}
	if path := os.Getenv("TS_UPSTREAM_SOCKS5_AUTH_FILE"); path != "" {
		cfg.auth, err = readUpstreamSOCKS5Auth(path)
		if err != nil {
			return err
		}
	}
	upstreamSOCKS5.Store(cfg)
	return nil
}

func readUpstreamSOCKS5Auth(path string) (*socks5client.Auth, error) {
	// Neither filesystem nor JSON errors should expose the path or file data.
	if !filepath.IsAbs(path) {
		return nil, errors.New("TS_UPSTREAM_SOCKS5_AUTH_FILE must be an absolute path")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open TS_UPSTREAM_SOCKS5_AUTH_FILE")
	}
	defer f.Close()
	const maxSize = 16 << 10
	data, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil || len(data) > maxSize {
		return nil, errors.New("cannot read TS_UPSTREAM_SOCKS5_AUTH_FILE or file exceeds 16 KiB")
	}
	invalid := errors.New("TS_UPSTREAM_SOCKS5_AUTH_FILE must contain one JSON object with unique username and password strings of 1 to 255 bytes each")
	d := json.NewDecoder(bytes.NewReader(data))
	if tok, err := d.Token(); !utf8.Valid(data) || err != nil || tok != json.Delim('{') {
		return nil, invalid
	}
	auth := new(socks5client.Auth)
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return nil, invalid
		}
		var dst *string
		switch key {
		case "username":
			dst = &auth.Username
		case "password":
			dst = &auth.Password
		default:
			return nil, invalid
		}
		if *dst != "" || d.Decode(dst) != nil || len(*dst) == 0 || len(*dst) > 255 {
			return nil, invalid
		}
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') || auth.Username == "" || auth.Password == "" {
		return nil, invalid
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, invalid
	}
	return auth, nil
}

// UpstreamSOCKS5Enabled reports whether an explicit upstream proxy is configured.
// It does not test reachability.
func UpstreamSOCKS5Enabled() bool { return upstreamSOCKS5.Load() != nil }

// NewUpstreamSOCKS5Client builds a client from the current configuration using
// namespace-aware sockets to the proxy and its UDP relay. If non-nil,
// configureUDP configures each UDP socket before the SOCKS wrapper uses it.
func NewUpstreamSOCKS5Client(logf logger.Logf, netMon *netmon.Monitor, configureUDP func(*net.UDPConn)) (*socks5client.Client, error) {
	cfg := upstreamSOCKS5.Load()
	if cfg == nil {
		return nil, errors.New("upstream SOCKS5 proxy is not configured")
	}
	if netMon == nil {
		return nil, errors.New("upstream SOCKS5 client requires a network monitor")
	}
	tcp := &net.Dialer{KeepAlive: netknob.PlatformTCPKeepAlive()}
	var udpControl func(*net.Dialer)
	if !disabled.Load() {
		ns := control(logf, netMon)
		setNamespaceControl(tcp, ns)
		udpControl = func(d *net.Dialer) { setNamespaceControl(d, ns) }
	}
	return socks5client.New(socks5client.Config{
		ProxyAddr: cfg.addr,
		Auth:      cfg.auth,
		DialTCP:   tcp.DialContext,
		DialUDP: func(ctx context.Context, relay netip.AddrPort, localPort uint16) (*net.UDPConn, error) {
			ip := relay.Addr().Unmap()
			network := "udp6"
			if ip.Is4() {
				network = "udp4"
			}
			d := net.Dialer{LocalAddr: &net.UDPAddr{Port: int(localPort)}}
			if udpControl != nil {
				udpControl(&d)
			}
			c, err := d.DialContext(ctx, network, netip.AddrPortFrom(ip, relay.Port()).String())
			if err != nil {
				return nil, err
			}
			uc := c.(*net.UDPConn)
			if configureUDP != nil {
				configureUDP(uc)
			}
			return uc, nil
		},
	})
}

func explicitUpstreamDialer(d *net.Dialer) Dialer {
	cfg := upstreamSOCKS5.Load()
	if cfg == nil {
		return nil
	}
	client, err := socks5client.New(socks5client.Config{
		ProxyAddr: cfg.addr,
		Auth:      cfg.auth,
		DialTCP:   d.DialContext,
	})
	return upstreamSOCKS5Dialer{client: client, underlay: d, err: err}
}

type upstreamSOCKS5Dialer struct {
	client   *socks5client.Client
	underlay *net.Dialer
	err      error
}

func (d upstreamSOCKS5Dialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d upstreamSOCKS5Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if d.err != nil {
		return nil, d.err
	}
	// Apply net.Dialer deadlines to the proxy negotiation as well as the
	// socket connection. The caller's ControlContext still runs on the
	// underlying socket with the proxy's actual address and family.
	if d.underlay.Timeout != 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d.underlay.Timeout)
		defer cancel()
	}
	if !d.underlay.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, d.underlay.Deadline)
		defer cancel()
	}
	return d.client.DialContext(ctx, network, address)
}
