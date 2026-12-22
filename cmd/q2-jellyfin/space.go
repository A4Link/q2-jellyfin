package main

import (
	"errors"

	"github.com/A4Link/q2-jellyfin/internal/q2spot"
	"github.com/A4Link/q2-jellyfin/internal/syncer"
)

// Space to Keep Free (Settings): a sync stops before a download would leave the card with less than
// this, rather than filling it (syncer.Runner.Reserve). The Q2 needs room of its own: its library
// database, playlists, a firmware update.

// keepFree are the choices, in Settings' order: the setting's value, its bytes (decimal, 512 MB =
// 512,000,000, as size() shows sizes, so the setting and the Sync page's messages read the same)
// and its name.
var keepFree = []struct {
	v     string
	bytes int64
	name  string
}{{"256M", 256e6, "256 MB"}, {"512M", 512e6, "512 MB"}, {"1G", 1e9, "1 GB"}, {"2G", 2e9, "2 GB"}}

const defaultKeepFree = "512M"

// keepFreeAt is v's place in keepFree; the default's for "" or a value no build writes.
func keepFreeAt(v string) int {
	for i, k := range keepFree {
		if k.v == v {
			return i
		}
	}
	return keepFreeAt(defaultKeepFree)
}

func keepFreeBytes(v string) int64 { return keepFree[keepFreeAt(v)].bytes }

func keepFreeName(v string) string { return keepFree[keepFreeAt(v)].name }

func nextKeepFree(v string) string { return keepFree[(keepFreeAt(v)+1)%len(keepFree)].v }

// spaceRows say why a run stopped at Space to Keep Free, and what to do; nil for any other stop.
func spaceRows(err error) []q2spot.Row {
	var sl *syncer.SpaceLowError
	if !errors.As(err, &sl) {
		return nil
	}
	free := q2spot.Row{Kind: "info", Title: size(sl.Left) + " free · keeping " + size(sl.Reserve) + " free"}
	if sl.Next > 0 { // 0 when the server gave no size
		free.Subtitle = "The next song needs " + size(sl.Next)
	}
	rows := []q2spot.Row{info("Paused: the card is nearly full"), free, info("Songs synced so far are on the card")}
	if sl.Held && sl.Retry { // a shared failure (a lost connection): the next run tries again
		return append(rows, info("Songs failed, so nothing was removed"), info("Resume to try them again"))
	}
	if sl.Held { // songs' own failures, outside Entire Library (re-audit 2026-11-10 #3)
		return append(rows, info("Songs failed, so nothing was removed"), info("Resume, or take them out of Sync"))
	}
	return append(rows, info("Free some space or sync less, then Resume"))
}
