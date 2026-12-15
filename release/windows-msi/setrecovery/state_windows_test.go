// SPDX-License-Identifier: BSD-3-Clause

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestStateACL(t *testing.T) {
	const trustedDACL = "(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"
	trusted := func(sid *windows.SID) bool {
		return sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid)
	}
	for _, test := range []struct {
		name, sddl string
		kind       stateObject
		wantError  string
	}{
		{"new state", serviceStateSDDL, stateDirectory, ""},
		{"existing state", "O:SYD:PAI" + trustedDACL, stateDirectory, ""},
		{"existing config", "O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)", stateEnvFile, ""},
		{"ProgramData defaults", "O:SYD:PAI(A;OICIIO;GA;;;CO)" + trustedDACL + "(A;OICI;0x1200a9;;;BU)(A;CI;0x116;;;BU)", stateAncestor, ""},
		{"parent delete child", "O:SYD:P(A;;0x40;;;BU)", stateAncestor, "untrusted"},
		{"untrusted owner", "O:BUD:P" + trustedDACL, stateDirectory, "owner"},
		{"unprotected state", "O:BAD:" + trustedDACL, stateDirectory, "protected DACL"},
		{"null dacl", "O:SYD:NO_ACCESS_CONTROL", stateEnvFile, "missing DACL"},
		{"ancestor write dacl", "O:SYD:P(A;;WD;;;BU)(A;;0x40000;;;BU)", stateAncestor, "untrusted"},
		{"config write", "O:BAD:P(A;;FW;;;WD)", stateEnvFile, "untrusted"},
		{"personal config owner", "O:S-1-5-21-1-2-3-1001D:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;S-1-5-21-1-2-3-1001)", stateEnvFile, "owner"},
		{"changed owner but personal write remains", "O:BAD:AI(A;ID;FA;;;SY)(A;ID;FA;;;BA)(A;ID;FA;;;S-1-5-21-1-2-3-1001)", stateEnvFile, "untrusted"},
		{"state inherit write", "O:SYD:P(A;OICIIO;FW;;;BU)", stateDirectory, "untrusted"},
	} {
		t.Run(test.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(test.sddl)
			if err != nil {
				t.Fatal(err)
			}
			err = checkStateACL(sd, test.kind, trusted)
			if test.wantError == "" && err != nil || test.wantError != "" && (err == nil || !strings.Contains(err.Error(), test.wantError)) {
				t.Fatalf("checkStateACL() = %v, want error containing %q", err, test.wantError)
			}
		})
	}
}

func TestPrepareStateDir(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sid := user.User.Sid
	trusted := func(other *windows.SID) bool { return other.Equals(sid) }
	sddl := "O:" + sid.String() + "D:P(A;OICI;FA;;;" + sid.String() + ")"
	dir := filepath.Join(t.TempDir(), "Tailscale")
	if err := prepareStateDir(dir, sddl, trusted); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(dir, "tailscaled-env.txt")
	if data, err := os.ReadFile(config); err != nil || len(data) != 0 {
		t.Fatalf("new config = %q, %v; want empty file", data, err)
	}
	if err := os.WriteFile(config, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := prepareStateDir(dir, sddl, trusted); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "alias")
	if err := os.Link(config, alias); err != nil {
		t.Fatal(err)
	}
	if err := prepareStateDir(dir, sddl, trusted); err == nil || !strings.Contains(err.Error(), "hard link") {
		t.Fatalf("prepareStateDir accepted a hard-linked config: %v", err)
	}
	data, err := os.ReadFile(config)
	if err != nil || string(data) != "fixture" {
		t.Fatalf("existing config changed: %q, %v", data, err)
	}
}
