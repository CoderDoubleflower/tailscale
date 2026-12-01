// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

//go:build !windows && (cgo || !darwin)

package systray

import "github.com/toqueteos/webbrowser"

func openWebURL(raw string) error { return webbrowser.Open(raw) }
