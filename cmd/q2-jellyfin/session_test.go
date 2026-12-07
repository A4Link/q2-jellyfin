package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/A4Link/q2-jellyfin/internal/jellyfin"
	"github.com/A4Link/q2-jellyfin/internal/q2spot"
	"github.com/A4Link/q2-jellyfin/internal/syncer"
)

// endedNow signs d in, has a play waiting, then ends the session on the server and opens Albums.
func endedNow(t *testing.T, d *tdaemon, n *nav) q2spot.Reply {
	t.Helper()
	if err := d.rep.box.add(report{Kind: playedKind, Item: "al0.0", At: time.Now().Unix()}); err != nil {
		t.Fatal(err)
	}
	n.reportStatus.Store(503) // plays wait in the outbox, whatever the sign-in
	n.revoked.Store(true)
	return d.do("albums")
}

// A session the server ended (401 to the token, confirmed by /Users/Me) turns the page asked for
// into the sign-in page, saying why, without the user going to Settings → Account → Sign Out.
func TestSessionEndedShowsSignIn(t *testing.T) {
	n := &nav{albums: 1, songsPer: 1}
	d := newTestDaemon(t, n, "", true)
	r := endedNow(t, d, n)
	if _, ok := find(r, "Sign In with Quick Connect"); !ok || r.Message != "refresh" {
		t.Fatalf("not the sign-in page: %q %q", r.Message, titles(r))
	}
	if row, ok := find(r, endedTitle); !ok || row.Subtitle != endedNote {
		t.Errorf("no reason on the page: %q", titles(r))
	}
	if d.client() != nil || n.pings.Load() == 0 {
		t.Errorf("signed in %v, pings %d", d.client() != nil, n.pings.Load())
	}
	if _, err := os.Stat(filepath.Join(d.dir, "credentials")); !os.IsNotExist(err) {
		t.Errorf("the token is still on the card: %v", err)
	}
	if got := d.rep.box.pending(); len(got) != 1 {
		t.Errorf("the play waiting went: %v", got)
	}
	// any other page asked for meanwhile is the sign-in page too; an action says why
	if r := d.do("artists"); r.Message != "refresh" || !slices.Contains(titles(r), endedTitle) {
		t.Errorf("Artists: %q %q", r.Message, titles(r))
	}
	if r := d.do("start"); r.Status != q2spot.Login || r.Message != endedToast {
		t.Errorf("an action: %q %q", r.Status, r.Message)
	}
}

// One list the account lost answers 401 while the token still works (/Users/Me): no sign-out.
func TestOneRefusedListKeepsSession(t *testing.T) {
	n := &nav{albums: 1, songsPer: 1}
	d := newTestDaemon(t, n, "", true)
	n.libLost.Store(true)
	d.do("albums")
	if d.client() == nil {
		t.Fatal("signed out by one refused list")
	}
	if _, err := os.Stat(d.endedPath()); !os.IsNotExist(err) {
		t.Errorf("session-ended file: %v", err)
	}
}

// The same account signing in again keeps the plays waiting; the reason leaves the page.
func TestSessionEndedSameAccountKeepsWork(t *testing.T) {
	n := &nav{albums: 1, songsPer: 1}
	d := newTestDaemon(t, n, "", true)
	endedNow(t, d, n)
	d.tick() // a send while signed out finds no client: no failure, so none is asked for again
	d.bg.Wait()
	n.revoked.Store(false)
	n.reportStatus.Store(0)
	if err := d.signedIn(jellyfin.Creds{Server: d.loginServer(), User: "U", Token: "tok2", UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	if got := d.rep.box.pending(); len(got) != 1 {
		t.Errorf("the play waiting went: %v", got)
	}
	d.tick() // the sign-in asked for a send: the kept play goes now (review 1207 P3-2)
	d.bg.Wait()
	if got := n.reported(); !slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "played al0.0 ") }) {
		t.Errorf("the kept play wasn't sent: %q, outbox %+v", got, d.outbox())
	}
	if _, err := os.Stat(d.endedPath()); !os.IsNotExist(err) {
		t.Errorf("session-ended file left: %v", err)
	}
	if d.sessionWasEnded() {
		t.Error("still says the session ended")
	}
}

// Another account signing in gets none of the last one's waiting work, after a restart too.
func TestSessionEndedOtherAccountDropsWork(t *testing.T) {
	n := &nav{albums: 1, songsPer: 1}
	card, tmp := t.TempDir(), t.TempDir()
	d := newTestDaemonIn(t, card, tmp, n, "", true)
	endedNow(t, d, n)
	n.revoked.Store(false)
	d2 := newTestDaemonIn(t, card, tmp, n, "", false) // the app restarted meanwhile
	if r := d2.do("menu"); !slices.Contains(titles(r), endedTitle) {
		t.Errorf("after a restart: %q", titles(r))
	}
	if err := d2.signedIn(jellyfin.Creds{Server: d.loginServer(), User: "v", Token: "tok3", UserID: "u2"}); err != nil {
		t.Fatal(err)
	}
	if got := d2.rep.box.pending(); len(got) != 0 {
		t.Errorf("another account's plays kept: %v", got)
	}
	if _, err := os.Stat(d2.endedPath()); !os.IsNotExist(err) {
		t.Errorf("session-ended file left: %v", err)
	}
}

// Sign Out after a session the server ended forgets which account it was.
func TestSignOutClearsEnded(t *testing.T) {
	n := &nav{albums: 1, songsPer: 1}
	d := newTestDaemon(t, n, "", true)
	endedNow(t, d, n)
	n.revoked.Store(false)
	d.signedIn(jellyfin.Creds{Server: d.loginServer(), User: "u", Token: "tok2", UserID: "u1"})
	if err := d.signOut(); err != nil {
		t.Fatal(err)
	}
	if r := d.do("menu"); slices.Contains(titles(r), endedTitle) {
		t.Errorf("Sign Out's page says the server ended it: %q", titles(r))
	}
}

// A sync running when the server ends the session pauses, as its own 401 would have, rather than
// fail the songs left; the same account signing in again resumes it (review 1207 P1-1).
func TestSessionEndedPausesSync(t *testing.T) {
	n := &nav{albums: 1, songsPer: 3, block: make(chan struct{})}
	d := newTestDaemon(t, n, "", true)
	d.runner.Backoff = []time.Duration{time.Millisecond, time.Millisecond}
	d.do("toggle", "album:al0")
	d.preview(t)
	d.do("start")
	eventually(t, "the first download", func() bool { return n.mediaReqs.Load() > 0 })
	n.revoked.Store(true)
	d.do("albums")
	if !d.sessionWasEnded() {
		t.Fatal("session not ended")
	}
	close(n.block) // the download under way ends; the next song finds no sign-in
	eventually(t, "the sync to stop", func() bool { return !d.runner.Busy() })
	if s := d.runner.Snapshot(); s.State != "paused" || !errors.Is(s.Err, syncer.ErrRefused) {
		t.Fatalf("state %q, %v (done %d, failed %d), want paused for the account", s.State, s.Err, s.Done, s.Failed)
	}
	n.revoked.Store(false)
	if err := d.signedIn(jellyfin.Creds{Server: d.loginServer(), User: "U", Token: "tok2", UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the sync to finish", func() bool { return d.runner.Snapshot().State == "done" })
	if s := d.runner.Snapshot(); s.Failed != 0 || len(d.manifest().Songs) != 3 {
		t.Errorf("after the sign-in: failed %d, %d songs on the card", s.Failed, len(d.manifest().Songs))
	}
}

// A play Q2 Pod logged before the server ended the session, not read yet, is sent once the same
// account signs in again: that sign-in doesn't move the place in the log (review 1207 P1-2).
func TestSessionEndedKeepsLoggedPlays(t *testing.T) {
	t.Cleanup(func() { clock = time.Now })
	t0 := time.Now()
	clock = func() time.Time { return t0 }
	n := &nav{}
	d := newTestDaemon(t, n, "", true)
	m, _ := reportSongs(d.card)
	if err := m.Save(d.card, filepath.Join(d.dir, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	d.sendNow(t) // the first read: the place in the log
	played := t0.Unix() + 60
	os.WriteFile(filepath.Join(d.card, ".scrobbler.log"), []byte(logHeader+listen("Miles", "Kind", "Blue", 2, played)), 0o644)
	clock = func() time.Time { return t0.Add(2 * time.Minute) }
	n.revoked.Store(true)
	d.do("albums")
	if !d.sessionWasEnded() {
		t.Fatal("session not ended")
	}
	n.revoked.Store(false)
	if err := d.signedIn(jellyfin.Creds{Server: d.loginServer(), User: "U", Token: "tok2", UserID: "u1"}); err != nil {
		t.Fatal(err)
	}
	d.sendNow(t)
	if got, want := n.reported(), []string{"played blue1 " + day(played)}; !slices.Equal(got, want) {
		t.Errorf("reported %q, want %q", got, want)
	}
}

// Every action row the app shows answers a press while signed out with a toast (Q2 Pod shows an
// action's Message as one), not the sign-in page with Message "refresh" (review 1207 P1-5). The
// ops are read from the code: act("x", ...) and Kind: "action", URI: "x"; a few are answered before
// the sign-in check (reply's first switch) and need none.
func TestSignedOutActionsToast(t *testing.T) {
	noSignIn := map[string]bool{"pwsignin": true, "qccancel": true, "qc": true, "resetsel": true,
		"restoresettings": true, "setsort": true, "setorder": true, "sortorder": true, "keepfree": true,
		"clearcache": true, "reencode": true, "reportplays": true, "swipe": true}
	re := regexp.MustCompile(`act\("(\w+)"|Kind: "action", URI: "(\w+)"`)
	files, _ := filepath.Glob("*.go")
	ops := map[string]bool{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			ops[m[1]+m[2]] = true
		}
	}
	if len(ops) < 20 {
		t.Fatalf("found only %d action ops: %v", len(ops), ops)
	}
	d := newTestDaemon(t, &nav{albums: 1, songsPer: 1}, "", false)
	for op := range ops {
		if noSignIn[op] {
			continue
		}
		if !actionOps[op] {
			t.Errorf("action row %q is not in actionOps", op)
			continue
		}
		if r := d.do(op, "x 0"); r.Status != q2spot.Login || r.Message != "Sign in first" {
			t.Errorf("%s signed out: status %q, message %q", op, r.Status, r.Message)
		}
	}
}
