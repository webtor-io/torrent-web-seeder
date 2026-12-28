package services

import (
	"strings"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"
)

// The seeder's Pull cache is shared by every viewer of a hash and thp has
// decided access to it already, so the seeder asks as an internal caller; the
// store refuses one that says nothing.
func TestTorrentStoreMap_PullsAsInternal(t *testing.T) {
	_, mi := privatePayload(t, "http://tracker.invalid/announce?passkey="+keyStored)
	h := mi.HashInfoBytes().HexString()
	f := &storeFake{torrents: map[string][]byte{h: torrentBytes(t, mi)}}
	if _, err := NewTorrentStoreMap(f.store()).Get(h); err != nil {
		t.Fatal(err)
	}
	reqs := f.pullRequests()
	if len(reqs) != 1 {
		t.Fatalf("pulls = %d, want 1", len(reqs))
	}
	if c := reqs[0].GetCaller(); c == nil || !c.GetInternal() || c.GetUid() != "" {
		t.Fatalf("Pull caller = %v, want {internal: true}", c)
	}
}

// Each of these used to take the process down, or gigabytes of memory, on the
// first request that needed the info.
func TestParseStoredTorrentRejectsMalformed(t *testing.T) {
	root := strings.Repeat("r", 32)
	v2 := func(length int64, root string) metainfo.Info {
		return metainfo.Info{
			Name:        "x",
			MetaVersion: 2,
			PieceLength: 1 << 14,
			FileTree: metainfo.FileTree{Dir: map[string]metainfo.FileTree{
				"x": {File: metainfo.FileTreeFile{Length: length, PiecesRoot: root}},
			}},
		}
	}
	shortHybrid := v2(200, root)
	shortHybrid.Length = 100
	shortHybrid.Pieces = make([]byte, 20)
	for name, tc := range map[string]struct {
		info metainfo.Info
		ok   bool
	}{
		"valid v2":             {v2(1<<20, root), true},
		"valid v1":             {metainfo.Info{Name: "x", PieceLength: 1 << 14, Length: 1, Pieces: make([]byte, 20)}, true},
		"short pieces root":    {v2(1, "short"), false},
		"more pieces than fit": {v2(1<<62, root), false},
		"v1 shorter than v2":   {shortHybrid, false},
		"zero piece length":    {metainfo.Info{Name: "x"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := bencode.MustMarshal(metainfo.MetaInfo{InfoBytes: bencode.MustMarshal(&tc.info)})
			mi, err := parseStoredTorrent(b)
			if (err == nil) != tc.ok || (mi != nil) != tc.ok {
				t.Fatalf("err = %v, want ok = %v", err, tc.ok)
			}
		})
	}
}
