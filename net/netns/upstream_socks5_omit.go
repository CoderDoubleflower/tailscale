// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build ts_omit_outboundproxy

package netns

import (
	"errors"
	"net"
	"os"
)

// ConfigureUpstreamSOCKS5FromEnv rejects an explicit endpoint when proxy
// support is omitted. The caller must abort startup on error.
func ConfigureUpstreamSOCKS5FromEnv() error {
	if os.Getenv("TS_UPSTREAM_SOCKS5") != "" {
		return errors.New("TS_UPSTREAM_SOCKS5 is unsupported in this build (ts_omit_outboundproxy)")
	}
	return nil
}

// UpstreamSOCKS5Enabled reports whether an explicit upstream proxy is configured.
func UpstreamSOCKS5Enabled() bool { return false }

func explicitUpstreamDialer(*net.Dialer) Dialer { return nil }
