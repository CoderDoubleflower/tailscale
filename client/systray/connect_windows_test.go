// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package systray

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"tailscale.com/client/local"
	"tailscale.com/ipn"
	"tailscale.com/ipn/ipnstate"
)

func TestWindowsTrayConnect(t *testing.T) {
	for _, test := range []struct {
		state   ipn.State
		haveKey bool
		want    []string
	}{
		{ipn.NeedsLogin, false, []string{"GET /localapi/v0/status", "POST /localapi/v0/start", "POST /localapi/v0/login-interactive"}},
		{ipn.Stopped, true, []string{"GET /localapi/v0/status", "PATCH /localapi/v0/prefs"}},
	} {
		t.Run(test.state.String(), func(t *testing.T) {
			calls := make(chan string, 8)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls <- r.Method + " " + r.URL.Path
				switch r.URL.Path {
				case "/localapi/v0/status":
					json.NewEncoder(w).Encode(ipnstate.Status{BackendState: test.state.String(), HaveNodeKey: test.haveKey})
				case "/localapi/v0/start":
					var opts ipn.Options
					if err := json.NewDecoder(r.Body).Decode(&opts); err != nil || opts.UpdatePrefs != nil {
						t.Error("login replaced existing preferences")
					}
					w.WriteHeader(http.StatusNoContent)
				case "/localapi/v0/login-interactive":
					w.WriteHeader(http.StatusNoContent)
				case "/localapi/v0/prefs":
					var prefs ipn.MaskedPrefs
					if err := json.NewDecoder(r.Body).Decode(&prefs); err != nil || !prefs.WantRunningSet || !prefs.WantRunning {
						t.Error("reconnect did not set WantRunning")
					}
					json.NewEncoder(w).Encode(ipn.Prefs{})
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			menu := &Menu{lc: &local.Client{OmitAuth: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", server.Listener.Addr().String())
			}}}
			if err := menu.connectBackend(t.Context()); err != nil {
				t.Fatal(err)
			}
			var got []string
			for len(calls) > 0 {
				got = append(got, <-calls)
			}
			if !slices.Equal(got, test.want) || menu.loginRequested.Load() == test.haveKey {
				t.Fatalf("requests = %v; browser requested = %v", got, menu.loginRequested.Load())
			}
		})
	}
}
