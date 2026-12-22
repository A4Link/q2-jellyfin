package library

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/A4Link/q2-jellyfin/internal/q2"
)

// Entry is one synced song. Meta is MetaKey at sync time; Items are the selection keys holding it.
// Size is the bytes on the card; SrcSize, for an original, the server's size of the file it came
// from (0 when unknown: synced before it was kept), so a re-rip is noticed.
type Entry struct {
	ID, Path, Quality string
	Size              int64
	SrcSize           int64 `json:",omitempty"`
	Items             []string
	Meta              string
	// Moving is where a rename under way is taking the file, saved before it moves (LoadManifest
	// settles it): a crash or the card going part-way never leaves a moved file unrecorded.
	Moving string `json:",omitempty"`
}

// Manifest is what the app has put on the card. Playlists maps a playlist name to the absolute
// path of the .m3u written for it, the only playlist files the app may overwrite or delete.
type Manifest struct {
	Songs     map[string]*Entry
	Playlists map[string]string
	// PlaylistsStale: the recorded .m3u files hold old paths (after a folder migration), so the next
	// sync rewrites every one even when no song changes. The syncer clears it.
	PlaylistsStale bool `json:",omitempty"`
	// Imported holds the playlist files the firmware confirmed importing (R35): the Q2 playlist of
	// that name is the app's, so later requests replace it ("import"); any other file is sent as
	// "add", which never touches a playlist the user made. A file leaves here when the sync removes
	// it: its playlist stays on the Q2, but the user may delete it and make their own of that name,
	// so the playlist added back to Sync goes as "add" again.
	Imported map[string]bool
	// PlaylistSums holds, per playlist name, the PlaylistSum of the song paths last written for it:
	// a playlist whose songs or order changed is written again though no song moves (I10).
	PlaylistSums map[string]string `json:",omitempty"`
	// SyncedAt is when a sync last ran to its end: the file is saved by previews and imports too,
	// so its time says nothing of a sync (audit 2026-11-10 #10). Zero before the first, or in an
	// older build's file.
	SyncedAt time.Time
	// Synced holds the selection keys of the items the card holds whole, empty ones included, as the
	// last sync to its end (or a preview with nothing to do) left them; Unfinished says a run since
	// started and didn't get every song it planned (stopped, or songs failed). A run starting takes
	// out the items it fetches for. After a restart nothing is fetched, and Browse reads an item's
	// songs from the card's records: these tell an empty playlist from one never synced (C39), and,
	// with Unfinished, a part-synced album from a whole one (C38). An older file has neither: its
	// records are taken as whole, as before.
	Synced     []string `json:",omitempty"`
	Unfinished bool     `json:",omitempty"`
	// Stale holds replaced songs' old files and removed songs' files, no longer in Songs: the sync
	// deletes them after the save that drops their songs, and a stop leaves the rest for the next sync (I4).
	Stale []string `json:",omitempty"`
}

// LoadManifest reads path; a missing file is an empty manifest.
func LoadManifest(path string) (*Manifest, error) {
	m := &Manifest{Songs: map[string]*Entry{}}
	f, err := os.Open(path)
	if err == nil {
		if err = m.read(f); err == io.EOF { // a cut or empty file, as Unmarshal's error says it
			err = io.ErrUnexpectedEOF
		}
		f.Close()
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if m.Songs == nil {
		m.Songs = map[string]*Entry{}
	}
	if m.Playlists == nil {
		m.Playlists = map[string]string{}
	}
	if m.PlaylistSums == nil {
		m.PlaylistSums = map[string]string{}
	}
	if m.Imported == nil { // an older manifest: its playlists were imported by name-replacing requests
		m.Imported = map[string]bool{}
		for _, f := range m.Playlists {
			m.Imported[f] = true
		}
	}
	if err == nil {
		settleMoves(m)
	}
	return m, err
}

// read decodes r as write encodes it, a song at a time: the whole file beside its decoded copy
// would hold a big manifest twice.
func (m *Manifest) read(r io.Reader) error {
	dec := json.NewDecoder(bufio.NewReaderSize(r, 64<<10))
	if t, err := dec.Token(); err != nil {
		return err
	} else if t != json.Delim('{') {
		return errors.New("manifest: not a JSON object")
	}
	rest := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		if k, _ := t.(string); k != "Songs" {
			var v json.RawMessage
			if err := dec.Decode(&v); err != nil {
				return err
			}
			rest[k] = v
			continue
		}
		if t, err = dec.Token(); err != nil {
			return err
		} else if t == nil { // "Songs":null
			continue
		} else if t != json.Delim('{') {
			return errors.New("manifest: Songs is not a JSON object")
		}
		names := map[string]string{} // one copy of each quality and item name, which many songs share
		name := func(s string) string {
			if n, ok := names[s]; ok {
				return n
			}
			names[s] = s
			return s
		}
		for dec.More() {
			t, err := dec.Token()
			if err != nil {
				return err
			}
			id, _ := t.(string)
			e := &Entry{}
			if err := dec.Decode(e); err != nil {
				return err
			}
			if e.ID == id {
				e.ID = id // the key's copy, not a second one
			}
			e.Quality = name(e.Quality)
			for i, k := range e.Items {
				e.Items[i] = name(k)
			}
			m.Songs[id] = e
		}
		if _, err := dec.Token(); err != nil { // the Songs object's }
			return err
		}
	}
	if _, err := dec.Token(); err != nil { // the closing }: More is false at the end of a cut file too
		return err
	}
	b, err := json.Marshal(rest) // the rest is small: decode it as before
	if err != nil {
		return err
	}
	return json.Unmarshal(b, m)
}

// settleMoves records each cut rename's song where its file is: at Moving when it moved (Path
// gone, or taken by the song moved into it), else at Path. With neither there (the card away, or
// deleted by hand) the entry stays as it is.
func settleMoves(m *Manifest) {
	targets := map[string]bool{}
	for _, e := range m.Songs {
		if e.Moving != "" {
			targets[e.Moving] = true
		}
	}
	for _, e := range m.Songs {
		if e.Moving == "" {
			continue
		}
		_, perr := os.Lstat(e.Path)
		if _, err := os.Lstat(e.Moving); err == nil && (perr != nil || targets[e.Path]) {
			e.Path = e.Moving
		} else if perr != nil {
			continue
		}
		e.Moving = ""
	}
}

// MovePlaylist renames the .m3u recorded for playlist name to to, a free file directly in
// <root>/_explaylist_data/, and records it there.
func (m *Manifest) MovePlaylist(root, name, to string) error {
	from, ok := m.Playlists[name]
	if !ok {
		return errors.New("no playlist file recorded for " + name)
	}
	if err := checkOwned(root, from, m); err != nil {
		return err
	}
	if !ValidPlaylistFile(root, to) {
		return errors.New("refusing playlist path: " + to)
	}
	if _, err := os.Lstat(to); err == nil {
		return errors.New("already exists: " + to)
	}
	if err := os.Rename(from, to); err != nil {
		return err
	}
	m.Playlists[name] = to
	return nil
}

// Save writes the manifest atomically to path, in the app's own folder (.jellyfin/ or
// .q2/apps/jellyfin/): a path of the app's, never one from the server, so not through Owned.
func (m *Manifest) Save(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return q2.WriteWith(path, func(w io.Writer) error { return m.write(w) })
}

// write streams m as JSON a song at a time: one encoding of a big manifest would hold it whole.
func (m *Manifest) write(w io.Writer) error {
	const head = `{"Songs":null,`
	rest := *m
	rest.Songs = nil
	r, err := json.Marshal(&rest)
	if err != nil {
		return err
	}
	if !bytes.HasPrefix(r, []byte(head)) {
		return errors.New("manifest: unexpected encoding")
	}
	b := bufio.NewWriterSize(w, 64<<10)
	enc := json.NewEncoder(b) // straight into b: no copy of each song (each value ends in a newline)
	b.WriteString(`{"Songs":{`)
	sep := ""
	for id, e := range m.Songs {
		b.WriteString(sep)
		enc.Encode(id) // a string always encodes
		b.WriteByte(':')
		if err := enc.Encode(e); err != nil { // the card's error, once: not after every song
			return err
		}
		sep = ","
	}
	b.WriteString("},")
	b.Write(r[len(head):])
	return b.Flush()
}
