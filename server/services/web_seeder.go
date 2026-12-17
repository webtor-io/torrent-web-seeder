package services

import (
	"context"
	"crypto/sha1"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anacrolix/torrent"
	"github.com/anacrolix/torrent/bencode"
	"github.com/anacrolix/torrent/metainfo"

	"github.com/prometheus/client_golang/prometheus"
	log "github.com/sirupsen/logrus"
	"github.com/urfave/cli"
	"github.com/webtor-io/torrent-web-seeder/server/services/uploads"
	"golang.org/x/time/rate"
)

var sha1R = regexp.MustCompile("^[0-9a-f]{5,40}$")

const (
	SourceTorrentPath = "source.torrent"
	MaxReadaheadFlag  = "max-readahead"
)

const StreamStallTimeoutFlag = "stream-stall-timeout"

func RegisterWebSeederFlags(f []cli.Flag) []cli.Flag {
	return append(f,
		cli.DurationFlag{
			Name:   StreamStallTimeoutFlag,
			Usage:  "cancel a file stream that has made no progress for this long (client gone, swarm dead); 0 disables",
			Value:  10 * time.Minute,
			EnvVar: "STREAM_STALL_TIMEOUT",
		},
		cli.StringFlag{
			Name:   MaxReadaheadFlag,
			Usage:  "max readahead",
			Value:  "20MB",
			EnvVar: "MAX_READAHEAD",
		},
	)
}

type WebSeeder struct {
	stallTimeout time.Duration
	tm           *TorrentMap
	st           *StatWeb
	wu           *Warmup
	fcm          *FileCacheMap
	tfcm         *TorrentFileCountMap
	tom          *TouchMap
	v            *Vault
	cl           *http.Client
	maxReadahead int64
	linger       *Linger
	up           *Upload // nil: uploads off, see WithUploads
	// storePending holds the hashes whose verdict ran out of time with their
	// Pull still running; see storeVerdict.
	storePending sync.Map
}

func NewWebSeeder(tm *TorrentMap, fcm *FileCacheMap, tfcm *TorrentFileCountMap, tom *TouchMap, st *StatWeb, wu *Warmup, v *Vault, cl *http.Client, maxReadahead int64, linger *Linger, stallTimeout time.Duration) *WebSeeder {
	return &WebSeeder{
		stallTimeout: stallTimeout,
		tm:           tm,
		st:           st,
		wu:           wu,
		fcm:          fcm,
		tfcm:         tfcm,
		tom:          tom,
		v:            v,
		cl:           cl,
		maxReadahead: maxReadahead,
		linger:       linger,
	}
}

// renderTorrent serves source.torrent. A private torrent's (BEP 27) goes to
// Vault only (X-Role vault), built from the stored metainfo without its
// trackers (privateSource): no Client joins the swarm for it. A public one is
// loaded and served as the client has it.
func (s *WebSeeder) renderTorrent(w http.ResponseWriter, r *http.Request, h string) {
	log.Info("serve torrent")

	mi, err := s.privateMetaInfo(h)
	if err != nil {
		log.Error(err)
		http.Error(w, "failed to get torrent", http.StatusInternalServerError)
		return
	}
	var src metainfo.MetaInfo
	if mi != nil {
		if r.Header.Get("X-Role") != "vault" {
			http.Error(w, "private torrent", http.StatusForbidden)
			return
		}
		src = privateSource(mi)
	} else {
		t, _, err := s.tm.Get(r.Context(), h, r.Header.Get("X-Uid"))
		if err != nil {
			log.Error(err)
			http.Error(w, "failed to get torrent", http.StatusInternalServerError)
			return
		}
		src = sourceMetainfo(t)
	}
	w.Header().Set("Content-Type", "application/x-bittorrent")

	err = bencode.NewEncoder(w).Encode(src)
	if err != nil {
		log.WithError(err).Error("failed to encode torrent")
		http.Error(w, "failed to encode torrent", http.StatusInternalServerError)
		return
	}
}

// privateMetaInfo returns h's stored metainfo if the torrent is private
// (BEP 27), nil if it is public. Nothing is loaded.
func (s *WebSeeder) privateMetaInfo(h string) (*metainfo.MetaInfo, error) {
	mi, err := s.tm.MetaInfo(h)
	if err != nil || mi == nil {
		return nil, err
	}
	private, err := metainfoPrivate(mi)
	if err != nil || !private {
		return nil, err
	}
	return mi, nil
}

// privateSource is the stored metainfo without announce, announce-list,
// url-list and nodes: torrent-store keeps one copy per infohash, and its
// trackers carry the passkey of whoever uploaded it first. mi is shared
// (TorrentStoreMap's cache) and is not changed.
func privateSource(mi *metainfo.MetaInfo) metainfo.MetaInfo {
	m := *mi
	m.Announce, m.AnnounceList, m.UrlList, m.Nodes = "", nil, nil, nil
	return m
}

// sourceMetainfo is the metainfo of a loaded torrent's source.torrent. A
// private torrent's comes from privateSource instead; one whose info is
// private or unknown still goes out without announce-list and url-list here,
// the safe default (Get does not hand out a torrent without info: AddTorrent
// refuses a metainfo without one). Announce needs no clearing:
// Torrent.Metainfo never sets it, the trackers are all in announce-list.
func sourceMetainfo(t *torrent.Torrent) metainfo.MetaInfo {
	mi := t.Metainfo()
	if info := t.Info(); info == nil || info.Private != nil && *info.Private {
		mi.AnnounceList = nil
		mi.UrlList = nil
	}
	return mi
}

func (s *WebSeeder) addA(path string, w http.ResponseWriter, r *http.Request) {
	uHref := url.URL{
		Path:     path,
		RawQuery: r.URL.RawQuery,
	}
	uName := url.URL{
		Path: path,
	}
	href := uHref.String()
	name := uName.String()
	_, _ = fmt.Fprintln(w, fmt.Sprintf("<a href=\"%s\">%s</a><br />", href, name))
}
func (s *WebSeeder) addH(h string, w http.ResponseWriter) {
	_, _ = fmt.Fprintln(w, fmt.Sprintf("<h1>%s</h1>", h))
}

// renderTorrentIndex lists h's files. A private torrent's list is built from
// its stored info: it needs no account (thp decides who sees it) and joins no
// swarm. A public one is loaded as before.
func (s *WebSeeder) renderTorrentIndex(w http.ResponseWriter, r *http.Request, h string) {
	log.Info("Serve file index")

	info, err := s.indexInfo(r, h)
	if err != nil {
		log.Error(err)
		http.Error(w, "failed to get torrent", http.StatusInternalServerError)
		return
	}
	s.addH(h, w)
	s.addA("..", w, r)
	s.addA(SourceTorrentPath, w, r)
	for _, f := range info.UpvertedFiles() {
		s.addA(strings.Join(append([]string{info.Name}, f.Path...), "/"), w, r)
	}
}

// indexInfo is h's info: a private torrent's from its stored metainfo, a
// public one's from the torrent, loaded for it.
func (s *WebSeeder) indexInfo(r *http.Request, h string) (*metainfo.Info, error) {
	mi, err := s.privateMetaInfo(h)
	if err != nil {
		return nil, err
	}
	if mi != nil {
		info, err := mi.UnmarshalInfo()
		return &info, err
	}
	t, _, err := s.tm.Get(r.Context(), h, r.Header.Get("X-Uid"))
	if err != nil {
		return nil, err
	}
	return t.Info(), nil
}

// serveHeaders sets the headers every file response carries, a torrent's and
// an upload's: an attachment for ?download, CORS for a request with an
// Origin. It returns whether ?download was asked.
func serveHeaders(w http.ResponseWriter, r *http.Request, p string) (download bool) {
	_, download = r.URL.Query()["download"]
	if download {
		w.Header().Set("Content-Type", "application/octet-stream")
		// The name is the torrent author's: a quote in it must not close the
		// parameter. FormatMediaType quotes or RFC 2231-encodes it; "" when
		// it cannot say it, and then the name is dropped, never concatenated.
		cd := mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(p)})
		if cd == "" {
			cd = "attachment"
		}
		w.Header().Set("Content-Disposition", cd)
	}
	if r.Header.Get("Origin") != "" {
		w.Header().Set("Access-Control-Allow-Credentials", "true")
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	return download
}

func (s *WebSeeder) serveFile(w http.ResponseWriter, r *http.Request, h string, p string) {
	download := serveHeaders(w, r, p)

	logWithField := log.WithFields(log.Fields{
		"hash":       h,
		"path":       r.URL.Path,
		"method":     r.Method,
		"remoteAddr": r.RemoteAddr,
		"download":   download,
		"range":      r.Header.Get("Range"),
	})

	etag := fmt.Sprintf("\"%x\"", sha1.Sum([]byte(h+p)))
	lastMod := time.Unix(0, 0)

	// Conditional requests are left to http.ServeContent, which implements
	// the RFC 9110 precedence (If-Match, If-Unmodified-Since, If-None-Match,
	// If-Modified-Since, then If-Range) and knows that a Unix-epoch modtime
	// means "unspecified".
	//
	// The hand-rolled checks that used to live here did neither, and the
	// combination was a resume-killer: lastMod is the epoch, so
	// `!lastMod.After(t)` held for every parseable date and ANY request
	// carrying If-Modified-Since got a bodyless 304 — Range header and all.
	// A download manager resuming with If-Modified-Since + Range therefore
	// received no bytes and restarted the file from zero. Verified against
	// production 2026-09-03: `Range: bytes=3000000000-` plus
	// `If-Modified-Since` returned 304 instead of 206.

	// torrent-store refuses a torrent (a ban by infohash or by payload, the
	// stoplist) with PermissionDenied from Pull, and Pull used to come only on
	// the torrent path below. A refused torrent's file in Vault or whole on
	// this disk was served without it for as long as the copy stayed: Vault's
	// until its worker deletes it (never for a payload ban under another
	// infohash), the disk's until the cleaner reaps the dir (10.6 h at the
	// median in October 2026, never while in demand, as every read touches
	// it). So the verdict comes first and for every role: Vault reading a
	// refused file from this disk is how such a copy comes to be. ?stats,
	// ?warmup and ?done serve no bytes and are not asked.
	if err := s.storeVerdict(h); err != nil {
		if strings.Contains(err.Error(), "PermissionDenied") {
			logWithField.WithError(err).Warn("permission denied")
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		// NotFound is no failure: the store no longer has the .torrent, and
		// a banned infohash is refused before the store is read.
		if !strings.Contains(err.Error(), "NotFound") {
			storeCheckWarn.Do(func() {
				logWithField.WithError(err).Warn("torrent store check failed, serving without it")
			})
		}
	}

	// A file Vault has is redirected to Vault's copy: that takes the read
	// off this seeder, which then needs neither the torrent nor its pieces.
	// The copy is not the more trustworthy one. Vault did not check the
	// piece at a file's end before vault 3596497, so a file stored earlier
	// may be broken; this seeder serves a cached file only when every piece
	// of it is complete under the torrent dir's lock (346bb8b), and a
	// download reads only pieces that passed their hash (f76384a). One way
	// to zeros stays open: another pod holding the torrent can write a
	// peer's bad chunk over a piece this one already verified.
	//
	// Vault's own reads (ingest, its hash pass, a boundary piece's source,
	// a blame re-read) carry X-Role vault, which thp sets from the verified
	// token, and are not redirected: Vault checking its copy must get the
	// torrent's bytes, not that copy back. The role skips this redirect and
	// nothing else. Any pod can forge it (no NetworkPolicy), which only
	// moves its read here; so can any client through a thp older than
	// ef5fd98, which passes the client's X-Role on. thp therefore goes out
	// before this seeder, in production and in self-hosted. ?stats,
	// ?warmup and ?done keep counting Vault's copy for every role
	// (availableWithoutTorrent): they serve no bytes, and Vault does not
	// call them.
	if s.v != nil && r.Header.Get("X-Role") != "vault" {
		served, err := s.redirectFromVault(w, r, h, p)
		if err != nil {
			logWithField.WithError(err).Warn("vault redirect failed, falling back to file cache or torrent")
		}
		if served {
			return
		}
	}

	// Vault does not have it, or Vault is the one reading — we will be
	// serving from this seeder's local torrent state (cache or live
	// download). Touch the dir-level marker so torrent-web-seeder-cleaner
	// does not reap the torrent while it is in use here. Skipped on the
	// vault path above: redirects don't need this seeder to keep the
	// torrent loaded.
	if _, err := s.tom.Touch(h); err != nil {
		log.Error(err)
	}

	file, release, err := s.fcm.Open(h, p)
	if err != nil {
		logWithField.WithError(err).Error("failed to check file cache")
		http.Error(w, "failed to check file cache", http.StatusInternalServerError)
		return
	}
	if file != nil {
		defer release()
		logWithField.Info("serve file from cache")
		// The open file holds the torrent's directory. Only a torrent no pod
		// evicts is served here (see Open), but a pod that starts evicting it
		// waits for the stream. A client that stops reading would hold it for
		// as long as it stays connected, so like a torrent stream this one is
		// cut after stallTimeout without progress: release closes the file
		// under ServeContent, abortWrite fails a Write the client blocks, and
		// the response ends short.
		tw := NewTouchWriter(w, nil, s.tom, h, h)
		go watchStall(r.Context(), func() { release(); abortWrite(r) }, tw.LastWrite, s.stallTimeout, "cache", logWithField)
		serveWithValidators(tw, r, p, lastMod, etag, file)
		return
	}

	// Fallback to torrent
	logWithField.Info("serve file from torrent")
	// The torrent reader takes this context: without it (context.Background
	// until 2026-09-21) a read on a swarm with no data blocked for as long
	// as the process lived, and 46 such handlers on one pod were older than
	// two hours. It is cancelled when the client goes away and when the
	// stream makes no progress for stallTimeout (see watchStall): no write,
	// and no data for the piece a read waits on (see waitingReader).
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	tw, reader, err := s.getTorrentReader(ctx, w, h, r.Header.Get("X-Uid"), p, !download)
	if err == nil && reader != nil {
		// The torrent stays loaded for as long as this request reads it.
		defer s.tm.Hold(tw.key)()
		progress := func() time.Time {
			data, write := reader.lastData(), tw.LastWrite()
			if data.After(write) {
				return data
			}
			return write
		}
		go watchStall(ctx, func() { cancel(); abortWrite(r) }, progress, s.stallTimeout, "torrent", logWithField)
	}
	if err != nil {
		if writeRefusal(w, err) {
			return
		}
		if strings.Contains(err.Error(), "PermissionDenied") {
			logWithField.WithError(err).Warn("permission denied")
			http.Error(w, "permission denied", http.StatusForbidden)
		} else if strings.Contains(err.Error(), "NotFound") {
			logWithField.WithError(err).Warn("not found")
			http.Error(w, "not found", http.StatusNotFound)
		} else {
			logWithField.WithError(err).Error("failed to get torrent reader")
			http.Error(w, "failed to get reader", http.StatusInternalServerError)
		}
		return
	}
	if reader == nil {
		logWithField.Info("file not found")
		http.NotFound(w, r)
		return
	}
	defer reader.Close()

	serveWithValidators(tw, r, p, lastMod, etag, reader)
}

// storeCheckTimeout is how long a file waits for torrent-store's verdict
// before it is served without one. Pull took 21 ms at the median and 4.2 s at
// the slowest (torrent-store's log, 6 h of 2026-10-24); the seeder's own Pull
// waits up to a minute and its errors are not cached, so a store that hangs
// would hold every request to a file in Vault or on disk that long.
var storeCheckTimeout = 5 * time.Second

// storeCheckWarn keeps a store that fails every check to a warning a minute.
var storeCheckWarn = rate.Sometimes{Interval: time.Minute}

// storeVerdict asks torrent-store for torrent h through MetaInfo: the same
// Pull and 5-minute cache the torrent path uses, without loading the torrent
// or taking the map's lock. It returns Pull's error, or one of its own when
// there is no answer in storeCheckTimeout; the Pull left running then caches
// its torrent, if it gets one, for the next request (an error, a refusal
// included, is not cached). serveFile refuses only on PermissionDenied: a
// file in Vault or on disk is not to stop being served when the store is
// down.
//
// Nor is it to be slowed down by a store that hangs. Until the Pull that ran
// out of time returns, h is not asked again: a later request would join the
// same Pull in the lazymap and wait the timeout again for nothing, every
// Range request and nginx-vod subrequest of the file, for up to the Pull's
// minute and then again with the next Pull. So a hang costs one wait per
// Pull, not one per request.
func (s *WebSeeder) storeVerdict(h string) error {
	if _, ok := s.storePending.Load(h); ok {
		return fmt.Errorf("no answer from torrent store yet, its Pull ran out of %v", storeCheckTimeout)
	}
	res := make(chan error, 1)
	go func() {
		_, err := s.tm.MetaInfo(h)
		res <- err
	}()
	select {
	case err := <-res:
		return err
	case <-time.After(storeCheckTimeout):
		s.storePending.Store(h, struct{}{})
		go func() {
			<-res
			s.storePending.Delete(h)
		}()
		return fmt.Errorf("no answer from torrent store in %v", storeCheckTimeout)
	}
}

var promStreamStalls = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "torrent_web_seeder_stream_stalls_total",
	Help: "Streams cancelled by the stall guard after stream-stall-timeout without progress, by what was served: torrent, cache, upload",
}, []string{"path"})

func init() {
	prometheus.MustRegister(promStreamStalls)
	// Every path starts at 0, so the first stall after a pod start counts in
	// increase() and rate() instead of creating the series at 1.
	for _, p := range []string{"torrent", "cache", "upload"} {
		promStreamStalls.WithLabelValues(p)
	}
}

// watchStall cancels a stream that has made no progress for timeout: a
// request whose client is gone or whose swarm is dead would otherwise hold
// its torrent (and a goroutine) until the process restarts. lastProgress is
// when the stream last moved, called once a tick; a stream that just started
// counts from start. from is the label path of promStreamStalls.
func watchStall(ctx context.Context, cancel context.CancelFunc, lastProgress func() time.Time, timeout time.Duration, from string, logger *log.Entry) {
	if timeout <= 0 {
		return
	}
	start := time.Now()
	tick := time.NewTicker(min(timeout/4, 30*time.Second))
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			last := lastProgress()
			if last.IsZero() {
				last = start
			}
			if idle := time.Since(last); idle > timeout {
				logger.WithField("idle", idle.Round(time.Second)).Warn("stream stalled, cancelling")
				promStreamStalls.WithLabelValues(from).Inc()
				cancel()
				return
			}
		}
	}
}

// waitingReader tells watchStall when the swarm last sent data for the piece
// a Read waits on. A download reads only pieces that passed their hash
// (f76384a), so its response is written a whole piece at a time; counting
// writes alone, watchStall cut a download whose piece was still arriving,
// slower than a piece per stall timeout: 288 times on 2026-10-04/05 against
// 80 the day before, at 0.7-14 KB/s on 1-16 MiB pieces, and thp's retries
// finished none of them. Data counts only while a Read is in flight: a
// client that stops reading holds the handler in Write while the readahead
// still downloads, and that response must end (see abortWrite).
type waitingReader struct {
	io.ReadSeekCloser
	missing                  func(piece int) int64 // bytes of the piece not yet received
	offset, length, pieceLen int64                 // the file within the torrent
	pos                      atomic.Int64
	reading                  atomic.Bool
	reads                    atomic.Int64 // Reads started
	// lastData's own, sampled on watchStall's goroutine: the fewest bytes
	// seen missing from the piece that Read number read waits on.
	read int64
	left int64
	at   time.Time
}

func (r *waitingReader) Read(b []byte) (int, error) {
	r.reads.Add(1)
	r.reading.Store(true)
	n, err := r.ReadSeekCloser.Read(b)
	r.reading.Store(false)
	r.pos.Add(int64(n))
	return n, err
}

func (r *waitingReader) Seek(off int64, whence int) (int64, error) {
	n, err := r.ReadSeekCloser.Seek(off, whence)
	if err == nil {
		r.pos.Store(n)
	}
	return n, err
}

// lastData returns when the piece a Read waits on was last seen with fewer
// bytes missing than ever before in that Read (zero: never). Each call is a
// sample; one goroutine makes them. A new low and not any drop: after a
// failed hash the piece's bytes arrive again, and two or more peers that
// send only bad data are never banned (the library bans a piece's sole
// toucher), so counting their every drop held the stream for good. The low
// is a Read's, not a piece's: a piece an earlier Read saw whole and that
// lost its bytes since (an eviction, another pod's punch) arrives anew.
func (r *waitingReader) lastData() time.Time {
	// reads before pos: pos is then where Read number read started, or past
	// it once that Read returned, and the next sample takes the later Read
	// anew.
	read, pos := r.reads.Load(), r.pos.Load()
	// At the file's end there is no piece to wait on, and PieceBytesMissing
	// does not check its index: past the torrent's last piece it panics.
	if !r.reading.Load() || pos >= r.length {
		return r.at
	}
	left := r.missing(int((r.offset + pos) / r.pieceLen))
	if read != r.read {
		r.read, r.left = read, left
	} else if left < r.left {
		r.left, r.at = left, time.Now()
	}
	return r.at
}

// abortWrite fails r's pending and later writes. A client that stays
// connected and stops reading blocks the response in Write, where watchStall's
// cancel does not reach: the handler stayed until the client left, and on the
// torrent path its Hold kept the torrent and its dir (75 times on 2026-10-05
// for an hour or more).
func abortWrite(r *http.Request) {
	if c, ok := r.Context().Value(connKey{}).(net.Conn); ok {
		_ = c.SetWriteDeadline(time.Now())
	}
}

// serveWithValidators publishes the resource validators and hands the request
// to http.ServeContent.
//
// The ETag is derived from infohash+path, so it is stable across pods and
// restarts; clients key download-resume on it (If-Range) and every seeder in
// the pool answers with the same value for the same file. Last-Modified is
// the Unix epoch — a placeholder, kept because HEAD and GET must advertise
// the same validator set (see redirectFromVault) and players use its presence
// as a resume heuristic. ServeContent treats an epoch modtime as unspecified,
// so it never turns a conditional request into a 304 on the strength of it.
func serveWithValidators(w http.ResponseWriter, r *http.Request, name string, lastMod time.Time, etag string, content io.ReadSeeker) {
	w.Header().Set("Last-Modified", lastMod.Format(http.TimeFormat))
	w.Header().Set("Etag", etag)
	http.ServeContent(w, r, name, lastMod, content)
}

func (s *WebSeeder) redirectFromVault(w http.ResponseWriter, r *http.Request, h string, p string) (bool, error) {
	// Vault now serves individual files as soon as they're stored, even if
	// the resource isn't fully uploaded. Probe the file directly (cached)
	// instead of gating on whole-torrent availability.
	has, err := s.v.HasFile(r.Context(), h, p)
	if err != nil {
		return false, err
	}
	if !has {
		return false, nil
	}

	fileURL := s.v.FileURL(h, p)

	// Use a client that does not follow redirects so we can capture the Location header.
	noRedirectCl := *s.cl
	noRedirectCl.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	// Preserve original method so vault can handle HEAD separately.
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}

	req, err := http.NewRequestWithContext(r.Context(), method, fileURL, nil)
	if err != nil {
		return false, err
	}

	resp, err := noRedirectCl.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}

	// GET: vault returns 302 with presigned S3 URL — pass it through.
	if resp.StatusCode == http.StatusFound || resp.StatusCode == http.StatusTemporaryRedirect {
		loc := resp.Header.Get("Location")
		if loc != "" {
			http.Redirect(w, r, loc, resp.StatusCode)
			return true, nil
		}
	}

	// HEAD: vault returns 200 with Content-Length from S3 HeadObject.
	// ETag/Last-Modified must survive the hop: players key stream-resume
	// (If-Range/restart heuristics) on these validators, and s3-cache emits
	// the same ones on GET — dropping them here made HEAD and GET look like
	// different resources.
	if resp.StatusCode == http.StatusOK {
		for _, hdr := range []string{"Content-Length", "Content-Type", "ETag", "Last-Modified"} {
			if v := resp.Header.Get(hdr); v != "" {
				w.Header().Set(hdr, v)
			}
		}
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusOK)
		return true, nil
	}

	return false, fmt.Errorf("unexpected vault status %d for %s", resp.StatusCode, fileURL)
}

// samePath compares a torrent file path with a requested one after both
// are cleaned. Some torrents carry an empty path component ("Name", "",
// "04c.mp3" — "Isabel Wilkerson - The Warmth of Other Suns", 2026-09-20):
// anacrolix renders that file as "Name//04c.mp3", while every client and
// the proxy in front of us send the cleaned "Name/04c.mp3" (net/http's mux
// itself redirects a "//" path), so an exact comparison never matched and
// the torrent looked dead to the person. Cleaning both sides makes the
// lookup tolerant of the empty component without changing anything for
// well-formed torrents.
func samePath(filePath, requested string) bool {
	return path.Clean("/"+filePath) == path.Clean("/"+requested)
}

// getTorrentReader opens a reader of h's file p. A responsive reader hands out
// each chunk as soon as it is written, before its piece is hashed; one that is
// not waits for the piece to pass its hash.
//
// Downloads get the one that waits. A chunk a peer sent wrong (zeros, from a
// copy it believes complete) is caught by the hash only after a responsive
// reader has served it: a player shows a glitch, a download keeps the bytes.
// Vault stores what it downloads (download=true): on 2026-10-03 pod spdrw
// served the tail of a file of 7bcdc68b with five 16 KiB chunks of zeros, both
// of Vault's reads got them, and the piece failed its hash two minutes later,
// once the next file's part of it arrived. The wait costs a download one
// piece's download and hash before its first byte.
//
// 105705c made downloads responsive again after a waiting reader hung on an
// evicted piece the library never requested again. evictPiece now tells the
// library the piece is gone (refreshCompletion), and a waiting reader gets an
// evicted piece back (TestEvictedPieceRedownload_ReaderNeverSeesHoles).
func (s *WebSeeder) getTorrentReader(ctx context.Context, w http.ResponseWriter, h, uid, p string, responsive bool) (*TouchWriter, *waitingReader, error) {
	t, key, err := s.tm.Get(ctx, h, uid)
	if err != nil {
		return nil, nil, err
	}

	for _, f := range t.Files() {
		if samePath(f.Path(), p) {
			torReader := f.NewReader()
			torReader.SetContext(ctx)
			if responsive {
				torReader.SetResponsive()
			}
			torReader.SetReadaheadFunc(NewReadaheadFunc(s.maxReadahead))
			// Wrapped so the request's end does not drop the pieces this
			// reader was after — see linger.go.
			return NewTouchWriter(w, s.tm, s.tom, h, key), &waitingReader{
				ReadSeekCloser: s.linger.Wrap(torReader, t, f),
				missing:        t.PieceBytesMissing,
				offset:         f.Offset(),
				length:         f.Length(),
				pieceLen:       t.Info().PieceLength,
			}, nil
		}
	}
	return nil, nil, nil
}

// availableWithoutTorrent checks if the file/directory/root is available via cache or vault,
// meaning no torrent download is needed.
func (s *WebSeeder) availableWithoutTorrent(ctx context.Context, h string, p string) (bool, error) {
	if p == "" {
		// Root: check if all torrent files are cached
		totalFiles, err := s.tfcm.TotalFiles(h)
		if err != nil {
			log.WithError(err).Warnf("failed to get total files for %s", h)
		} else if totalFiles > 0 {
			complete, err := s.fcm.IsDirComplete(h, "", totalFiles)
			if err != nil {
				log.WithError(err).Warnf("failed to check dir complete for %s", h)
			} else if complete {
				return true, nil
			}
		}
	} else {
		// Try exact file match first
		cp, err := s.fcm.Get(h, p)
		if err != nil {
			return false, err
		}
		if cp != "" {
			return true, nil
		}
		// Try as directory prefix
		dirFiles, err := s.tfcm.DirFileCount(h, p)
		if err != nil {
			log.WithError(err).Warnf("failed to get dir file count for %s/%s", h, p)
		} else if dirFiles > 0 {
			complete, err := s.fcm.IsDirComplete(h, p, dirFiles)
			if err != nil {
				log.WithError(err).Warnf("failed to check dir complete for %s/%s", h, p)
			} else if complete {
				return true, nil
			}
		}
	}
	// Check vault
	if s.v != nil {
		wsURL, err := s.v.GetWebseedURL(ctx, h)
		if err != nil {
			log.WithError(err).Warnf("failed to check vault for %s", h)
		} else if wsURL != "" {
			return true, nil
		}
		// Whole torrent isn't stored, but a specific file may be —
		// vault serves per-file as soon as the individual file is stored.
		if p != "" {
			has, err := s.v.HasFile(ctx, h, p)
			if err != nil {
				log.WithError(err).Warnf("failed to check vault file for %s/%s", h, p)
			} else if has {
				return true, nil
			}
		}
	}
	return false, nil
}

func (s *WebSeeder) serveStats(w http.ResponseWriter, r *http.Request, h string, p string) {
	avail, err := s.availableWithoutTorrent(r.Context(), h, p)
	if err != nil {
		log.Error(err)
		http.Error(w, "failed to check availability", http.StatusInternalServerError)
		return
	}
	if avail {
		http.NotFound(w, r)
		return
	}
	err = s.st.Serve(w, r, h, p)
	if err != nil {
		// Belt to StatStream's braces: it now returns nil when the client
		// simply left, but this is an SSE endpoint and any future path that
		// surfaces a disconnect here must not log an error and must not try
		// to write a 500 — the socket is already gone, so http.Error only
		// buys a second failure.
		if clientGone(err) {
			log.WithField("info-hash", h).Debug("client went away during stats stream")
			return
		}
		log.Error(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
}

func (s *WebSeeder) serveWarmup(w http.ResponseWriter, r *http.Request, h string, p string) {
	avail, err := s.availableWithoutTorrent(r.Context(), h, p)
	if err != nil {
		log.Error(err)
		http.Error(w, "failed to check availability", http.StatusInternalServerError)
		return
	}
	// File is already in vault/cache — there is nothing to warm. Return
	// an empty SSE stream; the closed connection is the "done" signal
	// the client checks for.
	if avail {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return
	}
	// Keep the torrent alive while we're warming it — same reason as
	// serveFile: torrent-web-seeder-cleaner will reap it otherwise.
	if _, err := s.tom.Touch(h); err != nil {
		log.Error(err)
	}
	err = s.wu.Serve(w, r, h, p)
	if err != nil {
		if writeRefusal(w, err) {
			return
		}
		log.Error(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
}

func (s *WebSeeder) getHash(r *http.Request) string {
	if r.Header.Get("X-Info-Hash") != "" {
		return r.Header.Get("X-Info-Hash")
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) > 0 {
		p := parts[0]
		f := sha1R.Find([]byte(p))
		if f != nil {
			return string(f)
		}
	}
	return ""
}

func (s *WebSeeder) renderIndex(w http.ResponseWriter, r *http.Request) {
	l, err := s.tm.List()
	if err != nil {
		log.Error(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	s.addH("Index", w)
	for _, v := range l {
		s.addA(v+"/", w, r)
	}
}

func (s *WebSeeder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := s.getHash(r)
	if h == "" {
		s.renderIndex(w, r)
	} else {
		p := r.URL.Path[1:]
		p = strings.TrimPrefix(p, h+"/")
		// An upload's ID goes to its own branch before the store's verdict,
		// TorrentMap and Vault: it is no torrent.
		if s.up != nil && uploads.HomeHosted(h) {
			s.up.ServeHTTP(w, r, h, p)
			return
		}
		if _, ok := r.URL.Query()["stats"]; ok {
			s.serveStats(w, r, h, p)
		} else if _, ok := r.URL.Query()["warmup"]; ok {
			s.serveWarmup(w, r, h, p)
		} else if _, ok := r.URL.Query()["done"]; ok {
			s.serveDone(w, r, h, p)
		} else if p == "" {
			s.renderTorrentIndex(w, r, h)
		} else if p == SourceTorrentPath {
			s.renderTorrent(w, r, h)
		} else {
			s.serveFile(w, r, h, p)
		}
	}
}

func (s *WebSeeder) serveDone(w http.ResponseWriter, r *http.Request, h string, p string) {
	avail, err := s.availableWithoutTorrent(r.Context(), h, p)
	if err != nil {
		log.Error(err)
		http.Error(w, "failed to check availability", http.StatusInternalServerError)
		return
	}
	if avail {
		return
	}
	http.NotFound(w, r)
}

func NewReadaheadFunc(maxReadahead int64) torrent.ReadaheadFunc {
	return func(_ torrent.ReadaheadContext) int64 {
		return maxReadahead
	}
}
