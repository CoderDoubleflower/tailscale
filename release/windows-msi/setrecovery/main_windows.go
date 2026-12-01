// SPDX-License-Identifier: BSD-3-Clause

// setrecovery is the MSI's deferred action before the daemon starts.
package main

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	serviceKey  = `SYSTEM\CurrentControlSet\Services\Tailscale`
	markerName  = "TailscaleCommunityMSI"
	markerValue = "9965C82D-FAEC-4BAE-82E8-F08759F202D3"
)

func main() {
	var err error
	switch {
	case len(os.Args) == 1:
		err = prepareService()
	case len(os.Args) == 2 && os.Args[1] == "prepare-state":
		err = prepareState()
	case len(os.Args) == 3 && os.Args[1] == "restore-upgrade":
		err = restoreUpgradeService(os.Args[2])
	case len(os.Args) == 5 && os.Args[1] == "install-tray":
		err = officialTrayAction(os.Args[1], os.Args[2], os.Args[3], os.Args[4] != "")
	case len(os.Args) == 3 && (os.Args[1] == "rollback-tray" || os.Args[1] == "commit-tray"):
		err = officialTrayAction(os.Args[1], os.Args[2], "", false)
	default:
		err = fmt.Errorf("unexpected MSI action")
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func prepareService() error {
	// Reapply failure configuration on repair as well as fresh installation.
	if err := configureRecovery(); err != nil {
		return err
	}
	// The marker lives on the SCM-owned key, so it disappears when the
	// service is deleted and independently recreated at the same path.
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, serviceKey, registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer key.Close()
	return key.SetStringValue(markerName, markerValue)
}

func configureRecovery() error {
	manager, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer manager.Disconnect()
	service, err := manager.OpenService("Tailscale")
	if err != nil {
		return err
	}
	defer service.Close()

	return setCommunityRecovery(service)
}

func setCommunityRecovery(service *mgr.Service) error {
	// Keep in sync with cmd/tailscaled/install_windows.go.
	actions := []mgr.RecoveryAction{}
	for _, seconds := range []time.Duration{1, 2, 4, 9, 16, 25, 36, 49, 64} {
		actions = append(actions, mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: seconds * time.Second})
	}
	return service.SetRecoveryActions(actions, 60)
}
