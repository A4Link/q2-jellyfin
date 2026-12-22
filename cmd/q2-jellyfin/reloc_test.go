package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/A4Link/q2-jellyfin/internal/creds"
)

// moved is where Q2 Pod 2.0.6+ keeps an app whose q2app says relocatable=1.
func moved(card string) string { return filepath.Join(card, ".q2", "apps", "jellyfin") }

// The app runs from .q2/apps/jellyfin/ as from .jellyfin/: its records go there, and nothing
// makes a .jellyfin/ at the card's root (Q2 Pod would list it as a second app).
func TestRunsFromMovedFolder(t *testing.T) {
	n := &nav{albums: 1, songsPer: 2}
	card := t.TempDir()
	d := newTestDaemonAt(t, moved(card), card, t.TempDir(), n, "", true)
	d.do("toggle", "album:al0")
	d.syncOK(t)
	for _, f := range []string{"manifest.json", "selection.json", "log.txt"} {
		if _, err := os.Stat(filepath.Join(moved(card), f)); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(filepath.Join(card, ".jellyfin")); !os.IsNotExist(err) {
		t.Errorf(".jellyfin at the root: %v", err)
	}
	if row, _ := find(d.do("album", "album:al0"), "Song 0"); row.Subtitle != "Artist · On Q2" {
		t.Errorf("Song 0 %q", row.Subtitle)
	}
}

// An install Q2 Pod moves keeps everything: after .jellyfin/ becomes .q2/apps/jellyfin/, the app
// is still signed in (the key stays in /mnt/data, and the sealed file doesn't name its path), the
// synced album is On Q2, settings and Sync are as they were, and old cache files still clear.
func TestMovedInstallKeepsEverything(t *testing.T) {
	n := &nav{albums: 2, songsPer: 2}
	card := t.TempDir()
	d := newTestDaemonOn(t, card, n, "", true)
	d.do("toggle", "album:al0")
	d.syncOK(t)
	d.do("toggle", "album:al1") // chosen, not synced yet
	if err := d.saveSettings(settings{ReportPlays: "off", KeepFree: "1G"}); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(d.dir, "cache"), 0o755)
	os.WriteFile(filepath.Join(d.dir, "cache", "old.flac"), make([]byte, 100), 0o644)
	d.runner.Cancel()
	os.MkdirAll(filepath.Dir(moved(card)), 0o755)
	if err := os.Rename(d.dir, moved(card)); err != nil {
		t.Fatal(err)
	}

	d2 := newTestDaemonAt(t, moved(card), card, t.TempDir(), n, "", false) // signed in by its saved file only
	if c, ok := creds.Load(d2.dir); !ok || c.Token != "tok" {
		t.Fatalf("sign-in after the move: %v %+v", ok, c)
	}
	if row, _ := find(d2.do("album", "album:al0"), "Song 0"); row.Subtitle != "Artist · On Q2" {
		t.Errorf("Song 0 %q", row.Subtitle)
	}
	if row, _ := find(d2.do("albums"), "Sync Now"); row.Subtitle != "1 waiting" {
		t.Errorf("Sync Now %q", row.Subtitle)
	}
	if s := d2.settings(); s.ReportPlays != "off" || s.KeepFree != "1G" {
		t.Errorf("settings %+v", s)
	}
	if got := d2.clearCache(); got != 100 {
		t.Errorf("cleared %d bytes", got)
	}
	d2.syncOK(t)
	if _, err := os.Stat(filepath.Join(card, ".jellyfin")); !os.IsNotExist(err) {
		t.Errorf(".jellyfin back at the root: %v", err)
	}
}
