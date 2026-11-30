# Upstream SOCKS5 for tailscaled

Set `TS_UPSTREAM_SOCKS5=127.0.0.1:1080` in the daemon environment to enable this mode. The endpoint must be a numeric IP address and a nonzero port. Use brackets for IPv6, for example `[::1]:1080`, and include a zone for an IPv6 link-local address. Leave `TS_UPSTREAM_SOCKS5` unset or empty to use the daemon's default outbound behavior. Changes take effect on restart.

A build with `ts_omit_outboundproxy` rejects a nonempty `TS_UPSTREAM_SOCKS5` at startup. The error identifies the unsupported setting without printing its value or the authentication file path.

For SOCKS5 username/password authentication, set `TS_UPSTREAM_SOCKS5_AUTH_FILE` to an absolute path readable by the daemon account. The file is limited to 16 KiB and contains one UTF-8 JSON object with exactly two unique fields. Each value must be a string of 1–255 bytes.

```json
{"username":"example-user","password":"example-password"}
```

Restrict filesystem permissions or ACLs to the daemon account and authorized administrators. The daemon reads credentials into memory at startup without logging them. RFC 1929 authentication sends credentials without transport encryption, so run the proxy locally or use a trusted network path to it. The proxy must support the configured authentication method.

On Windows, set the variables in the service environment or in `%ProgramData%\Tailscale\tailscaled-env.txt`. For a file path containing spaces, put the path directly after `=` without surrounding quotes. The service parent and its daemon subprocess both load the disk environment and parse the proxy configuration before initializing network activity, including early parent log uploads. Invalid enabled configuration aborts startup with a redacted error. A valid configuration requires no successful proxy connection at startup.

## Data paths

- **TCP.** The initial control HTTP request, control Noise tunnel, DERP connections, and log uploads use SOCKS5 CONNECT. Names are sent to the proxy as names, with DERP map numeric candidates sent as IP addresses. The original service identity is used by HTTP, TLS, and Noise. Control Noise bypasses the dial plan, including ACE, in this mode. On the covered paths, this setting takes precedence over `ALL_PROXY`, the HTTP proxy environment, and platform HTTP proxy settings. Failed attempts do not fall back to direct connections.
- **UDP.** The first version supports IPv4 UDP destinations. A SOCKS5 UDP association carries STUN, disco, WireGuard, and peer-relay client traffic. IPv6 destinations inside the association are unsupported. The client requires a numeric relay address in the SOCKS5 UDP ASSOCIATE reply and rejects domain-valued `BND.ADDR` replies.
  - The daemon's embedded netcheck uses numeric IPv4 STUN targets only and skips hostname-only STUN nodes. Successful STUN probes can advertise the observed external endpoint. The daemon does not advertise local, cloud, static, UPnP, PCP, SOCKS5 `BND.ADDR`, or STUN4LocalPort endpoint candidates in this mode.
  - If the association closes, the daemon clears stale endpoints and retries with backoff. If UDP is unavailable or a peer cannot be reached over it, the daemon can use DERP over SOCKS5 TCP when CONNECT succeeds.
- **Scope.** This configuration covers the named daemon data paths. The independent DNS resolver, standalone CLI netcheck, and local peer-relay server are outside its scope. Local IPC and tailnet user traffic retain their routing semantics. Direct peer connectivity depends on the proxy relay, its NAT behavior, and the remote peer. This mode does not guarantee a direct path to every peer or cover all process traffic.

## Testing

Run the local package tests from the repository root.

```sh
go test ./net/socks5client ./net/netns ./net/tsdial ./control/controlclient ./control/controlhttp ./control/ts2021 ./derp/derphttp ./logpolicy ./net/netcheck ./wgengine/magicsock ./cmd/tailscaled
```

For an integration check, run a local SOCKS5 server that supports CONNECT and UDP ASSOCIATE and start a test daemon with the settings above. Check its proxy-side trace for control, DERP, log upload, and IPv4 UDP traffic. Stop the UDP association and check that the daemon retries it and uses DERP while TCP CONNECT is still available. Stop the proxy entirely and check that the covered paths fail without dialing the destination directly. Use a test account and test daemon instance.
