// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

// Package socks5client provides a SOCKS5 client with caller-supplied proxy dials.
package socks5client

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

const (
	version                 = 5
	methodNone              = 0
	methodPassword          = 2
	cmdConnect              = 1
	cmdUDPAssociate         = 3
	atypIPv4                = 1
	atypDomain              = 3
	atypIPv6                = 4
	defaultHandshakeTimeout = 10 * time.Second
)

// Auth holds RFC 1929 credentials. Both fields must contain 1 to 255 bytes.
type Auth struct{ Username, Password string }

// Format keeps credentials out of fmt output, including Go-syntax formatting.
func (Auth) Format(f fmt.State, verb rune) { io.WriteString(f, "socks5client.Auth{<redacted>}") }

// Config describes the numeric proxy and how to dial it. The dial callbacks must
// honor their context during establishment only. DialUDP must return a UDP socket
// connected to the given relay, using the requested local port (zero means any).
type Config struct {
	ProxyAddr        netip.AddrPort
	Auth             *Auth
	HandshakeTimeout time.Duration // Zero uses the default.
	DialTCP          func(context.Context, string, string) (net.Conn, error)
	DialUDP          func(context.Context, netip.AddrPort, uint16) (*net.UDPConn, error)
}

// Format renders the proxy settings without credentials.
func (c Config) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, "socks5client.Config{ProxyAddr:%s AuthConfigured:%t HandshakeTimeout:%s}", c.ProxyAddr, c.Auth != nil, c.HandshakeTimeout)
}

// Client establishes independent connections and can be used concurrently.
type Client struct{ cfg Config }

// Format renders the client's proxy settings without credentials.
func (c Client) Format(f fmt.State, verb rune) {
	fmt.Fprintf(f, "socks5client.Client{%v}", c.cfg)
}

// ErrAddressFamily means the address does not match the requested inner network.
var ErrAddressFamily = errors.New("socks5: address does not match network family")

// New validates and copies the proxy configuration.
func New(cfg Config) (*Client, error) {
	cfg.ProxyAddr = netip.AddrPortFrom(cfg.ProxyAddr.Addr().Unmap(), cfg.ProxyAddr.Port())
	if !validEndpoint(cfg.ProxyAddr) {
		return nil, errors.New("socks5: proxy must be a numeric unicast endpoint with a nonzero port")
	}
	if cfg.DialTCP == nil {
		return nil, errors.New("socks5: DialTCP callback is required")
	}
	if cfg.HandshakeTimeout < 0 {
		return nil, errors.New("socks5: negative handshake timeout")
	}
	if cfg.HandshakeTimeout == 0 {
		cfg.HandshakeTimeout = defaultHandshakeTimeout
	}
	if cfg.Auth != nil {
		auth := *cfg.Auth
		if len(auth.Username) == 0 || len(auth.Username) > 255 || len(auth.Password) == 0 || len(auth.Password) > 255 {
			return nil, errors.New("socks5: username and password must each contain 1 to 255 bytes")
		}
		cfg.Auth = &auth
	}
	return &Client{cfg: cfg}, nil
}

// DialContext sends a CONNECT request and returns a raw stream to the destination.
// Domains are resolved by the proxy when network is "tcp".
func (c *Client) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, net.UnknownNetworkError(network)
	}
	host, service, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(service, 10, 16)
	if err != nil || port == 0 {
		return nil, errors.New("socks5: destination requires a numeric nonzero port")
	}
	var dst []byte
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.Zone() != "" || !matchesFamily(network, ip) {
			return nil, ErrAddressFamily
		}
		dst = appendAddr(nil, netip.AddrPortFrom(ip, uint16(port)))
	} else {
		if network != "tcp" {
			return nil, ErrAddressFamily
		}
		if len(host) == 0 || len(host) > 255 || strings.ContainsAny(host, ":[]%/\\") || strings.IndexFunc(host, func(r rune) bool { return r <= ' ' || r == 127 }) >= 0 {
			return nil, errors.New("socks5: invalid destination domain")
		}
		dst = append([]byte{atypDomain, byte(len(host))}, host...)
		dst = binary.BigEndian.AppendUint16(dst, uint16(port))
	}
	return c.establish(ctx, cmdConnect, dst, nil)
}

// establish owns the control socket until the handshake succeeds. finish, if
// provided, runs within the same establishment budget as the TCP handshake.
func (c *Client) establish(parent context.Context, command byte, dst []byte, finish func(context.Context, net.Conn, netip.AddrPort) error) (_ net.Conn, err error) {
	ctx, cancel := context.WithTimeout(parent, c.cfg.HandshakeTimeout)
	defer cancel()
	// A socket deadline can fire before the context timer goroutine runs.
	deadline, _ := ctx.Deadline()
	defer func() {
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			} else if !time.Now().Before(deadline) {
				err = context.DeadlineExceeded
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	network := "tcp6"
	if c.cfg.ProxyAddr.Addr().Is4() {
		network = "tcp4"
	}
	conn, err := c.cfg.DialTCP(ctx, network, c.cfg.ProxyAddr.String())
	if err != nil {
		if conn != nil {
			conn.Close()
		}
		return nil, fmt.Errorf("socks5: dial proxy: %w", err)
	}
	if conn == nil {
		return nil, errors.New("socks5: DialTCP returned a nil connection")
	}
	defer func() {
		if err != nil {
			conn.Close()
		}
	}()
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("socks5: set handshake deadline: %w", err)
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		conn.Close()
		close(interrupted)
	})
	disarmed := false
	defer func() {
		if !disarmed && !stop() {
			<-interrupted
		}
	}()

	if err := c.negotiate(conn); err != nil {
		return nil, err
	}
	if command == cmdUDPAssociate {
		// The requested client UDP endpoint is unknown until the relay is
		// returned. Use the unspecified address in the control socket family.
		ip := netip.IPv6Unspecified()
		if c.cfg.ProxyAddr.Addr().Is4() {
			ip = netip.IPv4Unspecified()
		}
		dst = appendAddr(nil, netip.AddrPortFrom(ip, 0))
	}
	if err := writeFull(conn, append([]byte{version, command, 0}, dst...)); err != nil {
		return nil, fmt.Errorf("socks5: write request: %w", err)
	}
	bound, err := readReply(conn, command)
	if err != nil {
		return nil, err
	}
	if finish != nil {
		if err := finish(ctx, conn, bound); err != nil {
			return nil, err
		}
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return nil, fmt.Errorf("socks5: clear handshake deadline: %w", err)
	}
	// Disarm cancellation before handing the socket to its steady-state owner.
	disarmed = stop()
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if !time.Now().Before(deadline) {
		return nil, context.DeadlineExceeded
	}
	return conn, nil
}

func (c *Client) negotiate(conn net.Conn) error {
	method := byte(methodNone)
	if c.cfg.Auth != nil {
		method = methodPassword
	}
	if err := writeFull(conn, []byte{version, 1, method}); err != nil {
		return fmt.Errorf("socks5: write greeting: %w", err)
	}
	var resp [2]byte
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return fmt.Errorf("socks5: read greeting: %w", err)
	}
	if resp[0] != version || resp[1] != method {
		return errors.New("socks5: proxy did not select the required authentication method")
	}
	if c.cfg.Auth == nil {
		return nil
	}
	auth := c.cfg.Auth
	msg := make([]byte, 0, 3+len(auth.Username)+len(auth.Password))
	msg = append(msg, 1, byte(len(auth.Username)))
	msg = append(msg, auth.Username...)
	msg = append(msg, byte(len(auth.Password)))
	msg = append(msg, auth.Password...)
	if err := writeFull(conn, msg); err != nil {
		return errors.New("socks5: write password authentication failed")
	}
	if _, err := io.ReadFull(conn, resp[:]); err != nil {
		return errors.New("socks5: read password authentication response failed")
	}
	if resp[0] != 1 || resp[1] != 0 {
		return errors.New("socks5: password authentication rejected or malformed")
	}
	return nil
}

func readReply(conn net.Conn, command byte) (netip.AddrPort, error) {
	var frame [255 + 2]byte
	if _, err := io.ReadFull(conn, frame[:4]); err != nil {
		return netip.AddrPort{}, fmt.Errorf("socks5: read reply header: %w", err)
	}
	if frame[0] != version || frame[2] != 0 {
		return netip.AddrPort{}, errors.New("socks5: invalid reply header")
	}
	if frame[1] != 0 {
		return netip.AddrPort{}, fmt.Errorf("socks5: request rejected (reply code 0x%02x)", frame[1])
	}
	atyp := frame[3]
	n := addrLen(atyp)
	if atyp == atypDomain {
		if _, err := io.ReadFull(conn, frame[:1]); err != nil {
			return netip.AddrPort{}, fmt.Errorf("socks5: read bound domain length: %w", err)
		}
		n = int(frame[0])
	}
	if n == 0 {
		return netip.AddrPort{}, errors.New("socks5: invalid reply address type or length")
	}
	if _, err := io.ReadFull(conn, frame[:n+2]); err != nil {
		return netip.AddrPort{}, fmt.Errorf("socks5: read bound address and port: %w", err)
	}
	if atyp == atypDomain {
		if command == cmdUDPAssociate {
			return netip.AddrPort{}, errors.New("socks5: domain UDP relay is unsupported")
		}
		return netip.AddrPort{}, nil
	}
	return numericAddr(frame[:n+2], n), nil
}

func addrLen(atyp byte) int {
	switch atyp {
	case atypIPv4:
		return 4
	case atypIPv6:
		return 16
	}
	return 0
}

// numericAddr decodes an already length-checked numeric address and port.
func numericAddr(b []byte, n int) netip.AddrPort {
	ip, _ := netip.AddrFromSlice(b[:n])
	return netip.AddrPortFrom(ip.Unmap(), binary.BigEndian.Uint16(b[n:]))
}

func appendAddr(b []byte, addr netip.AddrPort) []byte {
	ip := addr.Addr()
	if ip.Is4() {
		a := ip.As4()
		b = append(b, atypIPv4)
		b = append(b, a[:]...)
	} else {
		a := ip.As16()
		b = append(b, atypIPv6)
		b = append(b, a[:]...)
	}
	return binary.BigEndian.AppendUint16(b, addr.Port())
}

func matchesFamily(network string, ip netip.Addr) bool {
	switch network[len(network)-1] {
	case '4':
		return ip.Is4()
	case '6':
		return ip.Is6()
	}
	return true
}

func validEndpoint(addr netip.AddrPort) bool {
	ip := addr.Addr()
	return addr.Port() != 0 && (ip.IsGlobalUnicast() || ip.IsLoopback() || ip.IsLinkLocalUnicast()) &&
		(!ip.Is6() || !ip.IsLinkLocalUnicast() || ip.Zone() != "")
}

func writeFull(w io.Writer, b []byte) error {
	for len(b) > 0 {
		n, err := w.Write(b)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		b = b[n:]
	}
	return nil
}
