// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"tailscale.com/util/winutil/authenticode"
)

// Reviewed together from Tailscale's signed x64 1.104.7 Windows installer.
const (
	vendorFilename = "tailscale-setup-1.104.7-amd64.msi"
	vendorURL      = "https://pkgs.tailscale.com/stable/" + vendorFilename
	vendorMSISHA   = "676b5b32fdd1aeaee90d8e8f38e222635b216fbdfbf877bf01cb1d7cda330ec5"
	vendorTraySHA  = "a9d86321053f50175127ae7af3fb55e87f39d8ef69340f3f59d847b533e68b78"
	vendorTray     = "tailscale-ipn.exe"
	vendorSigner   = "Tailscale Inc."
)

func verifyVendorFile(path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != want {
		return fmt.Errorf("%s has an unexpected SHA-256", filepath.Base(path))
	}
	return authenticode.Verify(path, vendorSigner)
}

// Use a local copy beside the user's MSI when available. A network install
// source is never opened with the Windows Installer service's credentials.
func vendorSource(ctx context.Context, originalMSI string) (io.ReadCloser, error) {
	vol := filepath.VolumeName(originalMSI)
	if len(vol) == 2 && vol[1] == ':' && filepath.IsAbs(originalMSI) {
		root, err := windows.UTF16PtrFromString(vol + `\`)
		if err != nil {
			return nil, err
		}
		switch windows.GetDriveType(root) {
		case windows.DRIVE_FIXED, windows.DRIVE_REMOVABLE, windows.DRIVE_CDROM:
			volume, err := os.OpenRoot(vol + `\`)
			if err != nil {
				return nil, err
			}
			defer volume.Close()
			name := filepath.Join(filepath.Dir(originalMSI), vendorFilename)
			f, err := volume.Open(strings.TrimLeft(name[len(vol):], `\/`))
			if err == nil {
				info, statErr := f.Stat()
				if statErr != nil || !info.Mode().IsRegular() {
					f.Close()
					return nil, errors.New("the adjacent official MSI must be a regular file")
				}
				return f, nil
			}
			if !os.IsNotExist(err) {
				return nil, err
			}
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, vendorURL, nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{CheckRedirect: func(r *http.Request, via []*http.Request) error {
		if r.URL.Scheme != "https" || len(via) >= 5 {
			return errors.New("unexpected redirect for the official installer")
		}
		return nil
	}}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("official installer download: HTTP %d", res.StatusCode)
	}
	return res.Body, nil
}

func extractVendorTray(work, originalMSI string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	source, err := vendorSource(ctx, originalMSI)
	if err != nil {
		return "", err
	}
	defer source.Close()
	pkg := filepath.Join(work, vendorFilename)
	dst, err := os.OpenFile(pkg, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	const limit = 128 << 20
	n, copyErr := io.Copy(dst, io.LimitReader(source, limit+1))
	if err := errors.Join(copyErr, dst.Close()); err != nil {
		return "", err
	}
	if n > limit {
		return "", errors.New("official installer exceeds size limit")
	}
	if err := verifyVendorFile(pkg, vendorMSISHA); err != nil {
		return "", err
	}
	cab := filepath.Join(work, "official.cab")
	if err := extractVendorCabinet(pkg, cab); err != nil {
		return "", err
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return "", err
	}
	// The pinned vendor MSI's File table maps this cabinet member to the GUI.
	cmd := exec.CommandContext(ctx, filepath.Join(sys, "expand.exe"), cab, "-F:ClientGUIx64", work)
	cmd.Dir = work
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("extract official GUI: %w: %s", err, strings.TrimSpace(string(out)))
	}
	// Keep an .exe extension for Authenticode's PE trust provider.
	exe := filepath.Join(work, vendorTray)
	if err := os.Rename(filepath.Join(work, "ClientGUIx64"), exe); err != nil {
		return "", err
	}
	if err := verifyVendorFile(exe, vendorTraySHA); err != nil {
		return "", err
	}
	return exe, nil
}

var (
	msiDLL       = windows.NewLazySystemDLL("msi.dll")
	openDatabase = msiDLL.NewProc("MsiOpenDatabaseW")
	openView     = msiDLL.NewProc("MsiDatabaseOpenViewW")
	executeView  = msiDLL.NewProc("MsiViewExecute")
	fetchRecord  = msiDLL.NewProc("MsiViewFetch")
	readStream   = msiDLL.NewProc("MsiRecordReadStream")
	closeMSI     = msiDLL.NewProc("MsiCloseHandle")
)

// Read the pinned package as a database. Do not start a second installation
// during the Windows Installer transaction or run vendor custom actions.
func extractVendorCabinet(pkg, cab string) error {
	path, err := windows.UTF16PtrFromString(pkg)
	if err != nil {
		return err
	}
	q, _ := windows.UTF16PtrFromString("SELECT `Data` FROM `_Streams` WHERE `Name`='cab1.cab'")
	var db, view, row uint32
	if rc, _, _ := openDatabase.Call(uintptr(unsafe.Pointer(path)), 0, uintptr(unsafe.Pointer(&db))); rc != 0 {
		return fmt.Errorf("open official MSI: %w", windows.Errno(rc))
	}
	defer closeMSI.Call(uintptr(db))
	if rc, _, _ := openView.Call(uintptr(db), uintptr(unsafe.Pointer(q)), uintptr(unsafe.Pointer(&view))); rc != 0 {
		return fmt.Errorf("open vendor cabinet view: %w", windows.Errno(rc))
	}
	defer closeMSI.Call(uintptr(view))
	if rc, _, _ := executeView.Call(uintptr(view), 0); rc != 0 {
		return windows.Errno(rc)
	}
	if rc, _, _ := fetchRecord.Call(uintptr(view), uintptr(unsafe.Pointer(&row))); rc != 0 {
		return fmt.Errorf("find vendor cabinet: %w", windows.Errno(rc))
	}
	defer closeMSI.Call(uintptr(row))
	out, err := os.OpenFile(cab, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	buf := make([]byte, 64<<10)
	for {
		n := uint32(len(buf))
		if rc, _, _ := readStream.Call(uintptr(row), 1, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); rc != 0 {
			return windows.Errno(rc)
		}
		if n == 0 {
			return out.Sync()
		}
		if _, err := out.Write(buf[:n]); err != nil {
			return err
		}
	}
}
