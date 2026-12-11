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

func TestRemoveRenamedSkill(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "cairn-watch")

	// A copied old skill goes away.
	os.MkdirAll(old, 0o755)
	if msg := removeRenamedSkill(dir, "cairn"); msg == "" {
		t.Fatal("no message")
	}
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Fatalf("old copy kept: %v", err)
	}

	// A symlink that still resolves is left alone.
	target := t.TempDir()
	os.Symlink(target, old)
	removeRenamedSkill(dir, "cairn")
	if _, err := os.Lstat(old); err != nil {
		t.Fatalf("live symlink removed: %v", err)
	}

	// A dangling one (the checkout renamed the folder) goes away.
	os.Remove(old)
	os.Symlink(filepath.Join(target, "gone"), old)
	removeRenamedSkill(dir, "cairn")
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Fatalf("dangling symlink kept: %v", err)
	}

	// Other skills do not touch it.
	os.MkdirAll(old, 0o755)
	if msg := removeRenamedSkill(dir, "cairn-artifact"); msg != "" {
		t.Fatalf("unexpected: %s", msg)
	}
}
