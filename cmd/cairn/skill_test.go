package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInstallSkillReplacesAndSparesSymlinks(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "cairn-artifact")
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dest, "stale.md")
	os.WriteFile(stale, []byte("old"), 0o644)
	if _, err := installSkill(dir, "cairn-artifact"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale file kept: %v", err)
	}
	fi, err := os.Stat(filepath.Join(dest, "SKILL.md"))
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("SKILL.md: %v %v", fi, err)
	}
	if skillDescription("cairn-artifact") == "" {
		t.Fatal("no description")
	}

	// A symlinked skill follows a checkout: left alone.
	os.RemoveAll(dest)
	target := t.TempDir()
	os.Symlink(target, dest)
	if _, err := installSkill(dir, "cairn-artifact"); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Fatal("wrote through the symlink")
	}
}
