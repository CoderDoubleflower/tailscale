// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// Windows Installer serializes machine installs. Keep this transaction's
// backup beside the target so that the final and restoring renames are atomic.
func officialTrayAction(action, productCode, sourceMSI string, maintenance bool) error {
	product, err := windows.GUIDFromString(productCode)
	if err != nil {
		return err
	}
	programs, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFilesX64, 0)
	if err != nil {
		return err
	}
	installer, err := windows.StringToSid("S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464")
	if err != nil {
		return err
	}
	trusted := func(s *windows.SID) bool {
		return s.IsWellKnown(windows.WinLocalSystemSid) || s.IsWellKnown(windows.WinBuiltinAdministratorsSid) || s.Equals(installer)
	}
	var parents []string
	for dir := programs; ; dir = filepath.Dir(dir) {
		parents = append(parents, dir)
		if filepath.Dir(dir) == dir {
			break
		}
	}
	for i := len(parents) - 1; i >= 0; i-- {
		if err := checkStateObject(parents[i], stateAncestor, trusted); err != nil {
			return fmt.Errorf("check program files ancestor: %w", err)
		}
	}
	dir := filepath.Join(programs, "Tailscale")
	assets := filepath.Join(dir, "Assets")
	transaction := filepath.Join(assets, ".msi-tray-"+product.String())
	for _, p := range []string{dir, assets} {
		if err := checkStateObject(p, stateProgramDirectory, trusted); err != nil {
			if action != "install-tray" && os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("check tray directory %s: %w", p, err)
		}
	}
	target := filepath.Join(dir, vendorTray)
	if err := checkStateObject(transaction, stateProgramDirectory, trusted); err == nil {
		if action == "commit-tray" {
			return os.RemoveAll(transaction)
		}
		if err := rollbackTray(transaction, target); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if action != "install-tray" {
		return nil
	}

	err = checkStateObject(target, stateEnvFile, trusted)
	exists := err == nil
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("check tray destination: %w", err)
	}
	if exists {
		if err := verifyVendorFile(target, vendorTraySHA); err == nil {
			return nil // Repair can reuse the installed, verified binary offline.
		} else if !maintenance {
			return errors.New("an unrelated GUI already exists in the installation directory")
		}
	}
	if err := os.Mkdir(transaction, 0700); err != nil {
		return err
	}
	newExe, err := extractVendorTray(transaction, sourceMSI)
	if err != nil {
		return err
	}
	if exists {
		if err := os.Rename(target, filepath.Join(transaction, "original.exe")); err != nil {
			return err
		}
	} else if err := os.WriteFile(filepath.Join(transaction, "previously-absent"), nil, 0600); err != nil {
		return err
	}
	return os.Rename(newExe, target)
}

func rollbackTray(transaction, target string) error {
	backup := filepath.Join(transaction, "original.exe")
	if _, err := os.Lstat(backup); err == nil {
		if err := os.Rename(backup, target); err != nil {
			return fmt.Errorf("restore previous tray: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if _, err := os.Lstat(filepath.Join(transaction, "previously-absent")); err == nil {
		if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.RemoveAll(transaction)
}
