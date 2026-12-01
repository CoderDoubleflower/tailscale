// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"errors"
	"log"
	"os"

	"golang.org/x/sys/windows"
)

func main() {
	var session uint32
	if err := windows.ProcessIdToSessionId(uint32(os.Getpid()), &session); err != nil {
		log.Print(err)
		return
	}
	if session == 0 { // Services have no notification area.
		return
	}
	name, _ := windows.UTF16PtrFromString(`Local\TailscaleSocks5CommunityTray`)
	handle, err := windows.CreateMutex(nil, false, name)
	if handle != 0 {
		defer windows.CloseHandle(handle)
	}
	if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return
	}
	if err != nil {
		log.Print(err)
		return
	}
	run()
}
