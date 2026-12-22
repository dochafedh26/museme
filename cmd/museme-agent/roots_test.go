package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestValidateSharedRoot(t *testing.T) {
	dir := t.TempDir()
	if _, err := validateSharedRoot(dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := validateSharedRoot("relative", nil); err == nil {
		t.Fatal("relative accepted")
	}
	if _, err := validateSharedRoot(filepath.Join(dir, "nope"), nil); err == nil {
		t.Fatal("missing accepted")
	}
	prot := filepath.Join(dir, "prot")
	_ = os.Mkdir(prot, 0o755)
	if _, err := validateSharedRoot(dir, []string{prot}); err == nil {
		t.Fatal("ancestor of protected accepted")
	}
}
