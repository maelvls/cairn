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
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	if msg := removeRenamedSkill(dir, "cairn"); msg == "" {
		t.Fatal("no message")
	}
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Fatalf("old copy kept: %v", err)
	}

	// A symlink that still resolves is left alone.
	target := t.TempDir()
	if err := os.Symlink(target, old); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	removeRenamedSkill(dir, "cairn")
	if _, err := os.Lstat(old); err != nil {
		t.Fatalf("live symlink removed: %v", err)
	}

	// A dangling one (the checkout renamed the folder) goes away.
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(target, "gone"), old); err != nil {
		t.Fatal(err)
	}
	removeRenamedSkill(dir, "cairn")
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Fatalf("dangling symlink kept: %v", err)
	}

	// Other skills do not touch it.
	if err := os.MkdirAll(old, 0o755); err != nil {
		t.Fatal(err)
	}
	if msg := removeRenamedSkill(dir, "cairn-artifact"); msg != "" {
		t.Fatalf("unexpected: %s", msg)
	}
}

func TestOldSkillNameStillWorks(t *testing.T) {
	if got := currentSkillName("cairn-watch"); got != "cairn" {
		t.Fatalf("cairn-watch maps to %q", got)
	}
	if got := currentSkillName("cairn-artifact"); got != "cairn-artifact" {
		t.Fatalf("cairn-artifact maps to %q", got)
	}
	dir := t.TempDir()
	if err := skillInstall([]string{"cairn-watch", "--dir", dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cairn", "SKILL.md")); err != nil {
		t.Fatalf("cairn not installed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, "cairn-watch")); !os.IsNotExist(err) {
		t.Fatalf("installed under the old name: %v", err)
	}
}
