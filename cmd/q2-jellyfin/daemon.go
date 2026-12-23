package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/A4Link/q2-jellyfin/internal/applog"
	"github.com/A4Link/q2-jellyfin/internal/creds"
	"github.com/A4Link/q2-jellyfin/internal/fw"
	"github.com/A4Link/q2-jellyfin/internal/jellyfin"
	"github.com/A4Link/q2-jellyfin/internal/library"
	"github.com/A4Link/q2-jellyfin/internal/q2"
	"github.com/A4Link/q2-jellyfin/internal/q2spot"
	"github.com/A4Link/q2-jellyfin/internal/quality"
	"github.com/A4Link/q2-jellyfin/internal/selection"
	"github.com/A4Link/q2-jellyfin/internal/syncer"
	"github.com/A4Link/q2-jellyfin/internal/tlsroots"
)

const (
	answerIn  = 8 * time.Second  // every Q2SPOT/1 reply within this (the firmware gives up at 15 s)
	idleAfter = 30 * time.Minute // exit 0 after this long with no request, sync or stream
	// previewTTL: a preview older than this is computed again when Sync is opened. Entire Library's
	// asks the server for every song, so it is kept as long as a list (listFor): an album added or
	// a playlist changed on the server shows on the Sync page up to 5 minutes later. A selection
	// change (gen), Check Again and Sync Favourites (dropPreview) compute it again at once, and so
	// does a heart sent to the server with Favourites in Sync (favsChanged).
	previewTTL = listFor
	armFor     = 10 * time.Second // Clear Playback Cache, Sign Out: a second press within this does it
	logoutIn   = 5 * time.Second  // Sign Out's word to the server, in the background
)

// errSignedOut is src's answer with no sign-in (signed out, or the server ended the session): a
// sync running then pauses for the account, as on its own 401, and the same account's next sign-in
// resumes it (endedSignIn).
var errSignedOut = syncer.ErrSignedOut

// settings is .jellyfin/settings.json. DefaultQuality is Sync Quality (its name up to 0.6, kept
// in the file). StreamQuality "" (Same as Default up to 0.6) is Sync Quality's: it takes that
// value when Sync Quality next changes (setdefq).
type settings struct {
	DefaultQuality string `json:"defaultQuality,omitempty"`
	StreamQuality  string `json:"streamQuality,omitempty"`
	KeepFree       string `json:"keepFree,omitempty"` // keepFree; "" is defaultKeepFree
	// Swipe is Swipe Between Sections (swipe.go): "off", or "" or "on" (an earlier version's) for on.
	Swipe string `json:"swipe,omitempty"`
	// Sort is each list's sort ("albums", "artists", "playlists"; sort.go); none is Name, A to Z.
	Sort map[string]listSort `json:"sort,omitempty"`
	// ReportPlays is Report Plays to Server (report.go): "off", or "" for on.
	ReportPlays string `json:"reportPlays,omitempty"`
	// Reencode is Always Re-encode (quality_ui.go): "on", or "" for off, when a lossy song stays as
	// it is under an Opus quality.
	Reencode string `json:"reencode,omitempty"`
}

// reencode is Always Re-encode: a lossy song is transcoded to the chosen Opus quality too.
func (s settings) reencode() bool { return s.Reencode == "on" }

// def is Sync Quality, every synced song's: Original (the server's file, no transcoding) unless
// an Opus transcode is chosen.
func (s settings) def() string { return quality.Normal(s.DefaultQuality) }

// stream is Streaming Quality: Sync Quality's until one is chosen (see settings).
func (s settings) stream() string {
	if s.StreamQuality == "" {
		return s.def()
	}
	return quality.Normal(s.StreamQuality)
}

// stateKeys is the state file: version, and hold=1 while a sync or Quick Connect is under way.
type stateKeys struct {
	st   *q2.State
	mu   sync.Mutex
	hold bool
}

func (s *stateKeys) setHold(h bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hold = h
	return s.flush()
}

func (s *stateKeys) remove() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.st.Remove()
}

func (s *stateKeys) flush() error {
	m := map[string]string{"version": version}
	if s.hold {
		m["hold"] = "1"
	}
	return s.st.Write(m)
}

// daemon is the running app: the Q2SPOT/1 handler (device) and what it drives.
type daemon struct {
	dir, card, tmp string // the app folder (.jellyfin/, or .q2/apps/jellyfin/ on Q2 Pod 2.0.6+), the card's root, /tmp
	caps           fw.Caps
	log            *applog.Log
	state          *stateKeys
	login          login // sign-in on the Q2 (login.go)
	runner         *syncer.Runner
	stream         *streamer
	newClient      func(jellyfin.Creds) (*jellyfin.Client, error)
	free           func(path string) int64
	localIP        func() string     // the Q2's Wi-Fi address, "" without Wi-Fi (q2.LocalIP)
	netNow         func() q2.Network // the network the Q2 is on (q2.CurrentNetwork), for a plain http server (homenet.go)
	netMu          sync.Mutex
	net            q2.Network // netNow's last read, at netAt
	netAt          time.Time
	netRefused     bool // the last secret's request was refused (homenet.go logRefusal)
	allowMu        sync.Mutex
	allow          *allowList  // http-allow.txt as last read, nil to read it again (httpallow.go)
	allowFI        os.FileInfo // its stat at that read, nil after a failed one
	allowGone      bool        // that read found it missing (its defaults kept until it is there)
	wifiOff        func() bool // the user's Wi-Fi switch is off (q2.WiFiSwitchedOff)
	answerIn       time.Duration
	selMu          sync.Mutex // held from loading selection.json to saving it, so no edit is lost

	mu                 sync.Mutex
	cl                 *jellyfin.Client
	server, user, host string
	lastReq            time.Time
	armed              armed             // Clear Playback Cache's or Sign Out's first press
	sectionsShown      bool              // the last menu reply was sections (before one, the setting): Settings shows the main list's notices
	shuffles           map[string]uint64 // each list's Random order (sort.go)
	albumsAll          *albumsFetch      // every album, being fetched for Random (everyAlbum)
	autoStart          bool              // Sync Favourites: start the sync once its preview is ready
	searchIn           string            // what a typed search searches: the page with a search box asked for last (searchSections)
	windowAt           map[string]int    // a paged section's window, from its last page asked for (sectionCursor)
	gen                int               // bumped by every selection change
	runGen             int               // gen of the preview the last Start Sync ran: a later gen waits for Check Again
	preview            *preview
	showDone           bool // the finished sync's page, until Check Again, a new Start, or a choice made after it ended
	lib                *libJob
	libTaken           int64                       // the library request whose answer was taken last (libPoll)
	libAgain           bool                        // a request was wanted while one awaited its answer, here or in an earlier run (libMore): sent once that comes
	libRest            [2][]string                 // the import and add paths the request on file had no room for (I20)
	libClash           []string                    // playlist files the followed-up answers skipped as clashes (libPoll)
	resolved           map[string][]jellyfin.Song  // selection key -> its songs, as last fetched
	artistAlbums       map[string][]jellyfin.Album // artist id -> its albums, as last fetched
	lists              listCache                   // whole Artists and Playlists lists, between a list's pages
	libCount           [2]int                      // albums, playlists of the Entire Library, as last resolved
	libKnown           bool                        // libCount is set: a check has resolved the Entire Library
	playSeq            int                         // the latest play request; an older one still waiting is dropped
	playMu             sync.Mutex                  // one streamer.start at a time
	queue              queueCache                  // the play queue as last read (playqueue.go)
	art                artState                    // list covers (art.go)
	manMu              sync.Mutex                  // guards man..manSize (manifestErr). Lock order: d.mu, then manMu; never d.mu under manMu
	man                *library.Manifest
	manErr             error // the manifest is there but can't be read: man is empty, not the card's
	manAt              time.Time
	manSize            int64
	wasBusy            bool            // the runner, at the last tick
	noWiFiAt           time.Time       // when a request first found no Wi-Fi; zero while there is (wifi)
	lyricsTried        map[string]bool // songs the lyrics backfill asked the server for, in this run
	rep                reporter        // plays reported to the server (report.go)
	relay              *http.Server    // the firmware player's loopback relay (relay.go); nil when not listening
	relayAt            atomic.Int64    // its last request or data read, since relayEpoch; 0 never: a song streaming keeps the app up (idle)

	bg sync.WaitGroup // the work replies leave running (ping, preview, play, sign-out's stops); tests wait for it
}

// spawn runs f in the background, counted in d.bg.
func (d *daemon) spawn(f func()) {
	d.bg.Add(1)
	go func() { defer d.bg.Done(); f() }()
}

func newDaemon(dir, card, tmp string) *daemon {
	os.MkdirAll(dir, 0o755)
	lg := applog.Open(filepath.Join(dir, "log.txt"), 1<<20)
	creds.Logf = lg.Printf // why a saved sign-in can't be read, on the card
	d := &daemon{dir: dir, card: card, tmp: tmp, log: lg,
		caps:   fw.ReadCaps(filepath.Join(tmp, "q2-addon.caps")),
		state:  &stateKeys{st: &q2.State{Path: filepath.Join(tmp, "q2-jellyfin.state")}},
		netNow: q2.CurrentNetwork,
		free:   freeBytes, localIP: q2.LocalIP, wifiOff: q2.WiFiSwitchedOff, answerIn: answerIn, lyricsTried: map[string]bool{},
		lastReq: time.Now(), resolved: map[string][]jellyfin.Song{}, artistAlbums: map[string][]jellyfin.Album{}}
	d.newClient = func(c jellyfin.Creds) (*jellyfin.Client, error) {
		return jellyfin.New(c, d.homeOnly(c, tlsroots.Client(15*time.Second))) // homenet.go
	}
	d.rep.box = outbox{path: filepath.Join(dir, "outbox.json"), logf: lg.Printf}
	// Q2 Pod keeps a level's allow:/deny:/retry: across an app restart: an earlier run's never
	// matches this run's (httpask.go). Not from the clock: an unset Q2's repeats after a boot.
	d.login.askN, d.login.triedN = rand.IntN(1<<30), rand.IntN(1<<30)
	d.loadServer()
	d.loadEnded()                 // a session the server ended before a restart (session.go)
	d.sectionsShown = d.swipeOn() // until the menu is asked: after a restart Q2 Pod may not ask it (review A7a-P1-8)
	d.runner = syncer.New(card, dir, src{d}, lg)
	d.runner.OnDone = d.syncDone
	d.runner.Free = func() int64 { return d.free(d.card) }
	d.runner.Reserve = func() int64 { return keepFreeBytes(d.settings().KeepFree) }
	d.stream = newStreamer(filepath.Join(tmp, "q2-jellyfin.play"), d.caps, src{d}, d.manifest)
	d.stream.log = lg
	d.stream.quality = func() string { return d.settings().stream() }
	d.stream.reencode = func() bool { return d.settings().reencode() }
	d.stream.moving = d.runner.Moving
	d.stream.started = d.streamStarted
	d.stream.queued = d.nowQueued
	d.stream.hearts = d.hearts
	os.Remove(d.stream.urlsFile()) // its URL queue, after a crash
	// Songs an earlier version fetched to play on Q2 Pod before 1.7.3 (M26).
	ents, _ := os.ReadDir(filepath.Join(dir, "stream"))
	for _, e := range ents {
		os.Remove(filepath.Join(dir, "stream", e.Name()))
	}
	d.state.setHold(false) // the state file, with the version
	d.logCrash()
	if b, err := os.ReadFile(d.libMore()); err == nil && len(b) > 0 {
		d.libAgain = true // before libStart: the first tick may take the answer while it runs
	}
	d.spawn(d.libStart) // a resend reads the manifest: the socket listens at once
	return d
}

// logCrash puts in log.txt what the launcher kept of a run that failed (/tmp/q2-jellyfin.crash:
// its stderr, a panic's trace, and its exit code), so a crash or an OOM kill leaves a trace on the
// card (M43). A long trace keeps its start and the exit line.
func (d *daemon) logCrash() {
	f := filepath.Join(d.tmp, "q2-jellyfin.crash")
	b, err := os.ReadFile(f)
	if err != nil {
		return
	}
	os.Remove(f)
	s := strings.TrimSpace(string(b))
	if len(s) > 4<<10 {
		s = strings.ToValidUTF8(s[:4<<10], "") + "\n…\n" + s[strings.LastIndex(s, "\n")+1:]
	}
	d.log.Printf("the last run failed:\n%s", s)
}

func freeBytes(path string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// client is the signed-in server client, loaded from the card's credentials; nil when signed out.
func (d *daemon) client() *jellyfin.Client {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cl != nil {
		return d.cl
	}
	c, ok := creds.Load(d.dir)
	if !ok {
		return nil
	}
	cl, err := d.newClient(c)
	if err != nil {
		return nil
	}
	cl.Log = d.log
	d.cl, d.server, d.user, d.host = cl, c.Server, c.User, c.Server
	if u, err := url.Parse(c.Server); err == nil && u.Hostname() != "" {
		d.host = u.Hostname()
	}
	tlsroots.SetDateURL(c.Server)
	return cl
}

func (d *daemon) hostName() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.host
}

// signOut forgets the sign-in at once; the sync and stream stop in the background (R27: a reply
// never waits for a download to notice its cancel). The sync is cancelled, not paused: a later
// sign-in, maybe to another server, never resumes this account's plan (M12). Finished songs stay.
// Credentials the card won't let go of change nothing: the next request would load them again.
// The server is told the session ended (best effort); an API key has no session to end.
func (d *daemon) signOut() error {
	if err := creds.Remove(d.dir); err != nil {
		d.log.Printf("sign out: %v", err)
		return err
	}
	os.Remove(d.endedPath()) // a session the server ended before: its account's work goes now too
	d.login.mu.Lock()
	d.login.file, d.login.msg, d.login.ended = "", "", false // Signed in as, or a sign-in file's outcome: the sign-in that ends here
	d.login.mu.Unlock()
	d.mu.Lock()
	old := d.cl
	d.cl = nil
	d.dropPreview()
	d.dropAlbumsFetch()
	d.playSeq++ // a play still waiting for playMu is dropped
	d.mu.Unlock()
	d.dropAccount()
	if old != nil && !old.KeyAuth() {
		d.spawn(func() {
			ctx, cancel := context.WithTimeout(context.Background(), logoutIn)
			defer cancel()
			old.Logout(ctx) // the client logs its request, redacted
		})
	}
	return nil
}

// dropAccount drops the signed-out account's work: its sync is cancelled, and its plays and heart
// presses not sent yet and its play queue go. Sign Out, or another account's sign-in after a
// session the server ended (session.go).
func (d *daemon) dropAccount() {
	d.mu.Lock()
	d.autoStart = false // a Sync Favourites or Hold pressed before never starts the next account's sync
	d.mu.Unlock()
	d.spawn(d.runner.Cancel)
	d.stopReports("") // the account's: another sign-in may be another server's
	d.dropFavs()      // and its heart presses not taken yet
	d.spawn(func() {  // under playMu, so a start already running finishes first and is then stopped
		d.playMu.Lock()
		defer d.playMu.Unlock()
		d.stream.stop()
		os.Remove(d.stream.queueFile()) // the account's: ⋯ shows nothing until the next Play
	})
}

// armed is the first press of an action that asks to be pressed again (Clear Playback Cache, Sign
// Out, Remove songs from an earlier install), and when.
type armed struct {
	op string
	at time.Time
}

// armPage is the page each such action sits on: Q2 Pod asks it again after the toast, so it keeps
// the first press; any other press drops it.
var armPage = map[string]string{"clearcache": "storage", "signout": "account", "dropold": "sync"}

// pressedAgain reports whether op is the second press within armFor; else it arms op for the next,
// when arm.
func (d *daemon) pressedAgain(op string, arm bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	again := d.armed.op == op && time.Since(d.armed.at) < armFor
	d.armed = armed{}
	if !again && arm {
		d.armed = armed{op, time.Now()}
	}
	return again
}

// signOutFailed is Sign Out's reply when the credentials can't be deleted.
const signOutFailed = "Couldn't sign out: the card can't be written"

// src lends the current client to the runner and the streamer, which outlive a sign-in.
type src struct{ d *daemon }

func (s src) MediaURL(id, q string) string {
	if c := s.d.client(); c != nil {
		return c.MediaURL(id, q)
	}
	return ""
}

func (s src) CoverURL(id string) string {
	if c := s.d.client(); c != nil {
		return c.CoverURL(id)
	}
	return ""
}

// Lyrics is the song's lyrics from the server, as LRC (syncer.LyricsSource).
func (s src) Lyrics(ctx context.Context, id string) (string, error) {
	if c := s.d.client(); c != nil {
		return c.Lyrics(ctx, id)
	}
	return "", errSignedOut
}

func (s src) Get(ctx context.Context, u string, from int64) (*http.Response, error) {
	if c := s.d.client(); c != nil {
		return c.Get(ctx, u, from)
	}
	return nil, errSignedOut
}

// manifest is the card's manifest, read again only when the file changed; an empty one when it
// can't be read (manifestErr says so).
func (d *daemon) manifest() *library.Manifest {
	m, _ := d.manifestErr()
	return m
}

// manifestErr is manifest with why it couldn't be read: then nothing is known of what is on the
// card, and the Sync page offers no preview, which would plan the whole selection again (M7).
func (d *daemon) manifestErr() (*library.Manifest, error) {
	p := filepath.Join(d.dir, "manifest.json")
	st, err := os.Stat(p)
	d.manMu.Lock()
	defer d.manMu.Unlock()
	if d.man == nil || err != nil || !st.ModTime().Equal(d.manAt) || st.Size() != d.manSize {
		d.man = nil // the old copy can go while the new one is read
		d.man, d.manErr = library.LoadManifest(p)
		d.manAt, d.manSize = time.Time{}, 0
		if err == nil {
			d.manAt, d.manSize = st.ModTime(), st.Size()
		}
	}
	return d.man, d.manErr
}

func (d *daemon) selPath() string { return filepath.Join(d.dir, "selection.json") }

// selection is selection.json. A quality saved with an item (each had its own up to 0.6) is not
// used: every item syncs at Sync Quality (plan.Compute).
func (d *daemon) selection() (selection.Set, error) { return selection.Load(d.selPath()) }

// saveSelection writes s, every item's quality as Sync Quality (only written, for the file to stay
// what earlier versions read), and the Sync page plans again.
func (d *daemon) saveSelection(s selection.Set) error {
	q := d.settings().def()
	for i := range s.Items {
		s.Items[i].Quality = q
	}
	err := s.Save(d.selPath())
	d.changed()
	return err
}

// changed makes the Sync page plan again after a change to what or how it syncs. The finished
// sync's page gives way to the new preview, but not while a sync runs or is paused: its summary is
// still to come (M38).
func (d *daemon) changed() {
	st := d.runner.Snapshot().State
	d.mu.Lock()
	d.gen++
	if st != "running" && st != "paused" {
		d.showDone = false
	}
	d.mu.Unlock()
}

// resetSelection puts a damaged selection.json aside as selection.json.bad, so the user can start
// again on the Q2 (M21).
func (d *daemon) resetSelection() q2spot.Reply {
	if err := os.Rename(d.selPath(), d.selPath()+".bad"); err != nil && !errors.Is(err, os.ErrNotExist) {
		d.log.Printf("selection: %v", err)
		return q2spot.Fail(q2spot.Error, "Couldn't reset the selection")
	}
	d.changed()
	return q2spot.Reply{Message: "Selection reset"}
}

// damagedSelection is a page when selection.json can't be read (M21).
func damagedSelection() q2spot.Reply {
	return q2spot.Reply{Rows: []q2spot.Row{info("Selection file is damaged"), act("resetsel", "Reset Selection", "")}}
}

const selDamaged = "Selection file is damaged: reset it in On This Q2"

// settings is settings.json, the defaults when it is missing or damaged. The Sync preview and
// Report Plays read settingsErr instead: a damaged file would plan the card at Original, and turn
// Report Plays back on.
func (d *daemon) settings() settings {
	s, _ := d.settingsErr()
	return s
}

// errSyncQuality is a Sync Quality the app doesn't know, typed into settings.json by hand. Taken as
// Original, the next sync would replace every Opus song, so the file counts as damaged; the other
// settings are still read. (An unknown Streaming Quality replaces nothing: it streams at Original.)
var errSyncQuality = errors.New("Unknown Sync Quality: choose one in Quality and Storage")

// settingsErr is settings and why settings.json can't be read. A Windows editor's UTF-8 BOM reads
// as the file without it (review A5-P1-1).
func (d *daemon) settingsErr() (settings, error) {
	var s settings
	b, err := os.ReadFile(filepath.Join(d.dir, "settings.json"))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err == nil {
		err = json.Unmarshal(bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF}), &s)
	}
	if err == nil && !quality.Known(s.DefaultQuality) {
		err = errSyncQuality
	}
	return s, err
}

// settingsDamaged answers the Sync preview and a setting's press while settings.json can't be read.
// Only Restore Default Settings or a Sync Quality writes the file again: any other press would save
// the defaults over it, and the next sync would replace every Opus song at Original (review A5-P2-2).
const settingsDamaged = "Settings file is damaged: restore it in Settings"

// damagedMsg is what a refused press says for settingsErr's err: a Sync Quality chosen puts an
// unknown one right and keeps the other settings, which a restore would reset.
func damagedMsg(err error) string {
	if err == errSyncQuality {
		return err.Error()
	}
	return settingsDamaged
}

// errSettingsDamaged is the Sync preview's error then, so its page offers the restore.
var errSettingsDamaged = errors.New(settingsDamaged)

// freshSettings is a new settings.json in place of a damaged one: the defaults, but Report Plays
// Off, as the damaged file read (C27): nothing goes to the server that the user may have turned off.
func freshSettings() settings { return settings{ReportPlays: "off"} }

// restoreRow offers Restore Default Settings while settings.json can't be read. Its subtitle says
// what the defaults change that the user would see: Sync Quality goes back to Original, so the next
// preview may replace songs (review 1207 P1-9). (The words were the row's Context before, never shown.)
func restoreRow() q2spot.Row {
	return q2spot.Row{Kind: "action", URI: "restoresettings", Title: "Restore Default Settings",
		Subtitle: "Report Plays stays Off · Sync Quality back to Original"}
}

// restoreSettings keeps a damaged settings.json as settings.json.bad and writes freshSettings, so
// the user can start again on the Q2 (C27 follow-up), as Reset Selection does for selection.json.
// settingsMu is held. The damaged file is copied, not moved, and the new one renamed over it, so
// settings.json is always one or the other, both read as Off. With none, even for a moment, the
// defaults read, Report Plays On: reportsOn takes no lock, so a play could go out, and a power cut
// there would leave it On (C27, review 1207 P1-6, P2-2). A failure leaves settings.json as it was.
// One that can't be read at all (an I/O error from bad FAT clusters, or a directory) can't be
// copied, and every press would fail while the row stays: it is moved aside instead (P3-1).
func (d *daemon) restoreSettings() q2spot.Reply {
	if _, err := d.settingsErr(); err == nil {
		return q2spot.Reply{Message: "Settings can be read: nothing to restore"}
	}
	f := filepath.Join(d.dir, "settings.json")
	b, err := os.ReadFile(f)
	if err == nil {
		os.RemoveAll(f + ".bad") // an earlier restore's, maybe a directory moved aside (swapSettings), which no rename replaces (P4-1)
		err = q2.WriteFile(f+".bad", b)
		if err == nil {
			err = d.saveSettings(freshSettings())
		}
	} else {
		d.log.Printf("settings: %v: moving it aside", err)
		err = d.swapSettings(f)
	}
	if err != nil {
		d.log.Printf("settings: %v", err)
		return q2spot.Fail(q2spot.Error, "Couldn't restore the settings")
	}
	d.log.Printf("settings: settings.json was damaged: kept as settings.json.bad, defaults written, Report Plays Off")
	d.changed()
	return q2spot.Reply{Message: "Default settings restored · Report Plays is Off"}
}

// swapSettings puts freshSettings in place of a settings.json that can't be read, kept as
// settings.json.bad. The fresh file is written first as settings.json.new, so a card that can't
// take it moves nothing; only between the two renames is there no settings.json, the defaults
// reading Report Plays On for that moment. If the second rename fails the damaged one goes back
// (Off again). If that fails too the card is past saving here: there is no settings.json, so
// Settings shows the defaults, Report Plays On, for the user to see and turn off; the log says so.
func (d *daemon) swapSettings(f string) error {
	b, _ := json.Marshal(freshSettings())
	if err := q2.WriteFile(f+".new", b); err != nil {
		return err
	}
	os.RemoveAll(f + ".bad") // the last restore's: a rename can't replace a directory
	err := os.Rename(f, f+".bad")
	if err == nil {
		if err = os.Rename(f+".new", f); err != nil {
			if berr := os.Rename(f+".bad", f); berr != nil {
				d.log.Printf("settings: settings.json.bad not put back, Report Plays reads On: %v", berr)
			}
		}
	}
	os.Remove(f + ".new")
	return err
}

func (d *daemon) saveSettings(s settings) error {
	b, _ := json.Marshal(s)
	return q2.WriteFile(filepath.Join(d.dir, "settings.json"), b)
}

// tick keeps the state file's hold=1 while files move (a sync) or a Quick Connect code waits for
// approval, and takes the firmware's answer to a library request as soon as it comes.
// A run's end, however it ends (done, paused, stopped), counts as activity: its page stays as long
// as after a press (I15, review G3 Minor 8).
func (d *daemon) tick() {
	busy := d.runner.Busy()
	d.mu.Lock()
	if d.wasBusy && !busy {
		d.lastReq = time.Now()
	}
	d.wasBusy = busy
	d.mu.Unlock()
	d.state.setHold(busy || d.qcWaiting())
	d.takeFavs(time.Now()) // fav.go: before reportTick, which then sends them
	d.nowTick(time.Now())  // now.go: a URL queue's songs, as Q2 Pod tells them
	d.reportTick(time.Now())
	d.mu.Lock()
	d.libPoll()
	d.mu.Unlock()
}

// idle is whether the app may exit: no request for idleAfter (the end of a sync counts as one, and
// so does a request to the relay or data it reads), no sync, and its URL queue not played
// for idleAfter (now.go). A library request awaiting its answer doesn't keep it (I15): the firmware
// holds one while anything plays, and a running app keeps Smart Wi-Fi's radio on. The firmware
// answers with the app gone too, and the next run takes that answer, or sends a request lost before
// it ran again (libStart). A lost answer (the Q2 turned off first: /tmp is RAM) leaves its adds
// unrecorded: the next request adds them again, and one the firmware had added is taken for a
// playlist the user made ("exists"), so it comes a second time as "<name> (Jellyfin)". A playlist
// the user made is never replaced.
func (d *daemon) idle(now time.Time) bool {
	d.mu.Lock()
	last, wasBusy := d.lastReq, d.wasBusy // busy at the last tick: the next one counts its end
	d.mu.Unlock()
	return now.Sub(last) >= idleAfter && !wasBusy && !d.runner.Busy() && !d.qcWaiting() &&
		d.relayIdle(now) && !d.nowKeeps(now) // now.go: its URL queue playing, streamed through the relay
}

// relayIdle is whether the relay moved nothing for idleAfter (relay.go).
func (d *daemon) relayIdle(now time.Time) bool {
	at := d.relayAt.Load()
	return at == 0 || now.Sub(relayEpoch)-time.Duration(at) >= idleAfter
}

// close ends what the app runs before it exits; a sync paused here resumes at the next Sync.
func (d *daemon) close(sock string) {
	d.cancelQC()
	d.stream.stop()
	d.runner.Pause()
	if d.relay != nil {
		d.relay.Close()
	}
	d.state.remove()
	os.Remove(sock)
}

// serve answers Q2SPOT/1 on sock, and exits 0 once idle. It ticks every second while something
// is under way (a sync, Quick Connect, a library request waiting for its answer), else
// every 5 s, so an idle app wakes the CPU a fifth as often (audit B12).
func (d *daemon) serve(sock string) error {
	go func() {
		for {
			wait := tickIdle
			if d.urgent() {
				wait = time.Second
			}
			time.Sleep(wait)
			d.tick()
			if d.idle(time.Now()) {
				d.log.Printf("idle, exiting")
				d.close(sock)
				os.Exit(0)
			}
		}
	}()
	return q2spot.Serve(sock, d.device)
}

// tickIdle is how often an app with nothing under way ticks.
const tickIdle = 5 * time.Second

// urgent is whether the tick should come every second: a sync, a Quick Connect code or a
// library request waiting for the firmware's answer.
func (d *daemon) urgent() bool {
	d.mu.Lock()
	lib := d.libWaiting(time.Now())
	d.mu.Unlock()
	return lib || d.runner.Busy() || d.qcWaiting()
}
