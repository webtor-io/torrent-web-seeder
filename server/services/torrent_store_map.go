package services

import (
	"bytes"
	"context"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/metainfo"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
	"github.com/webtor-io/lazymap"
	ts "github.com/webtor-io/torrent-store/proto"
)

type TorrentStoreMap struct {
	lazymap.LazyMap[*metainfo.MetaInfo]
	ts *TorrentStore
}

func NewTorrentStoreMap(ts *TorrentStore) *TorrentStoreMap {
	return &TorrentStoreMap{
		ts: ts,
		LazyMap: lazymap.New[*metainfo.MetaInfo](&lazymap.Config{
			Capacity: 1000,
			// TTL bounds metadata staleness when torrent-store mutates
			// trackers after first pull (e.g. announce-list merge from a
			// re-uploaded .torrent). Pull is cheap; torrent-store has its
			// own pullm cache, so this just hits an in-cluster gRPC.
			Expire: 5 * time.Minute,
		}),
	}
}

func (s *TorrentStoreMap) get(h string) (*metainfo.MetaInfo, error) {
	c, err := s.ts.Get()
	if err != nil {
		return nil, errors.Wrap(err, "failed to get torrent store client")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	// Internal: this cache is shared by every viewer of the hash and the proxy
	// has decided each viewer's access already; the store's per-caller check
	// is for the services that face users.
	r, err := c.Pull(ctx, &ts.PullRequest{InfoHash: h, Caller: &ts.Caller{Internal: true}})
	if err != nil {
		return nil, errors.Wrap(err, "failed to pull torrent from the torrent store")
	}
	mi, err := parseStoredTorrent(r.Torrent)
	if err != nil {
		return nil, errors.Wrap(err, "failed to parse torrent")
	}
	log.Info("torrent pulled successfully")
	return mi, nil
}

// parseStoredTorrent decodes a torrent from the store and checks its info as
// the client does when it adds one. The cold stats, the file index and the
// file counts use the info without the client, and the store keeps whatever was
// uploaded: a short info can claim a piece count or paths that take the whole
// process down.
func parseStoredTorrent(b []byte) (*metainfo.MetaInfo, error) {
	mi, err := metainfo.Load(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	info, err := mi.UnmarshalInfo()
	if err != nil {
		return nil, err
	}
	if err = torrent.ValidateInfo(&info); err != nil {
		return nil, err
	}
	if info.PieceLength == 0 {
		// Valid for an empty torrent, but the storage divides by it.
		return nil, errors.New("zero piece length")
	}
	return mi, nil
}

func (s *TorrentStoreMap) Get(h string) (*metainfo.MetaInfo, error) {
	return s.LazyMap.Get(h, func() (*metainfo.MetaInfo, error) {
		return s.get(h)
	})
}
