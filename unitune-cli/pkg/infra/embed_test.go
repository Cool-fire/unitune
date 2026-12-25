package infra

import (
	"os"
	"path/filepath"
	"testing"
)

func TestExtractToDirKeepsNodeModules(t *testing.T) {
	dir := t.TempDir()
	kept := filepath.Join(dir, "node_modules", "pkg.js")
	stale := filepath.Join(dir, "lib", "stale.ts")
	for _, path := range []string{kept, stale} {
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}

	if err := extractToDir(dir); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(kept); err != nil {
		t.Errorf("node_modules was not kept: %v", err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("stale file was not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cdk.json")); err != nil {
		t.Errorf("cdk.json was not extracted: %v", err)
	}
}
