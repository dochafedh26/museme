//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func psQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func changeSharedFolder() {
	st.mu.Lock()
	oldRoots := append([]string(nil), st.roots...)
	st.mu.Unlock()
	pick := "Add-Type -AssemblyName System.Windows.Forms; $d=New-Object System.Windows.Forms.FolderBrowserDialog; $d.Description='Choose the shared folder your Muse may work in'; if($d.ShowDialog() -eq 'OK'){ $d.SelectedPath }"
	out, err := runHidden("powershell.exe", "-NoProfile", "-STA", "-Command", pick)
	root := strings.TrimSpace(out)
	if err != nil || root == "" {
		return
	}
	if messageBox(fmt.Sprintf("Change shared folder to:\n\n%s\n\nYour paired Muse will work in this folder instead of %s. Pairing stays unchanged. Windows may ask for administrator approval to grant the museme account access.", root, strings.Join(oldRoots, ", ")), "Change shared folder", mbYesNo|mbIconWarning|mbSetForeground|mbTopMost) != idYes {
		return
	}
	// ACL: museme SID (never localized names), Modify folder, traverse parents.
	script := "$sid=(Get-LocalUser -Name 'museme').SID.Value; & icacls.exe " + psQuote(root) + " /grant \"*$sid`:(OI)(CI)M\"; if($LASTEXITCODE){exit $LASTEXITCODE}; $p=Split-Path " + psQuote(root) + " -Parent; while($p -and $p.Length -gt 3){ & icacls.exe $p /grant \"*$sid`:(X)\"; $p=Split-Path $p -Parent }"
	if out, err := runHidden("powershell.exe", "-NoProfile", "-Command", script); err != nil {
		tmp := filepath.Join(os.TempDir(), "museme-grant-folder.ps1")
		_ = os.WriteFile(tmp, []byte(script), 0o600)
		if _, err := shellExecuteLaunch("powershell.exe", []string{"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", tmp}, true); err != nil {
			balloon("MuseME", "Folder not changed: administrator approval cancelled or ACL failed. "+out)
			return
		}
		time.Sleep(3 * time.Second) // elevated grant; status verify below is authoritative for config
	}
	resp, err := apiCall("POST", "/v1/roots/change", map[string]any{"root": root})
	if err != nil {
		balloon("MuseME", "Folder not changed (rolled back): "+err.Error())
		return
	}
	_ = resp
	for i := 0; i < 10; i++ {
		status, err := apiCall("GET", "/v1/status", nil)
		if err == nil {
			if roots, ok := status["roots"].([]any); ok && len(roots) == 1 && strings.EqualFold(fmt.Sprint(roots[0]), root) {
				balloon("MuseME", "Shared folder changed to "+root+". Pairing unchanged.")
				return
			}
		}
		time.Sleep(time.Second)
	}
	balloon("MuseME", "Folder change sent but status did not verify; check tray status. Config backup was made.")
}
