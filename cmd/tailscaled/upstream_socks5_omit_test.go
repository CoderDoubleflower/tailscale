// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build ts_omit_outboundproxy

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUpstreamSOCKS5OmittedStartup(t *testing.T) {
	const child = "TAILSCALED_TEST_OMIT_SOCKS_STARTUP"
	if os.Getenv(child) == "1" {
		os.Args = []string{"tailscaled", "-version"}
		main()
		t.Fatal("main returned")
	}

	// Isolate the child's disk configuration from the host's. The explicit
	// environment works in builds that disable disk configuration as well.
	stateDir := t.TempDir()
	envFile := filepath.Join(stateDir, "tailscaled-env.txt")
	if err := os.WriteFile(envFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, endpoint string
	}{
		{"unconfigured", ""},
		{"configured", "127.0.0.61:1080"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const authFile = "redact-auth-path-marker"
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestUpstreamSOCKS5OmittedStartup$")
			cmd.Env = append(os.Environ(), child+"=1", "TS_BE_CLI=false", "TS_DEBUG_ENV_FILE="+envFile,
				"TS_UPSTREAM_SOCKS5="+tc.endpoint, "TS_UPSTREAM_SOCKS5_AUTH_FILE="+authFile,
				"ProgramData="+stateDir, "LOCALAPPDATA="+stateDir)
			out, err := cmd.CombinedOutput()
			if tc.endpoint == "" {
				if err != nil {
					t.Fatalf("unconfigured startup error=%v, output=%q", err, out)
				}
				return
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 ||
				!strings.Contains(string(out), "TS_UPSTREAM_SOCKS5 is unsupported in this build (ts_omit_outboundproxy)") ||
				strings.Contains(string(out), tc.endpoint) || strings.Contains(string(out), authFile) {
				t.Fatalf("configured startup error=%v, output=%q", err, out)
			}
		})
	}
}
