package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/A4Link/q2-jellyfin/internal/creds"
	"github.com/A4Link/q2-jellyfin/internal/jellyfin"
)

// End-to-end checks, against the real test server, of what the session-ended and reinstall changes
// assume of Jellyfin itself: that a device removed under Dashboard → Devices makes its token answer
// 401 (/Users/Me too), and that an Original song's file on the card has the size the server lists.

// removeDevice is the server's admin removing the Q2 under Dashboard → Devices (DELETE /Devices,
// with the test server's API key), which ends its session.
func removeDevice(t *testing.T, conf *liveConf, deviceID string) {
	t.Helper()
	b, err := os.ReadFile(os.Getenv("JELLYFIN_TEST_SERVER"))
	if err != nil {
		t.Fatal(err)
	}
	var k struct {
		APIKey string `json:"apiKey"`
	}
	if err := json.Unmarshal(b, &k); err != nil || k.APIKey == "" {
		t.Fatalf("no apiKey in server.json: %v", err)
	}
	req, _ := http.NewRequest("DELETE", conf.URL+"/Devices?id="+url.QueryEscape(deviceID), nil)
	req.Header.Set("Authorization", `MediaBrowser Token="`+k.APIKey+`"`)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		t.Fatalf("DELETE /Devices: %s", resp.Status)
	}
}

// signInAgain signs d in again as the test server's music user, as the sign-in page would.
func signInAgain(t *testing.T, d *tdaemon, conf *liveConf, server string) {
	t.Helper()
	cl, err := d.newClient(jellyfin.Creds{Server: server, User: conf.User.Name, Password: conf.User.Password})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cr, err := cl.SignIn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.signedIn(cr); err != nil {
		t.Fatal(err)
	}
}

// The Q2 removed on the server: the next page that asks the server is the sign-in page, saying
// why, with no Sign Out pressed; signing in again as the same user brings the pages back and
// forgets the ended session.
func TestLiveSessionEnded(t *testing.T) {
	d, conf := liveDaemon(t, 0)
	if r := d.do("albums"); d.client() == nil || slices.Contains(titles(r), endedTitle) {
		t.Fatalf("before: %q", titles(r))
	}
	c, ok := creds.Load(d.dir)
	if !ok || c.DeviceID == "" {
		t.Fatalf("no device id in the sign-in: %+v", ok)
	}
	removeDevice(t, conf, c.DeviceID)
	// Albums, just listed, comes from the app's list cache for a few minutes and asks the server
	// nothing; the first page that asks it (Playlists, not opened yet) finds the session gone.
	r := d.do("playlists")
	if !slices.Contains(titles(r), endedTitle) || r.Message != "refresh" {
		t.Fatalf("after the device was removed: %q %q", r.Message, titles(r))
	}
	if d.client() != nil || !exists(d.endedPath()) {
		t.Fatalf("still signed in %v, session-ended file %v", d.client() != nil, exists(d.endedPath()))
	}
	signInAgain(t, d, conf, c.Server)
	if r := d.do("albums"); slices.Contains(titles(r), endedTitle) || len(r.Rows) < 2 {
		t.Fatalf("signed in again: %q", titles(r))
	}
	if exists(d.endedPath()) {
		t.Error("session-ended file left after the same user signed in")
	}
}

// A reinstall (.jellyfin's manifest gone, the music kept) on the real server: the next sync
// downloads none of the Original songs already on the card (each file stays the same file), writes
// no "(Jellyfin)" copy of the Favourites playlist, and offers nothing to remove.
func TestLiveReinstallAdopts(t *testing.T) {
	d, _ := liveDaemon(t, 0)
	d.do("syncfav")
	waitSync(t, d, "done")
	songs := onCard(t, d)
	if len(songs) != 3 {
		t.Fatalf("on the card %q", songs)
	}
	before := map[string]os.FileInfo{}
	for _, f := range songs {
		fi, err := os.Stat(filepath.Join(d.card, "Jellyfin", f))
		if err != nil {
			t.Fatal(err)
		}
		before[f] = fi
	}
	if err := os.Remove(filepath.Join(d.dir, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	d.do("check")
	d.preview(t)
	d.do("start")
	waitSync(t, d, "done")
	for _, f := range songs {
		fi, err := os.Stat(filepath.Join(d.card, "Jellyfin", f))
		if err != nil || !os.SameFile(before[f], fi) {
			t.Errorf("%s downloaded again (or gone: %v)", f, err)
		}
	}
	if got := onCard(t, d); strings.Join(got, "|") != strings.Join(songs, "|") {
		t.Errorf("on the card after the reinstall %q", got)
	}
	m, _ := filepath.Glob(filepath.Join(d.card, "_explaylist_data", "*.m3u"))
	for _, f := range m {
		if strings.Contains(filepath.Base(f), "(Jellyfin") {
			t.Errorf("a copy was written: %s", filepath.Base(f))
		}
	}
	d.do("check")
	if r := d.preview(t); slices.ContainsFunc(titles(r), func(s string) bool { return strings.Contains(s, "earlier install") }) {
		t.Errorf("leftovers offered: %q", titles(r))
	}
}
