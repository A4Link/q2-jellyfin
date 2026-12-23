package main

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/A4Link/q2-jellyfin/internal/q2spot"
	"github.com/A4Link/q2-jellyfin/internal/selection"
)

var wantChoices = []string{"Original (no transcoding)", "Opus 320 kbps", "Opus 288 kbps", "Opus 256 kbps", "Opus 224 kbps",
	"Opus 192 kbps", "Opus 160 kbps", "Opus 128 kbps", "Opus 96 kbps", "Opus 64 kbps"}

// Sync Quality is Original (the server's file, untouched); its page offers Opus at each of the
// nine bitrates, highest first, and marks the one chosen.
func TestSyncQualityPage(t *testing.T) {
	d := newTestDaemon(t, &nav{albums: 2, songsPer: 1}, "", true)
	row, _ := find(d.do("storage"), "Sync Quality: Original")
	if row.Kind != "list" || row.URI != "defq" || row.Subtitle != "For every synced song" {
		t.Fatalf("settings row %+v", row)
	}
	r := d.do("defq")
	if strings.Join(titles(r), "|") != strings.Join(wantChoices, "|") || r.Rows[0].Subtitle != "Selected" || r.Message != "refresh" {
		t.Fatalf("page %q %+v", titles(r), r.Rows[0])
	}
	opus, _ := find(r, "Opus 96 kbps")
	if m := d.do(opus.URI, opus.Context).Message; m != "Sync Quality: Opus 96 kbps" {
		t.Fatalf("toast %q", m)
	}
	if row, _ := find(d.do("defq"), "Opus 96 kbps"); row.Subtitle != "Selected" {
		t.Fatalf("mark %+v", row)
	}
	if _, ok := find(d.do("storage"), "Sync Quality: Opus 96 kbps"); !ok {
		t.Fatalf("storage %q", titles(d.do("storage")))
	}
}

// Every item syncs at Sync Quality, whatever quality was saved with it (each item had its own up
// to 0.6): a change of Sync Quality brings the songs on the card again at the new one, and the
// next save of the selection writes it over the old.
func TestEveryItemAtSyncQuality(t *testing.T) {
	d := newTestDaemon(t, &nav{albums: 2, songsPer: 1}, "", true)
	sel := selection.Set{Version: 1}
	sel.Toggle(selection.Item{Kind: selection.KindAlbum, ID: "al0", Name: "Album 000", Quality: "opus-64"})
	sel.Save(filepath.Join(d.dir, "selection.json"))
	d.syncOK(t)
	for _, e := range d.manifest().Songs {
		if e.Quality != "original" {
			t.Fatalf("synced at %q, not Sync Quality", e.Quality)
		}
	}
	d.do("setdefq", "opus-128")
	if row, _ := find(d.do("albums"), "Sync Now"); row.Subtitle != "1 waiting" {
		t.Fatalf("Sync Now %+v", row)
	}
	d.syncOK(t)
	for _, e := range d.manifest().Songs {
		if e.Quality != "opus-128" {
			t.Fatalf("synced again at %q", e.Quality)
		}
	}
	d.do("toggle", "album:al1")
	for _, it := range d.selected(t) {
		if it.Quality != "opus-128" {
			t.Fatalf("saved %+v", it)
		}
	}
}

// Streaming Quality offers the same choices; a setting saved as "Same as Default" (empty) is Sync
// Quality's, and keeps that value when Sync Quality changes.
func TestStreamQualityPage(t *testing.T) {
	d := newTestDaemon(t, &nav{}, "", true)
	os.WriteFile(filepath.Join(d.dir, "settings.json"), []byte(`{"defaultQuality":"opus-224"}`), 0o644) // as 0.6 left it
	if _, ok := find(d.do("storage"), "Streaming Quality: Opus 224 kbps"); !ok {
		t.Fatalf("%q", titles(d.do("storage")))
	}
	r := d.do("streamq")
	if strings.Join(titles(r), "|") != strings.Join(wantChoices, "|") || r.Message != "refresh" {
		t.Fatalf("%q", titles(r))
	}
	if row, _ := find(r, "Opus 224 kbps"); row.Subtitle != "Selected" {
		t.Fatalf("mark %+v", row)
	}
	d.do("setdefq", "original")
	if d.settings().stream() != "opus-224" {
		t.Fatalf("followed Sync Quality: %q", d.settings().stream())
	}
	opus, _ := find(r, "Opus 160 kbps")
	if m := d.do(opus.URI, opus.Context).Message; m != "Streaming Quality: Opus 160 kbps" || d.settings().stream() != "opus-160" {
		t.Fatalf("%q %q", m, d.settings().stream())
	}
}

// A held item keeps its songs at the quality on the card, as the plan does: a song it shares with
// another item, after Sync Quality is lowered, stays as it is and nothing waits for a sync.
func TestHeldItemKeepsQualityOnCard(t *testing.T) {
	d := newTestDaemon(t, &nav{albums: 1, songsPer: 2}, "", true)
	d.do("toggle", "album:al0")
	d.do("toggle", "playlist:pl1") // al0's songs
	d.syncOK(t)
	d.do("hold", "album:al0")
	d.do("setdefq", "opus-128")
	d.syncOK(t)
	for _, e := range d.manifest().Songs {
		if e.Quality != "original" {
			t.Fatalf("a held item's song synced again at %q", e.Quality)
		}
	}
	r := d.do("playlists")
	if row, ok := find(r, "Sync Now"); ok {
		t.Fatalf("Sync Now %+v in %q", row, titles(r))
	}
}

// A held Entire Library holds the playlists it takes in too: a change of Sync Quality plans nothing
// for them and shows no Sync Now.
func TestHeldLibraryHoldsItsPlaylists(t *testing.T) {
	d := newTestDaemon(t, &nav{albums: 1, songsPer: 2}, "", true) // pl1 holds al0's songs
	d.do("setdefq", "opus-128")
	d.do("toggle", "library:all")
	d.syncOK(t)
	d.do("hold", "library:all")
	d.do("setdefq", "original")
	d.preview(t)
	d.mu.Lock()
	pl := d.daemon.preview.plan
	d.mu.Unlock()
	if pl.Changes() {
		t.Fatalf("plan %+v", *pl)
	}
	if row, ok := find(d.do("playlists"), "Sync Now"); ok {
		t.Fatalf("Sync Now %+v", row)
	}
}

// A change of Sync Quality while a sync runs starts it again at the new quality, as a hold does:
// the songs it hadn't fetched yet don't come at the old one.
func TestSyncQualityChangeRestartsSync(t *testing.T) {
	n := &nav{albums: 1, songsPer: 3, block: make(chan struct{})}
	d := newTestDaemon(t, n, "", true)
	d.do("toggle", "album:al0")
	d.preview(t)
	d.do("start")
	eventually(t, "the sync to run", func() bool { return d.runner.Snapshot().State == "running" })
	if m := d.do("setdefq", "opus-128").Message; m != "Sync Quality: Opus 128 kbps · checking the sync again" {
		t.Fatalf("toast %q", m)
	}
	close(n.block)
	eventually(t, "the restarted sync", func() bool {
		s := d.runner.Snapshot()
		return s.State == "done" && s.Total == 3
	})
	for _, e := range d.manifest().Songs {
		if e.Quality != "opus-128" {
			t.Fatalf("synced at %q", e.Quality)
		}
	}
}

// After a finished sync, a change of Sync Quality gives the Sync page's "Sync complete" way to the
// new preview, which offers to bring the songs again.
func TestSyncQualityChangeAfterSyncPreviews(t *testing.T) {
	d := newTestDaemon(t, &nav{albums: 1, songsPer: 2}, "", true)
	d.do("toggle", "album:al0")
	d.preview(t)
	d.do("start")
	eventually(t, "the sync to finish", func() bool { return d.runner.Snapshot().State == "done" })
	d.do("setdefq", "opus-128")
	if r := d.preview(t); !slices.Contains(titles(r), "Start Sync") {
		t.Fatalf("Sync page %q", titles(r))
	}
}

// runningSync starts a sync of album al0 whose downloads wait for n.block.
func runningSync(t *testing.T, n *nav) *tdaemon {
	t.Helper()
	d := newTestDaemon(t, n, "", true)
	d.do("toggle", "album:al0")
	d.preview(t)
	d.do("start")
	eventually(t, "the sync to run", func() bool { return d.runner.Snapshot().State == "running" })
	return d
}

// A sync paused when Sync Quality changes is stopped, not started again by itself: the Sync page
// offers the new preview's Start Sync.
func TestPausedSyncQualityChangeWaitsForStart(t *testing.T) {
	n := &nav{albums: 1, songsPer: 3, block: make(chan struct{})}
	d := runningSync(t, n)
	d.do("pause")
	eventually(t, "the sync to pause", func() bool { return d.runner.Snapshot().State == "paused" })
	if m := d.do("setdefq", "opus-128").Message; m != "Sync Quality: Opus 128 kbps · press Start Sync to continue" {
		t.Fatalf("toast %q", m)
	}
	close(n.block)
	eventually(t, "the sync to stop", func() bool { return d.runner.Snapshot().State == "idle" })
	r := d.preview(t)
	time.Sleep(200 * time.Millisecond) // the preview done: nothing starts it
	if st := d.runner.Snapshot().State; st != "idle" || !slices.Contains(titles(r), "Start Sync") {
		t.Fatalf("state %s, Sync page %q", st, titles(r))
	}
}

// A sync stopped by a change of Sync Quality doesn't start again by itself when the new preview
// can't read the selection: the preview fails.
func TestRestartWithDamagedSelection(t *testing.T) {
	n := &nav{albums: 1, songsPer: 3, block: make(chan struct{})}
	d := runningSync(t, n)
	os.WriteFile(filepath.Join(d.dir, "selection.json"), []byte(`{"items":[{"kind":`), 0o644)
	d.do("setdefq", "opus-128")
	close(n.block)
	d.bg.Wait()
	d.mu.Lock()
	p, auto := d.daemon.preview, d.autoStart
	d.mu.Unlock()
	if p == nil || !p.done || p.err == nil || auto {
		t.Fatalf("preview %+v, autoStart %v", p, auto)
	}
	if st := d.runner.Snapshot().State; st == "running" {
		t.Fatalf("a sync started: %s", st)
	}
}

// Sync Quality chosen again as it is changes nothing: a sync under way goes on, its download kept.
func TestSyncQualitySameKeepsSync(t *testing.T) {
	n := &nav{albums: 1, songsPer: 3, block: make(chan struct{})}
	d := runningSync(t, n)
	d.mu.Lock()
	gen := d.gen
	d.mu.Unlock()
	if m := d.do("setdefq", "original").Message; m != "Sync Quality: Original" {
		t.Fatalf("toast %q", m)
	}
	d.bg.Wait()
	d.mu.Lock()
	again := d.gen
	d.mu.Unlock()
	if st := d.runner.Snapshot().State; st != "running" || again != gen {
		t.Fatalf("state %s, gen %d -> %d", st, gen, again)
	}
	close(n.block)
}

// Always Re-encode under an Original Sync Quality changes no synced song, only streaming: a sync
// under way goes on, its download kept. Under an Opus one it starts the sync again.
func TestReencodeRestartsOnlyUnderOpus(t *testing.T) {
	n := &nav{albums: 1, songsPer: 3, block: make(chan struct{})}
	defer close(n.block)
	d := runningSync(t, n)
	d.mu.Lock()
	gen := d.gen
	d.mu.Unlock()
	if m := d.do("reencode").Message; m != "Always Re-encode: On" {
		t.Fatalf("toast %q", m)
	}
	d.bg.Wait()
	d.mu.Lock()
	again := d.gen
	d.mu.Unlock()
	if st := d.runner.Snapshot().State; st != "running" || again != gen {
		t.Fatalf("state %s, gen %d -> %d", st, gen, again)
	}
	d.do("setdefq", "opus-128")
	d.bg.Wait()
	eventually(t, "the sync to run again", func() bool { return d.runner.Snapshot().State == "running" })
	if m := d.do("reencode").Message; m != "Always Re-encode: Off · checking the sync again" {
		t.Fatalf("toast under Opus %q", m)
	}
}

// Two changes of Sync Quality in a row mid-sync, the second while the first's preview is still at
// work (the sync stopped): the sync runs again at the second.
func TestSyncQualityChangedTwiceRestartsAtLast(t *testing.T) {
	n := &nav{albums: 1, songsPer: 3, block: make(chan struct{}), holdAlbum: make(chan struct{})}
	var held atomic.Bool // getAlbum waits while it is set
	done := make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-time.After(time.Millisecond):
			}
			if !held.Load() {
				select {
				case n.holdAlbum <- struct{}{}:
				case <-time.After(time.Millisecond):
				}
			}
		}
	}()
	d := runningSync(t, n)
	held.Store(true)
	time.Sleep(20 * time.Millisecond)
	d.do("setdefq", "opus-128")
	eventually(t, "the sync to stop", func() bool {
		d.mu.Lock()
		p := d.daemon.preview
		d.mu.Unlock()
		return d.runner.Snapshot().State == "idle" && p != nil
	})
	d.do("setdefq", "opus-64")
	held.Store(false)
	close(n.block)
	eventually(t, "the restarted sync", func() bool {
		s := d.runner.Snapshot()
		return s.State == "done" && s.Total == 3
	})
	for _, e := range d.manifest().Songs {
		if e.Quality != "opus-64" {
			t.Fatalf("synced at %q", e.Quality)
		}
	}
}

// A setting that can't be saved says so, and isn't shown as chosen; a sync under way goes on.
func TestSettingNotSaved(t *testing.T) {
	n := &nav{albums: 1, songsPer: 3, block: make(chan struct{})}
	d := runningSync(t, n)
	if err := os.Mkdir(filepath.Join(d.dir, "settings.json"), 0o755); err != nil { // a file can't be written there
		t.Fatal(err)
	}
	if r := d.do("setstreamq", "opus-160"); r.Status != q2spot.Error || r.Message != settingsDamaged { // nor read
		t.Fatalf("reply %+v", r)
	}
	if r := d.do("setdefq", "opus-128"); r.Status != q2spot.Error || r.Message != "Couldn't save the setting" {
		t.Fatalf("setdefq reply %+v", r)
	}
	if r := d.do("swipe"); r.Status != q2spot.Error || r.Message != settingsDamaged { // unreadable: nothing written (A5-P2-2)
		t.Fatalf("swipe reply %+v", r)
	}
	d.bg.Wait()
	if st := d.runner.Snapshot().State; st != "running" {
		t.Fatalf("state %s", st)
	}
	close(n.block)
}

// Swipe Between Sections with settings.json readable but the folder not writable (a full or
// read-only card) says it wasn't saved, as every other setting does (review A7a-P1-1).
func TestSwipeNotSaved(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	d := newTestDaemon(t, &nav{}, "", true)
	if err := d.saveSettings(settings{}); err != nil {
		t.Fatal(err)
	}
	os.Chmod(d.dir, 0o555)
	t.Cleanup(func() { os.Chmod(d.dir, 0o755) })
	on := d.swipeOn()
	if r := d.do("swipe"); r.Status != q2spot.Error || r.Message != "Couldn't save the setting" {
		t.Fatalf("swipe reply %+v", r)
	}
	if d.swipeOn() != on {
		t.Fatal("swipe changed though it wasn't saved")
	}
}

// A damaged settings.json is offered for restore in Settings: the old file kept as
// settings.json.bad, the defaults written with Report Plays Off, and every setting usable again
// (C27 follow-up).
func TestRestoreDamagedSettings(t *testing.T) {
	d := newTestDaemon(t, &nav{albums: 1, songsPer: 1}, "", true)
	f := filepath.Join(d.dir, "settings.json")
	if r := d.do("settings"); slices.Contains(titles(r), "Restore Default Settings") {
		t.Fatalf("offered with no file: %q", titles(r))
	}
	os.WriteFile(f, []byte(`{"defaultQuality":"opus-1`), 0o644)
	r := d.do("settings")
	if got := titles(r); len(got) < 2 || got[0] != "Settings file is damaged" || got[1] != "Restore Default Settings" {
		t.Fatalf("Settings: %q", got)
	}
	if m := d.do("restoresettings").Message; m != "Default settings restored · Report Plays is Off" {
		t.Errorf("restore: %q", m)
	}
	if b, _ := os.ReadFile(f + ".bad"); string(b) != `{"defaultQuality":"opus-1` {
		t.Errorf("settings.json.bad: %q", b)
	}
	if s, err := d.settingsErr(); err != nil || s.ReportPlays != "off" || s.DefaultQuality != "" {
		t.Errorf("restored %+v, %v", s, err)
	}
	if r := d.do("settings"); slices.Contains(titles(r), "Settings file is damaged") {
		t.Errorf("still damaged: %q", titles(r))
	}
	if r := d.do("swipe"); r.Status == q2spot.Error { // the settings are usable again
		t.Errorf("swipe: %q", r.Message)
	}
	if m := d.do("restoresettings").Message; m != "Settings can be read: nothing to restore" {
		t.Errorf("a second restore: %q", m)
	}
}

// Restore Default Settings whose save fails leaves the damaged file in place, so Report Plays
// still reads Off; the row says what the restore brings back (review 1207 P1-6, P1-9).
func TestRestoreFailedSaveKeepsReportsOff(t *testing.T) {
	d := newTestDaemon(t, &nav{}, "", true)
	f := filepath.Join(d.dir, "settings.json")
	os.WriteFile(f, []byte("{"), 0o644)
	if r := d.do("settings"); !slices.ContainsFunc(r.Rows, func(r q2spot.Row) bool {
		return r.URI == "restoresettings" && r.Subtitle == "Report Plays stays Off · Sync Quality back to Original"
	}) {
		t.Errorf("restore row: %+v", r.Rows)
	}
	os.Mkdir(f+".tmp", 0o755) // the save can't write
	if r := d.do("restoresettings"); r.Status != q2spot.Error {
		t.Fatalf("restore: %q %q", r.Status, r.Message)
	}
	if b, err := os.ReadFile(f); string(b) != "{" || d.reportsOn() {
		t.Errorf("after the failed restore: settings.json %q (%v), Report Plays on %v", b, err, d.reportsOn())
	}
}

// A settings.json that can't be read at all (here a directory; on a Q2 an I/O error from a damaged
// FAT cluster chain) is moved aside as settings.json.bad and the fresh file written, Report Plays
// Off. A fresh file that can't be written moves nothing (review 1207 P3-1).
func TestRestoreUnreadableSettings(t *testing.T) {
	d := newTestDaemon(t, &nav{}, "", true)
	f := filepath.Join(d.dir, "settings.json")
	os.Remove(f)
	os.Mkdir(f, 0o755)
	os.WriteFile(filepath.Join(f, "x"), []byte("x"), 0o644)
	os.Mkdir(f+".new.tmp", 0o755) // the fresh file can't be written
	if r := d.do("restoresettings"); r.Status != q2spot.Error {
		t.Fatalf("restore with no room: %q %q", r.Status, r.Message)
	}
	if fi, err := os.Stat(f); err != nil || !fi.IsDir() || d.reportsOn() {
		t.Errorf("after the failed restore: settings.json %v (%v), Report Plays on %v", fi, err, d.reportsOn())
	}
	os.Remove(f + ".new.tmp")
	if r := d.do("restoresettings"); r.Status == q2spot.Error {
		t.Fatalf("restore: %q", r.Message)
	}
	if s, err := d.settingsErr(); err != nil || !reflect.DeepEqual(s, freshSettings()) || d.reportsOn() {
		t.Errorf("after the restore: %+v (%v), Report Plays on %v", s, err, d.reportsOn())
	}
	if _, err := os.Stat(filepath.Join(f+".bad", "x")); err != nil {
		t.Errorf("the damaged settings.json not kept: %v", err)
	}
}

// While Restore Default Settings runs, settings.json is always the damaged file or the new one,
// both Off: reportsOn takes no lock, so a moment with no file (the defaults, Report Plays On) could
// send a play the user had turned off, and a power cut there would leave it On (C27, review 1207
// P2-2).
func TestRestoreNeverReadsReportsOn(t *testing.T) {
	d := newTestDaemon(t, &nav{}, "", true)
	f := filepath.Join(d.dir, "settings.json")
	// The file the user had, before anything reads: a card with no settings.json reads the
	// defaults, Report Plays On, as it should, and a reader started first could see that (CI did).
	os.WriteFile(f, []byte(`{"ReportPlays":"off"`), 0o644)
	var on atomic.Int32
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if d.reportsOn() {
				on.Add(1)
			}
		}
	}()
	for i := 0; i < 1000; i++ {
		os.WriteFile(f, []byte(`{"ReportPlays":"off"`), 0o644) // damaged, and the user had Off
		if r := d.do("restoresettings"); r.Status == q2spot.Error {
			t.Fatalf("restore: %q", r.Message)
		}
	}
	close(stop)
	<-done
	if n := on.Load(); n > 0 {
		t.Errorf("Report Plays read On %d times during restores of a file that said Off", n)
	}
}

// A settings.json.bad left a directory by an earlier restore of an unreadable settings.json (it
// moves the directory aside) doesn't stop a later damaged file's restore, which copies its bytes
// to .bad (review 1207 P4-1).
func TestRestoreOverDirectoryBad(t *testing.T) {
	d := newTestDaemon(t, &nav{}, "", true)
	f := filepath.Join(d.dir, "settings.json")
	os.Mkdir(f, 0o755)
	os.WriteFile(filepath.Join(f, "x"), []byte("x"), 0o644)
	if r := d.do("restoresettings"); r.Status == q2spot.Error {
		t.Fatalf("the directory's restore: %q", r.Message)
	}
	os.WriteFile(f, []byte("{garbage"), 0o644) // damaged again later
	if r := d.do("restoresettings"); r.Status == q2spot.Error {
		t.Fatalf("the later restore: %q", r.Message)
	}
	if s, err := d.settingsErr(); err != nil || s.ReportPlays != "off" {
		t.Errorf("after the later restore: %+v, %v", s, err)
	}
	if b, _ := os.ReadFile(f + ".bad"); string(b) != "{garbage" {
		t.Errorf("settings.json.bad: %q", b)
	}
}

// A Sync Quality the app doesn't know, typed into settings.json, stops the sync preview, which would
// plan every Opus song at Original; a Sync Quality chosen on the Q2 puts it right and keeps the
// other settings. An unknown Streaming Quality, or an earlier version's MP3, stops nothing (N23, N12).
func TestUnknownSyncQuality(t *testing.T) {
	d := newTestDaemon(t, &nav{albums: 1, songsPer: 2}, "", true)
	d.saveSettings(settings{DefaultQuality: "opus-128"})
	d.do("toggle", "album:al0")
	d.preview(t)
	d.do("start")
	eventually(t, "the sync to finish", func() bool { return d.runner.Snapshot().State == "done" })
	f := filepath.Join(d.dir, "settings.json")
	preview := func(json string) string {
		os.WriteFile(f, []byte(json), 0o644)
		d.do("check")
		return strings.Join(titles(q2spot.Reply{Rows: afterOptions(d.preview(t))}), "|")
	}
	if got := preview(`{"defaultQuality":"opus-128","streamQuality":"opus-999"}`); got != "Everything is up to date" {
		t.Errorf("unknown Streaming Quality: preview %q", got)
	}
	if got := preview(`{"defaultQuality":"mp3-128"}`); got != "Everything is up to date" { // Opus 128 now
		t.Errorf("mp3-128: preview %q", got)
	}
	if got := preview(`{"defaultQuality":"opus-999","streamQuality":"opus-96","keepFree":"1G","reencode":"on"}`); got != errSyncQuality.Error()+"|Restore Default Settings|Details" {
		t.Fatalf("unknown Sync Quality: preview %q", got)
	}
	for _, p := range [][]string{{"swipe"}, {"setsort", "albums added"}} {
		if r := d.do(p[0], p[1:]...); r.Message != errSyncQuality.Error() {
			t.Errorf("%v: %q", p, r.Message)
		}
	}
	if m := d.do("setdefq", "opus-128").Message; m != "Sync Quality: Opus 128 kbps" {
		t.Errorf("setdefq: %q", m)
	}
	s, err := d.settingsErr()
	if err != nil || s.DefaultQuality != "opus-128" || s.StreamQuality != "opus-96" || s.KeepFree != "1G" || !s.reencode() || !d.reportsOn() {
		t.Errorf("after Sync Quality: %+v, %v", s, err)
	}
	// no Streaming Quality chosen: it follows the Sync Quality put right, not the unknown one's Original
	preview(`{"defaultQuality":"opus-l28"}`)
	d.do("setdefq", "opus-128")
	if s := d.settings(); s.StreamQuality != "" || s.stream() != "opus-128" {
		t.Errorf("Streaming Quality after Sync Quality: %+v", s)
	}
}

// While settings.json is damaged no plays are sent, and Settings says so, even where the file
// itself reads On.
func TestDamagedSettingsReportRow(t *testing.T) {
	for _, js := range []string{`{"defaultQuality":"opus-999"}`, `{"defaultQuality":"opus-1`} {
		d := newTestDaemon(t, &nav{}, "", true)
		os.WriteFile(filepath.Join(d.dir, "settings.json"), []byte(js), 0o644)
		if got := titles(d.do("settings")); d.reportsOn() || !slices.Contains(got, "Report Plays to Server: Off") {
			t.Errorf("%s: %q", js, got)
		}
	}
}

// While settings.json is damaged Sync Quality is shown as Unknown, no choice marked: Original isn't
// in force, and pressing it would replace the Opus songs. One chosen is Streaming Quality's too.
func TestUnknownSyncQualityShown(t *testing.T) {
	for _, js := range []string{`{"defaultQuality":"opus-l28"}`, `{"defaultQuality":"opus-1`, `{"defaultQuality":128}`} {
		d := newTestDaemon(t, &nav{}, "", true)
		os.WriteFile(filepath.Join(d.dir, "settings.json"), []byte(js), 0o644)
		if got := titles(d.do("storage")); got[0] != "Sync Quality: Unknown" {
			t.Errorf("%s: %q", js, got)
		}
		for _, r := range d.do("defq").Rows {
			if r.Subtitle != "" {
				t.Errorf("%s: %s: %s", js, r.Title, r.Subtitle)
			}
		}
		d.do("setdefq", "opus-128")
		if got := titles(d.do("storage")); got[0] != "Sync Quality: Opus 128 kbps" || got[1] != "Streaming Quality: Opus 128 kbps" {
			t.Errorf("%s: %q", js, got)
		}
	}
}

// While settings.json is damaged, which stops the sync, Browse doesn't offer it for the songs on
// the card, as it would at Original.
func TestDamagedSettingsBrowse(t *testing.T) {
	for _, js := range []string{`{"defaultQuality":"opus-l28"}`, `{"defaultQuality":"opus-1`} {
		d := newTestDaemon(t, &nav{albums: 1, songsPer: 2}, "", true)
		d.saveSettings(settings{DefaultQuality: "opus-128"})
		d.do("toggle", "album:al0")
		d.preview(t)
		d.do("start")
		eventually(t, "the sync to finish", func() bool { return d.runner.Snapshot().State == "done" })
		os.WriteFile(filepath.Join(d.dir, "settings.json"), []byte(js), 0o644)
		r := d.do("albums")
		if row, _ := find(r, "Album 000"); row.Subtitle != "Artist · On Q2" || slices.Contains(titles(r), "Sync Now") {
			t.Errorf("%s: %q, rows %q", js, row.Subtitle, titles(r))
		}
	}
}
