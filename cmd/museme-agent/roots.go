package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func validateSharedRoot(root string, protected []string) (string, error) {
	root = strings.TrimSpace(root)
	if root == "" || !filepath.IsAbs(root) {
		return "", fmt.Errorf("shared folder must be an absolute path")
	}
	clean := filepath.Clean(root)
	if clean == filepath.VolumeName(clean)+string(filepath.Separator) {
		return "", fmt.Errorf("shared folder cannot be a drive root")
	}
	info, err := os.Stat(clean)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("shared folder must be an existing directory")
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		clean = resolved
	}
	lower := strings.ToLower(clean)
	for _, p := range protected {
		pl := strings.ToLower(filepath.Clean(p))
		if lower == pl || strings.HasPrefix(lower, pl+string(filepath.Separator)) || strings.HasPrefix(pl, lower+string(filepath.Separator)) {
			return "", fmt.Errorf("shared folder overlaps protected MuseME folders")
		}
	}
	return clean, nil
}

func (s *Server) handleRootsChange(w http.ResponseWriter, r *http.Request, body []byte) {
	var req struct {
		Root string `json:"root"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeErr(w, 400, "bad request")
		return
	}
	cfg := s.config()
	root, err := validateSharedRoot(req.Root, s.effectiveProtected(cfg))
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	backup := s.cfgPath + ".bak-" + time.Now().Format("20060102-150405")
	if data, err := os.ReadFile(s.cfgPath); err == nil {
		if err := os.WriteFile(backup, data, 0o600); err != nil {
			writeErr(w, 500, "backup config: "+err.Error())
			return
		}
	}
	old := cfg
	cfg.Roots = []string{root}
	if err := s.updateConfig(cfg); err != nil {
		_ = s.updateConfig(old)
		writeErr(w, 500, "update config (rolled back): "+err.Error())
		return
	}
	loaded, err := loadConfig(s.cfgPath)
	if err != nil || len(loaded.Roots) != 1 || loaded.Roots[0] != root || loaded.ClientPublicKey != old.ClientPublicKey || loaded.TrayPublicKey != old.TrayPublicKey {
		_ = s.updateConfig(old)
		s.audit.Log("roots_change", root, "rolled back")
		writeErr(w, 500, "verify failed, rolled back; backup "+backup)
		return
	}
	s.audit.Log("roots_change", strings.Join(old.Roots, ",")+" -> "+root, "ok backup="+filepath.Base(backup))
	writeJSON(w, 200, map[string]any{"ok": true, "roots": cfg.Roots, "paired": s.paired(), "backup": backup})
}
