// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build !js && !ts_omit_outboundproxy

package netns

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"tailscale.com/net/netmon"
	"tailscale.com/net/socks5"
	"tailscale.com/types/logger"
)

func TestUpstreamSOCKS5Config(t *testing.T) {
	previous := upstreamSOCKS5.Load()
	t.Cleanup(func() { upstreamSOCKS5.Store(previous) })
	t.Setenv("TS_UPSTREAM_SOCKS5", "")
	t.Setenv("TS_UPSTREAM_SOCKS5_AUTH_FILE", "ignored-relative-path")
	if err := ConfigureUpstreamSOCKS5FromEnv(); err != nil || UpstreamSOCKS5Enabled() {
		t.Fatalf("empty configuration: enabled=%v err=%v", UpstreamSOCKS5Enabled(), err)
	}
	if _, err := NewUpstreamSOCKS5Client(logger.Discard, netmon.NewStatic(), nil); err == nil {
		t.Fatal("NewUpstreamSOCKS5Client accepted an empty configuration")
	}
	t.Setenv("TS_UPSTREAM_SOCKS5_AUTH_FILE", "")
	for _, addr := range []string{"127.0.0.1:1080", "[::1]:1080", "[fe80::1%link]:1080"} {
		t.Setenv("TS_UPSTREAM_SOCKS5", addr)
		if err := ConfigureUpstreamSOCKS5FromEnv(); err != nil || !UpstreamSOCKS5Enabled() {
			t.Fatalf("configure %q: enabled=%v err=%v", addr, UpstreamSOCKS5Enabled(), err)
		}
		if _, err := NewUpstreamSOCKS5Client(logger.Discard, netmon.NewStatic(), nil); err != nil {
			t.Fatalf("new client for %q: %v", addr, err)
		}
	}
	old := upstreamSOCKS5.Load()
	for _, bad := range []string{"credential-marker.invalid:1080", "127.0.0.1:0", "[::]:1080", "[fe80::1]:1080", "255.255.255.255:1080"} {
		t.Setenv("TS_UPSTREAM_SOCKS5", bad)
		if err := ConfigureUpstreamSOCKS5FromEnv(); err == nil || strings.Contains(err.Error(), bad) || upstreamSOCKS5.Load() != old {
			t.Fatalf("invalid endpoint: err=%v, retained=%v", err, upstreamSOCKS5.Load() == old)
		}
	}
	t.Setenv("TS_UPSTREAM_SOCKS5", "127.0.0.1:1080")
	t.Setenv("TS_UPSTREAM_SOCKS5_AUTH_FILE", "relative-credential-marker")
	if err := ConfigureUpstreamSOCKS5FromEnv(); err == nil || strings.Contains(err.Error(), "credential-marker") {
		t.Fatalf("relative path error = %v", err)
	}
	p := filepath.Join(t.TempDir(), "credential-marker.json")
	t.Setenv("TS_UPSTREAM_SOCKS5_AUTH_FILE", p)
	if err := ConfigureUpstreamSOCKS5FromEnv(); err == nil || strings.Contains(err.Error(), p) {
		t.Fatalf("absent auth file error = %v", err)
	}
	for _, bad := range []string{
		`{"username":"credential-marker","password":42}`,
		`{"username":"credential-marker","password":null}`,
		`{"Username":"credential-marker","password":"pass"}`,
		`{"username":"credential-marker","username":"dup","password":"pass"}`,
		`{"username":"credential-marker","password":"pass","extra":"field"}`,
		`{"username":"credential-marker","password":"pass"}{}`,
		`{"username":"credential-marker"}`,
	} {
		if err := os.WriteFile(p, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if err := ConfigureUpstreamSOCKS5FromEnv(); err == nil || strings.Contains(err.Error(), "credential-marker") || upstreamSOCKS5.Load() != old {
			t.Fatalf("invalid auth file: err=%v, retained=%v", err, upstreamSOCKS5.Load() == old)
		}
	}
	if err := os.WriteFile(p, []byte(`{"username":"credential-marker","password":"pass"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := ConfigureUpstreamSOCKS5FromEnv(); err != nil {
		t.Fatal(err)
	}
	if auth := upstreamSOCKS5.Load().auth; auth == nil || auth.Username != "credential-marker" || auth.Password != "pass" {
		t.Fatal("incorrect auth configuration")
	}
	t.Setenv("TS_UPSTREAM_SOCKS5", "")
	if err := ConfigureUpstreamSOCKS5FromEnv(); err != nil || UpstreamSOCKS5Enabled() {
		t.Fatalf("clear configuration: enabled=%v err=%v", UpstreamSOCKS5Enabled(), err)
	}
}

func TestUpstreamSOCKS5Dialer(t *testing.T) {
	previous := upstreamSOCKS5.Load()
	t.Cleanup(func() { upstreamSOCKS5.Store(previous) })
	proxy, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	const want = "target.invalid:443"
	targets := make(chan string, 2)
	srv := &socks5.Server{
		Logf: logger.Discard,
		Dialer: func(_ context.Context, _, target string) (net.Conn, error) {
			targets <- target
			return nil, errors.New("fixture rejects CONNECT")
		},
	}
	go srv.Serve(proxy)
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:1")
	// The system proxy reader caches its environment. Also assert directly
	// that this path does not consult the ALL_PROXY wrapper.
	previousWrap := wrapDialer
	t.Cleanup(func() { wrapDialer = previousWrap })
	wrapDialer = func(d Dialer) Dialer {
		t.Error("explicit upstream passed through the ALL_PROXY wrapper")
		return d
	}
	t.Setenv("TS_UPSTREAM_SOCKS5", proxy.Addr().String())
	t.Setenv("TS_UPSTREAM_SOCKS5_AUTH_FILE", "")
	if err := ConfigureUpstreamSOCKS5FromEnv(); err != nil {
		t.Fatal(err)
	}
	var hookAddr string
	d := FromDialer(logger.Discard, netmon.NewStatic(), &net.Dialer{
		ControlContext: func(_ context.Context, _, addr string, _ syscall.RawConn) error {
			hookAddr = addr
			return nil
		},
		Timeout: time.Second,
	})
	if _, err := d.Dial("tcp", want); err == nil {
		t.Fatal("proxy rejection was ignored")
	}
	if got := hookAddr; got != proxy.Addr().String() {
		t.Errorf("ControlContext addr = %q, want proxy %q", got, proxy.Addr())
	}
	select {
	case got := <-targets:
		if got != want {
			t.Errorf("proxy target = %q, want %q", got, want)
		}
	default:
		t.Fatal("proxy did not receive CONNECT")
	}
	if _, err := d.Dial("udp4", "127.0.0.1:53"); err == nil {
		t.Fatal("explicit SOCKS TCP dialer accepted UDP")
	}
	p := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(p, []byte(`{"username":"credential-marker","password":"secret-marker"}`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TS_UPSTREAM_SOCKS5_AUTH_FILE", p)
	if err := ConfigureUpstreamSOCKS5FromEnv(); err != nil {
		t.Fatal(err)
	}
	c, err := NewUpstreamSOCKS5Client(logger.Discard, netmon.NewStatic(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.DialContext(context.Background(), "tcp", want); err == nil || strings.Contains(err.Error(), "marker") {
		t.Fatalf("auth negotiation error = %v", err)
	}
	select {
	case got := <-targets:
		t.Fatalf("auth rejection reached CONNECT to %q", got)
	default:
	}
}

func TestUpstreamSOCKS5UDPUnderlay(t *testing.T) {
	previous := upstreamSOCKS5.Load()
	t.Cleanup(func() { upstreamSOCKS5.Store(previous) })
	proxy, relay := startUDPAssociateFixture(t)
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:1")
	t.Setenv("TS_UPSTREAM_SOCKS5", proxy)
	t.Setenv("TS_UPSTREAM_SOCKS5_AUTH_FILE", "")
	if err := ConfigureUpstreamSOCKS5FromEnv(); err != nil {
		t.Fatal(err)
	}
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	if err != nil {
		t.Fatal(err)
	}
	port := probe.LocalAddr().(*net.UDPAddr).Port
	probe.Close()
	var configured bool
	c, err := NewUpstreamSOCKS5Client(logger.Discard, netmon.NewStatic(), func(uc *net.UDPConn) {
		configured = true
		if got := uc.LocalAddr().(*net.UDPAddr).Port; got != port {
			t.Errorf("relay socket local port = %d, want %d", got, port)
		}
		if got := uc.RemoteAddr().String(); got != relay {
			t.Errorf("relay socket peer = %s, want %s", got, relay)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	u, err := c.UDPAssociate(ctx, "udp4", uint16(port))
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if !configured {
		t.Error("UDP socket configuration callback was skipped")
	}
}

// startUDPAssociateFixture serves one IPv4 UDP association. It needs no
// packet-forwarding worker because the test exercises only socket setup.
func startUDPAssociateFixture(t *testing.T) (proxyAddr, relayAddr string) {
	t.Helper()
	loopback := net.IPv4(127, 0, 0, 1)
	relay, err := net.ListenUDP("udp4", &net.UDPAddr{IP: loopback})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { relay.Close() })
	proxy, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: loopback})
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() {
		finished <- func() error {
			defer relay.Close()
			conn, err := proxy.AcceptTCP()
			if err != nil {
				return err
			}
			defer conn.Close()
			if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
				return err
			}
			var greeting [3]byte
			if _, err := io.ReadFull(conn, greeting[:]); err != nil {
				return err
			}
			if greeting != [3]byte{5, 1, 0} {
				return fmt.Errorf("unexpected SOCKS5 greeting %x", greeting)
			}
			if _, err := conn.Write([]byte{5, 0}); err != nil {
				return err
			}
			var request [10]byte
			if _, err := io.ReadFull(conn, request[:]); err != nil {
				return err
			}
			if request != [10]byte{5, 3, 0, 1, 0, 0, 0, 0, 0, 0} {
				return fmt.Errorf("unexpected SOCKS5 UDP ASSOCIATE request %x", request)
			}
			port := uint16(relay.LocalAddr().(*net.UDPAddr).Port)
			reply := binary.BigEndian.AppendUint16([]byte{5, 0, 0, 1, 127, 0, 0, 1}, port)
			if _, err := conn.Write(reply); err != nil {
				return err
			}
			// Keep the association open until the client closes it.
			_, err = io.Copy(io.Discard, conn)
			return err
		}()
	}()
	t.Cleanup(func() {
		proxy.Close()
		select {
		case err := <-finished:
			if err != nil {
				t.Errorf("SOCKS5 UDP fixture: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Error("SOCKS5 UDP fixture did not stop")
		}
	})
	return proxy.Addr().String(), relay.LocalAddr().String()
}
