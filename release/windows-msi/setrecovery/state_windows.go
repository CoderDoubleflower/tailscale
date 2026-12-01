// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Match paths.ensureStateDirPermsWindows for the LocalSystem service. Supply
// the protected DACL at creation so there is no intermediate writable directory.
const serviceStateSDDL = "O:SYG:SYD:P(A;OICI;GA;;;SY)(A;OICI;GA;;;BA)"

func prepareState() error {
	programData, err := windows.KnownFolderPath(windows.FOLDERID_ProgramData, 0)
	if err != nil {
		return err
	}
	if !strings.EqualFold(filepath.Clean(os.Getenv("ProgramData")), filepath.Clean(programData)) {
		return errors.New("ProgramData does not match the Windows known folder")
	}
	trusted := func(sid *windows.SID) bool {
		return sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid)
	}
	// Windows can give the volume root to TrustedInstaller and allows users
	// to create their own children in ProgramData. Check from the root down.
	installer, err := windows.StringToSid("S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464")
	if err != nil {
		return err
	}
	var ancestors []string
	for dir := programData; ; dir = filepath.Dir(dir) {
		ancestors = append(ancestors, dir)
		if filepath.Dir(dir) == dir {
			break
		}
	}
	for i := len(ancestors) - 1; i >= 0; i-- {
		dir := ancestors[i]
		if err := checkStateObject(dir, stateAncestor, func(sid *windows.SID) bool { return trusted(sid) || sid.Equals(installer) }); err != nil {
			return fmt.Errorf("unsafe ProgramData ancestor %q: %w", dir, err)
		}
	}
	return prepareStateDir(filepath.Join(programData, "Tailscale"), serviceStateSDDL, trusted)
}
func prepareStateDir(dir, sddl string, trusted func(*windows.SID) bool) error {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	attrs := windows.SecurityAttributes{Length: uint32(unsafe.Sizeof(windows.SecurityAttributes{})), SecurityDescriptor: sd}
	if err := windows.CreateDirectory(path, &attrs); err != nil && !errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		return fmt.Errorf("create protected Tailscale state directory: %w", err)
	}
	if err := checkStateObject(dir, stateDirectory, trusted); err != nil {
		return fmt.Errorf("unsafe Tailscale state directory: %w", err)
	}
	if err := prepareEnvFile(filepath.Join(dir, "tailscaled-env.txt"), &attrs, trusted); err != nil {
		return fmt.Errorf("unsafe tailscaled-env.txt: %w", err)
	}
	return nil
}

// Seed the empty file as LocalSystem so an administrator can edit it without
// having to create it under an individual account. Never truncate or change
// the permissions of existing input to the LocalSystem service.
func prepareEnvFile(path string, attrs *windows.SecurityAttributes, trusted func(*windows.SID) bool) error {
	if err := checkStateObject(path, stateEnvFile, trusted); !errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return err
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, attrs,
		windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err == nil {
		if err := windows.CloseHandle(handle); err != nil {
			return err
		}
	} else if !errors.Is(err, windows.ERROR_FILE_EXISTS) {
		return fmt.Errorf("create protected environment file: %w", err)
	}
	// Also check the winner if another process created the file first.
	return checkStateObject(path, stateEnvFile, trusted)
}

type stateObject int

const (
	stateAncestor stateObject = iota
	stateDirectory
	stateEnvFile
	stateProgramDirectory // inherits Program Files permissions and must restrict effective writes
)

func checkStateObject(path string, kind stateObject, trusted func(*windows.SID) bool) error {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errors.New("reparse points are not allowed")
	}
	isDir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if isDir != (kind != stateEnvFile) || (!isDir && info.NumberOfLinks != 1) {
		return errors.New("unexpected object type or hard link")
	}
	sd, err := windows.GetSecurityInfo(handle, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	return checkStateACL(sd, kind, trusted)
}

func checkStateACL(sd *windows.SECURITY_DESCRIPTOR, kind stateObject, trusted func(*windows.SID) bool) error {
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || !trusted(owner) {
		return errors.New("owner must be SYSTEM or the Administrators group")
	}
	control, _, err := sd.Control()
	if err != nil {
		return err
	}
	if kind == stateDirectory && control&windows.SE_DACL_PROTECTED == 0 {
		return errors.New("state directory must have a protected DACL")
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return errors.New("missing DACL")
	}
	const fileDeleteChild = 0x0040
	// On ancestors, preserve Windows' default grants for creating children
	// and allow attributes on those non-empty directories. The delete bits
	// and control rights still cannot be granted to ordinary principals.
	const modifyRights = windows.GENERIC_WRITE | windows.GENERIC_ALL | windows.WRITE_DAC | windows.WRITE_OWNER | windows.DELETE | fileDeleteChild
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return err
		}
		if (kind == stateAncestor || kind == stateProgramDirectory) && ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 {
			continue
		}
		switch ace.Header.AceType {
		case windows.ACCESS_DENIED_ACE_TYPE:
			continue
		case windows.ACCESS_ALLOWED_ACE_TYPE:
		default:
			return errors.New("unsupported DACL entry")
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if trusted(sid) {
			continue
		}
		mask := windows.ACCESS_MASK(modifyRights)
		if kind != stateAncestor {
			mask |= windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | windows.FILE_WRITE_EA | windows.FILE_WRITE_ATTRIBUTES
		}
		if ace.Mask&mask != 0 {
			return errors.New("DACL grants modification to an untrusted principal")
		}
	}
	return nil
}
