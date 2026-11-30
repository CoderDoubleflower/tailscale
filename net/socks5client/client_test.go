// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package socks5client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"
)

const fixtureTimeout = 5 * time.Second

var connectReply = []byte{5, 0, 0, 1, 127, 0, 0, 1, 1, 2}

func proxyFixture(t *testing.T, network string, serve func(net.Conn) error) Config {
	t.Helper()
	host := "127.0.0.1:0"
	if network == "tcp6" {
		host = "[::1]:0"
	}
	l, err := net.Listen(network, host)
	if err != nil {
		if network == "tcp6" {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		t.Fatal(err)
	}
	addr := l.Addr().(*net.TCPAddr).AddrPort()
	addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
	result := make(chan error, 1)
	go func() {
		conn, err := l.Accept()
		if err == nil {
			defer conn.Close()
			err = conn.SetDeadline(time.Now().Add(fixtureTimeout))
			if err == nil {
				err = serve(conn)
			}
		}
		result <- err
	}()
	t.Cleanup(func() {
		l.Close()
		select {
		case err := <-result:
			if err != nil && !errors.Is(err, net.ErrClosed) {
				t.Errorf("proxy fixture: %v", err)
			}
		case <-time.After(fixtureTimeout):
			t.Error("proxy fixture did not exit")
		}
	})
	return Config{
		ProxyAddr: addr,
		DialTCP: func(ctx context.Context, gotNetwork, address string) (net.Conn, error) {
			if gotNetwork != network || address != addr.String() {
				t.Errorf("DialTCP(%q, %q), want (%q, %q)", gotNetwork, address, network, addr)
			}
			return new(net.Dialer).DialContext(ctx, network, addr.String())
		},
	}
}

func newTestClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func expectBytes(r io.Reader, want []byte) error {
	got := make([]byte, len(want))
	if _, err := io.ReadFull(r, got); err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return errors.New("unexpected frame contents")
	}
	return nil
}

func expectEOF(r io.Reader) error {
	var b [1]byte
	if n, err := r.Read(b[:]); n != 0 || err != io.EOF {
		return fmt.Errorf("expected socket EOF, got %d bytes and %v", n, err)
	}
	return nil
}

func serveNoAuth(conn net.Conn, request []byte) error {
	if err := expectBytes(conn, []byte{5, 1, 0}); err != nil {
		return err
	}
	if _, err := conn.Write([]byte{5, 0}); err != nil {
		return err
	}
	return expectBytes(conn, request)
}

func TestConnect(t *testing.T) {
	for _, tc := range []struct {
		name, outer, inner, dst string
		wire                    []byte
	}{
		{"domain", "tcp4", "tcp", "www.example.test:258", append([]byte{3, 16}, "www.example.test"...)},
		{"IPv4", "tcp4", "tcp4", "192.0.2.1:258", []byte{1, 192, 0, 2, 1}},
		{"IPv6 over IPv4 proxy", "tcp4", "tcp6", "[2001:db8::1]:258", []byte{4, 0x20, 1, 0xd, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1}},
		{"IPv4 over IPv6 proxy", "tcp6", "tcp4", "192.0.2.1:258", []byte{1, 192, 0, 2, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := proxyFixture(t, tc.outer, func(conn net.Conn) error {
				request := append(append([]byte{5, 1, 0}, tc.wire...), 1, 2)
				if err := serveNoAuth(conn, request); err != nil {
					return err
				}
				for _, b := range connectReply[:4] {
					if _, err := conn.Write([]byte{b}); err != nil {
						return err
					}
				}
				// Send the last reply bytes and the first application bytes in one write.
				_, err := conn.Write(append(append([]byte{}, connectReply[4:]...), "raw"...))
				return err
			})
			c := newTestClient(t, cfg)
			stream, err := c.DialContext(t.Context(), tc.inner, tc.dst)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			if err := expectBytes(stream, []byte("raw")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestAuth(t *testing.T) {
	for _, tc := range []struct {
		name                string
		greeting, authReply []byte
		ok                  bool
	}{
		{"success", []byte{5, 2}, []byte{1, 0}, true},
		{"no downgrade", []byte{5, 0}, nil, false},
		{"reject", []byte{5, 2}, []byte{1, 1}, false},
		{"wrong auth version", []byte{5, 2}, []byte{5, 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			username, password := "fixture-user-marker", "fixture-password-marker"
			cfg := proxyFixture(t, "tcp4", func(conn net.Conn) error {
				if err := expectBytes(conn, []byte{5, 1, 2}); err != nil {
					return err
				}
				if _, err := conn.Write(tc.greeting); err != nil {
					return err
				}
				if tc.authReply != nil {
					wire := append([]byte{1, byte(len(username))}, username...)
					wire = append(append(wire, byte(len(password))), password...)
					if err := expectBytes(conn, wire); err != nil {
						return err
					}
					if _, err := conn.Write(tc.authReply); err != nil {
						return err
					}
				}
				if tc.ok {
					if err := expectBytes(conn, []byte{5, 1, 0, 1, 192, 0, 2, 1, 0, 80}); err != nil {
						return err
					}
					if _, err := conn.Write(connectReply); err != nil {
						return err
					}
				}
				return expectEOF(conn)
			})
			cfg.Auth = &Auth{username, password}
			c := newTestClient(t, cfg)
			for _, v := range []any{cfg, &cfg, cfg.Auth, *cfg.Auth, Auth{username, password}, c, *c, struct{ Client *Client }{c}} {
				for _, format := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
					if s := fmt.Sprintf(format, v); strings.Contains(s, username) || strings.Contains(s, password) {
						t.Fatalf("format %s leaks %T credentials", format, v)
					}
				}
			}
			// Mutating the original credentials must not affect the client.
			*cfg.Auth = Auth{}
			conn, err := c.DialContext(t.Context(), "tcp4", "192.0.2.1:80")
			if conn != nil {
				conn.Close()
			}
			if err != nil && (strings.Contains(err.Error(), username) || strings.Contains(err.Error(), password)) {
				t.Fatal("error leaks credentials")
			}
			if (err == nil) != tc.ok {
				t.Fatalf("unexpected handshake result: success=%t, want %t", err == nil, tc.ok)
			}
		})
	}
}

func TestConnectBadFrames(t *testing.T) {
	for _, tc := range []struct {
		name            string
		greeting, reply []byte
	}{
		{"wrong version", []byte{4, 0}, nil},
		{"unexpected method", []byte{5, 2}, nil},
		{"bad reply version", []byte{5, 0}, []byte{4, 0, 0, 1}},
		{"nonzero RSV", []byte{5, 0}, []byte{5, 0, 1, 1}},
		{"rejected", []byte{5, 0}, []byte{5, 5, 0, 1}},
		{"unknown address type", []byte{5, 0}, []byte{5, 0, 0, 9}},
		{"empty domain", []byte{5, 0}, []byte{5, 0, 0, 3, 0}},
		{"truncated port", []byte{5, 0}, []byte{5, 0, 0, 1, 127, 0, 0, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := proxyFixture(t, "tcp4", func(conn net.Conn) error {
				if err := expectBytes(conn, []byte{5, 1, 0}); err != nil {
					return err
				}
				if _, err := conn.Write(tc.greeting); err != nil {
					return err
				}
				if tc.reply != nil {
					if err := expectBytes(conn, []byte{5, 1, 0, 1, 192, 0, 2, 1, 0, 80}); err != nil {
						return err
					}
					if _, err := conn.Write(tc.reply); err != nil {
						return err
					}
					if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
						return err
					}
				}
				return expectEOF(conn)
			})
			conn, err := newTestClient(t, cfg).DialContext(t.Context(), "tcp", "192.0.2.1:80")
			if conn != nil {
				conn.Close()
			}
			if err == nil {
				t.Fatal("malformed response accepted")
			}
		})
	}
}

func TestHandshakeLifetime(t *testing.T) {
	for _, mode := range []string{"cancel", "handshake timeout", "context timeout", "established"} {
		t.Run(mode, func(t *testing.T) {
			seen := make(chan struct{})
			release := make(chan struct{})
			cfg := proxyFixture(t, "tcp4", func(conn net.Conn) error {
				if mode == "established" {
					if err := serveNoAuth(conn, []byte{5, 1, 0, 1, 192, 0, 2, 1, 0, 80}); err != nil {
						return err
					}
					if _, err := conn.Write(connectReply); err != nil {
						return err
					}
					<-release
					_, err := conn.Write([]byte("after deadline"))
					return err
				}
				if err := expectBytes(conn, []byte{5, 1, 0}); err != nil {
					return err
				}
				close(seen)
				return expectEOF(conn)
			})
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			wantErr := error(context.DeadlineExceeded)
			switch mode {
			case "established", "handshake timeout":
				cfg.HandshakeTimeout = 250 * time.Millisecond
			case "context timeout":
				var cancelTimeout context.CancelFunc
				ctx, cancelTimeout = context.WithTimeout(ctx, 250*time.Millisecond)
				defer cancelTimeout()
			case "cancel":
				wantErr = context.Canceled
				go func() {
					select {
					case <-seen:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			conn, err := newTestClient(t, cfg).DialContext(ctx, "tcp", "192.0.2.1:80")
			if conn != nil {
				defer conn.Close()
			}
			if mode != "established" {
				if !errors.Is(err, wantErr) || conn != nil {
					t.Fatalf("dial returned connection=%t, error=%v, want %v", conn != nil, err, wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cancel()
			time.Sleep(cfg.HandshakeTimeout)
			close(release)
			if err := expectBytes(conn, []byte("after deadline")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestConfigAndFamilies(t *testing.T) {
	valid := Config{ProxyAddr: netip.MustParseAddrPort("127.0.0.1:1080"), DialTCP: func(context.Context, string, string) (net.Conn, error) {
		t.Error("unexpected proxy dial")
		return nil, errors.New("unexpected proxy dial")
	}}
	for _, change := range []func(*Config){
		func(c *Config) { c.ProxyAddr = netip.AddrPort{} },
		func(c *Config) { c.ProxyAddr = netip.MustParseAddrPort("127.0.0.1:0") },
		func(c *Config) { c.DialTCP = nil },
		func(c *Config) { c.HandshakeTimeout = -1 },
		func(c *Config) { c.Auth = &Auth{} },
		func(c *Config) { c.Auth = &Auth{strings.Repeat("x", 256), "x"} },
	} {
		bad := valid
		change(&bad)
		if _, err := New(bad); err == nil {
			t.Error("invalid config was accepted")
		}
	}
	c := newTestClient(t, valid)
	for _, tc := range [][2]string{{"tcp4", "name.test:443"}, {"tcp6", "192.0.2.1:80"}, {"tcp4", "[2001:db8::1]:443"}} {
		if _, err := c.DialContext(t.Context(), tc[0], tc[1]); !errors.Is(err, ErrAddressFamily) {
			t.Errorf("DialContext(%q, %q): %v", tc[0], tc[1], err)
		}
	}
	if _, err := c.UDPAssociate(t.Context(), "udp4", 0); err == nil || !strings.Contains(err.Error(), "DialUDP") {
		t.Errorf("missing UDP callback: %v", err)
	}
}
