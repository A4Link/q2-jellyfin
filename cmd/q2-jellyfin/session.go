package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/A4Link/q2-jellyfin/internal/creds"
	"github.com/A4Link/q2-jellyfin/internal/jellyfin"
	"github.com/A4Link/q2-jellyfin/internal/q2"
	"github.com/A4Link/q2-jellyfin/internal/q2spot"
	"github.com/A4Link/q2-jellyfin/internal/syncer"
)

// A session the server ended (its admin signed the Q2 out, deleted the device, or the session
// expired): every request then answers 401 and only a new sign-in helps. Once a 401 to the saved
// sign-in is confirmed with one more request (Ping), the app forgets the token and answers with the
// sign-in page in place of the page asked for: Q2 Pod has no reply that returns an app to its first
// page. Unlike Sign Out, the account's plays and hearts waiting to be sent and its paused sync are
// kept: signing in again as the same user on the same server sends them and resumes the sync; any
// other sign-in drops them first, as Sign Out would have. Which account it was is kept on the card
// (endedFile), so a restart in between doesn't send them to another account.

const endedFile = "session-ended.json"

const (
	endedTitle = "Your session ended on the server"
	endedNote  = "Sign in again: plays, hearts and the sync are kept"
	endedToast = "Session ended on the server. Sign in again"
)

// actionOps are the signed-in requests whose reply is a toast, not a page: every action row
// answered after reply's sign-in check (TestSignedOutActionsToast reads them from the code). Now
// Playing's ⋯ (npqueue) still lists the play queue after a session end, so npplay is pressed then.
var actionOps = map[string]bool{"toggle": true, "play": true, "npplay": true, "syncfav": true, "hold": true,
	"signout": true, "start": true, "pause": true, "resume": true, "cancel": true, "retry": true, "check": true,
	"dropold": true}

// endedAccount is the account whose session the server ended: no token, nothing secret.
type endedAccount struct {
	Server, User, UserID string
}

func (d *daemon) endedPath() string { return filepath.Join(d.dir, endedFile) }

// signedOutReply is a page asked for while signed out: the sign-in page in its place, live, so it
// turns into the page asked for once signed in. An action is a toast.
func (d *daemon) signedOutReply(op string) q2spot.Reply {
	if actionOps[op] {
		msg := "Sign in first"
		if d.sessionWasEnded() {
			msg = endedToast
		}
		return q2spot.Fail(q2spot.Login, msg)
	}
	return q2spot.Reply{Message: "refresh", Rows: d.signedOutRows()}
}

func (d *daemon) sessionWasEnded() bool {
	d.login.mu.Lock()
	defer d.login.mu.Unlock()
	return d.login.ended
}

// sessionGone checks, after a request, whether the server's last answer refused the saved sign-in,
// and if so asks once more (Ping) within the request's time, and signs out when that is refused too:
// a proxy's or one list's 401 alone signs nobody out. It reports whether the session ended.
func (d *daemon) sessionGone(start time.Time) bool {
	d.mu.Lock()
	cl := d.cl
	d.mu.Unlock()
	if cl == nil {
		return false
	}
	if _, err := cl.Last(); !jellyfin.TokenRefused(err) {
		return false
	}
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(d.answerIn*7/8))
	defer cancel()
	if err := cl.Ping(ctx); !jellyfin.TokenRefused(err) {
		return false // taken after all, or no answer: the next request asks again
	}
	return d.sessionEnded(cl)
}

// sessionEnded forgets the sign-in cl was made from, keeping the account's waiting work for the same
// account's next sign-in (endedSignIn). It reports whether the app is now signed out.
func (d *daemon) sessionEnded(cl *jellyfin.Client) bool {
	c, ok := creds.Load(d.dir)
	d.mu.Lock()
	same := d.cl == cl
	d.mu.Unlock()
	if !same || !ok { // signed out or in again meanwhile
		return d.client() == nil
	}
	b, _ := json.Marshal(endedAccount{Server: c.Server, User: c.User, UserID: c.UserID})
	if err := q2.WriteFile(d.endedPath(), b); err != nil {
		d.log.Printf("session ended: %v: signing out", err) // which account it was can't be kept: as Sign Out
		return d.signOut() == nil
	}
	if err := creds.Remove(d.dir); err != nil {
		d.log.Printf("session ended: sign out: %v", err)
		os.Remove(d.endedPath())
		return false
	}
	d.log.Printf("session ended: the server refused the sign-in (401): signed out, the account's plays, hearts and sync kept")
	d.mu.Lock()
	if d.cl == cl {
		d.cl = nil
	}
	d.dropPreview()
	d.dropAlbumsFetch()
	d.playSeq++ // a play still waiting for playMu is dropped
	d.mu.Unlock()
	d.login.mu.Lock()
	d.login.file, d.login.msg, d.login.ended = "", "", true
	d.login.server = cmp.Or(d.login.server, c.Server)
	d.login.user = c.User // the password page's user name
	d.login.mu.Unlock()
	return true
}

// loadEnded, at start, reads whether the server ended the last session; its server is the sign-in
// page's when none is saved (a sign-in from before the server was kept on its own).
func (d *daemon) loadEnded() {
	b, err := os.ReadFile(d.endedPath())
	if err != nil {
		return
	}
	var e endedAccount
	json.Unmarshal(b, &e)
	d.login.mu.Lock()
	d.login.ended = true
	d.login.server = cmp.Or(d.login.server, e.Server)
	d.login.user = cmp.Or(d.login.user, e.User)
	d.login.mu.Unlock()
}

// endedSignIn is a sign-in after the server ended a session: the same account (user id and server)
// keeps the plays, hearts and sync waiting and resumes a sync paused for the account (its own 401,
// or a song asked for after the session ended: syncer.ErrSignedOut); any other account
// gets none of them. It reports whether it kept the same account's work.
func (d *daemon) endedSignIn(c jellyfin.Creds) bool {
	b, err := os.ReadFile(d.endedPath())
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	var e endedAccount
	same := err == nil && json.Unmarshal(b, &e) == nil && e.UserID != "" && e.UserID == c.UserID &&
		shownServer(e.Server) == shownServer(c.Server)
	if same {
		if s := d.runner.Snapshot(); s.State == "paused" && errors.Is(s.Err, syncer.ErrRefused) {
			d.spawn(d.runner.Resume)
		}
	} else {
		d.log.Printf("session ended: another account signed in: the last one's plays, hearts and sync dropped")
		d.dropAccount()
	}
	os.Remove(d.endedPath())
	d.login.mu.Lock()
	d.login.ended = false
	d.login.mu.Unlock()
	return same
}
