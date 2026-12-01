// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"errors"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc/mgr"
)

var componentPath = msiDLL.NewProc("MsiGetComponentPathW")

// A failed major upgrade lets Windows Installer recreate the old service. The
// old packages stamped their marker through SCM after installation, so MSI
// does not recreate that value itself. Only reclaim a service verified before
// removal whose executable is still registered to the rolled-back product.
func restoreUpgradeService(related string) error {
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
	cfg, err := service.Config()
	if err != nil {
		return err
	}
	image := strings.Trim(cfg.BinaryPathName, `"`)
	if cfg.ServiceType != windows.SERVICE_WIN32_OWN_PROCESS || !strings.EqualFold(cfg.ServiceStartName, "LocalSystem") ||
		!filepath.IsAbs(image) || !registeredServiceImage(related, image) {
		return errors.New("restored service is not owned by the previous MSI")
	}
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, serviceKey, registry.QUERY_VALUE|registry.SET_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return err
	}
	defer key.Close()
	marker, _, err := key.GetStringValue(markerName)
	switch {
	case err == nil && marker != markerValue:
		return errors.New("the restored service has a different installer marker")
	case err != nil && !errors.Is(err, registry.ErrNotExist):
		return err
	}
	if err := key.SetStringValue(markerName, markerValue); err != nil {
		return err
	}
	// The old deferred action also configured the standard restart policy.
	// Preserve any recovery policy already restored by SCM.
	actions, err := service.RecoveryActions()
	if err != nil {
		return err
	}
	if len(actions) == 0 {
		return setCommunityRecovery(service)
	}
	return nil
}

func registeredServiceImage(related, image string) bool {
	// Keypath of the current service component and of the 0.1.0/0.1.1
	// component installed in the older Tailscale SOCKS5 Community directory.
	const current = "{69B7BD80-7658-5C39-95B0-49C97C54633A}"
	const legacy = "{18C2CB16-4CEC-45E7-B82F-D58BF238B200}"
	for _, id := range strings.Split(related, ";") {
		if _, err := windows.GUIDFromString(id); err != nil {
			continue
		}
		product, _ := windows.UTF16PtrFromString(id)
		for _, code := range []string{current, legacy} {
			component, _ := windows.UTF16PtrFromString(code)
			buf := make([]uint16, 32768)
			size := uint32(len(buf))
			state, _, _ := componentPath.Call(uintptr(unsafe.Pointer(product)), uintptr(unsafe.Pointer(component)), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)))
			const installStateLocal = 3
			if state == installStateLocal && strings.EqualFold(windows.UTF16ToString(buf), image) {
				return true
			}
		}
	}
	return false
}
