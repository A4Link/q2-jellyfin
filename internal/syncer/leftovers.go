package syncer

import (
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/A4Link/q2-jellyfin/internal/library"
	"github.com/A4Link/q2-jellyfin/internal/plan"
	"github.com/A4Link/q2-jellyfin/internal/q2"
)

// Leftovers lists the song files under <root>/Jellyfin/ that m doesn't record: an earlier
// install's, after a reinstall deleted .jellyfin/ (a sync takes back those it syncs again,
// adopt). Only what a sync writes counts: a file of a format the Q2 plays, at
// Jellyfin/<artist>/<album>/<file> (library.SongPath). Never listed: a file m records, is to
// delete (Stale) or is moving to (Moving), and one p (the preview, nil for none) writes, adopts or
// renames onto. Their .part, .lrc and cover.jpg files aren't songs: dropParts deletes the first,
// and the others go with their song (RemoveLeftovers).
func Leftovers(root string, m *library.Manifest, p *plan.Plan) []string {
	known := map[string]bool{} // lower case: the card is FAT/exFAT
	for _, e := range m.Songs {
		known[strings.ToLower(e.Path)] = true
		if e.Moving != "" {
			known[strings.ToLower(e.Moving)] = true
		}
	}
	for _, f := range m.Stale {
		known[strings.ToLower(f)] = true
	}
	if p != nil {
		for _, ws := range [][]plan.Want{p.Add, p.Replace} {
			for _, w := range ws {
				known[strings.ToLower(w.Path)] = true
			}
		}
		for _, mv := range p.Rename {
			known[strings.ToLower(mv.To)] = true
		}
	}
	top := filepath.Join(root, "Jellyfin")
	var out []string
	filepath.WalkDir(top, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(top, path)
		depth := strings.Count(rel, string(filepath.Separator))
		if d.IsDir() {
			if depth >= 2 { // inside an album folder: nothing there is a song's
				return filepath.SkipDir
			}
			return nil
		}
		if depth == 2 && d.Type().IsRegular() && library.Playable(strings.TrimPrefix(filepath.Ext(path), ".")) &&
			!known[strings.ToLower(path)] {
			out = append(out, path)
		}
		return nil
	})
	return out
}

// RemoveLeftovers deletes Leftovers(p) through the guard, each with its .lrc, and cover.jpg with
// an album folder's last song, pruning the folders left empty (remove), and returns how many it
// deleted. The manifest is read under the runner's lock, so no sync runs meanwhile; ErrBusy while
// one runs or is paused (its songs may be part-way there).
func (r *Runner) RemoveLeftovers(p *plan.Plan) (int, error) {
	if !r.CardMounted() { // the mount point's own empty folder would list nothing anyway
		return 0, q2.ErrNoCard
	}
	r.mu.Lock()
	paused := r.stat.State == "paused"
	r.mu.Unlock()
	if paused {
		return 0, ErrBusy
	}
	n := 0
	err := r.edit(true, func(m *library.Manifest) (bool, error) {
		// A leftover's .lrc stays when a recorded or planned song has the same base name (an old
		// Song.opus beside the new Song.flac): lyrics come only with a download (review 1207 P1-7).
		// Lower case: the card is FAT/exFAT.
		shared := map[string]bool{}
		for _, e := range m.Songs {
			shared[strings.ToLower(library.LyricsPath(e.Path))] = true
		}
		if p != nil {
			for _, ws := range [][]plan.Want{p.Add, p.Replace} {
				for _, w := range ws {
					shared[strings.ToLower(library.LyricsPath(w.Path))] = true
				}
			}
			for _, mv := range p.Rename {
				shared[strings.ToLower(library.LyricsPath(mv.To))] = true
			}
		}
		for _, f := range Leftovers(r.root, m, p) {
			if err := r.remove(f, !shared[strings.ToLower(library.LyricsPath(f))]); err != nil {
				r.logf("sync: remove %s: %v", f, err)
				continue
			}
			n++
		}
		return false, nil
	})
	if n > 0 {
		r.logf("sync: removed %d songs an earlier install left", n)
	}
	return n, err
}
