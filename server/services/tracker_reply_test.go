package services

import (
	"bytes"
	"testing"

	"github.com/anacrolix/torrent/bencode"
	httpTracker "github.com/anacrolix/torrent/tracker/http"
)

// The torrent client decodes a tracker's reply in its announce goroutine, where
// a panic ends the process, and any magnet or .torrent can name the tracker. A
// malformed peer entry must be skipped and its valid neighbours kept; this
// checks the pinned torrent fork does (upstream anacrolix/torrent d78e8d7c).
func TestTrackerReplyMalformedPeerSkipped(t *testing.T) {
	reply, err := bencode.Marshal(map[string]any{"interval": 1800, "peers": []any{
		map[string]any{},
		map[string]any{"ip": "127.0.0.1", "port": 6881},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var r httpTracker.HttpResponse
	if err := bencode.NewDecoder(bytes.NewReader(reply)).Decode(&r); err != nil {
		t.Fatal(err)
	}
	if len(r.Peers.List) != 1 || r.Peers.List[0].Port != 6881 {
		t.Fatalf("peers = %v, want only the valid one", r.Peers.List)
	}
}
