package tidal

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/navidrome/navidrome/log"
)

// Streaming through Tidal's trackManifests endpoint (openapi.tidal.com/v2).
//
// The older /v1/tracks/{id}/playbackinfo endpoint, used with the Android client
// key, answers a LOSSLESS request with AAC 320 ("HIGH") for every track, and
// HI_RES_LOSSLESS with AAC for CD-quality tracks: it silently served lossy audio
// that the library labels as FLAC. trackManifests honours the requested formats
// (FLAC for CD quality, FLAC_HIRES up to 24-bit/192 kHz).
//
// Tidal delivers FLAC as DASH: an init segment (MP4 header whose dfLa box holds
// the FLAC STREAMINFO, with the exact sample count and the audio MD5) and media
// segments, each one moof box followed by one mdat whose payload is plain FLAC
// frames. We re-wrap that into a native FLAC file:
//
//	"fLaC" | STREAMINFO (Tidal's, verbatim) | SEEKTABLE (one point per segment) | frames...
//
// The FLAC frames are copied byte for byte (never decoded or re-encoded), so
// the audio is bit-perfect and decodes to the MD5 in Tidal's STREAMINFO. Every
// piece's size is known up front, so the result is one seekable file: Range
// requests, scrubbing and iOS AVPlayer all work, and clients that save tracks
// offline get a real .flac.

const tidalOpenAPIBaseURL = "https://openapi.tidal.com/v2"

// manifestFormats maps a configured quality to the formats to request, best
// first. AAC is the last resort so tracks without a lossless master still play
// (and are labelled as AAC) instead of failing.
func manifestFormats(quality string) []string {
	switch strings.ToUpper(quality) {
	case "HIGH":
		return []string{"AACLC"}
	case "LOW":
		return []string{"HEAACV1", "AACLC"}
	case "LOSSLESS":
		return []string{"FLAC", "AACLC"}
	default: // HI_RES_LOSSLESS, or anything unrecognised: best available
		return []string{"FLAC_HIRES", "FLAC", "AACLC"}
	}
}

// AudioQuality is the real format of a streamed track.
type AudioQuality struct {
	Codec       string // "flac" or "aac"
	Suffix      string // "flac" or "m4a"
	ContentType string // "audio/flac" or "audio/mp4"
	SampleRate  int
	BitDepth    int // 0 for lossy codecs
	Channels    int
	BitRate     int   // kbps, average
	Size        int64 // bytes of the served file; 0 if unknown
}

type trackManifestResponse struct {
	Data struct {
		Attributes struct {
			URI               string   `json:"uri"`
			Formats           []string `json:"formats"`
			TrackPresentation string   `json:"trackPresentation"`
			DRMData           any      `json:"drmData"`
		} `json:"attributes"`
	} `json:"data"`
}

// dashTrack is a single-representation SegmentTemplate MPD expanded to URLs.
type dashTrack struct {
	urls       []string // init segment first, then media segments in order
	codecs     string
	id         string // Representation id, e.g. "FLAC_HIRES,192000,24"
	bandwidth  int    // bits per second
	sampleRate int
}

// piece is a span of the served file: inline bytes, or a byte range of a URL.
type piece struct {
	data   []byte
	url    string
	start  int64
	length int64
}

func (p piece) size() int64 {
	if p.data != nil {
		return int64(len(p.data))
	}
	return p.length
}

type streamLayout struct {
	pieces  []piece
	offsets []int64 // start of each piece in the served file
	size    int64
	quality AudioQuality
	created time.Time
}

func newStreamLayout(pieces []piece, q AudioQuality) *streamLayout {
	l := &streamLayout{pieces: pieces, offsets: make([]int64, len(pieces)), quality: q, created: time.Now()}
	for i, p := range pieces {
		l.offsets[i] = l.size
		l.size += p.size()
	}
	l.quality.Size = l.size
	return l
}

// Layouts are cached briefly: players (iOS AVPlayer especially) issue many
// Range requests per track, and each one would otherwise re-request the
// manifest and re-probe every segment. Tidal's segment URLs stay valid well
// beyond this.
const layoutTTL = 5 * time.Minute

var (
	layoutMu    sync.Mutex
	layoutCache = map[string]*streamLayout{}
)

func layoutKey(trackID int, quality string) string {
	return fmt.Sprintf("%d/%s", trackID, strings.ToUpper(quality))
}

func cachedLayout(key string) *streamLayout {
	layoutMu.Lock()
	defer layoutMu.Unlock()
	l, ok := layoutCache[key]
	if !ok {
		return nil
	}
	if time.Since(l.created) > layoutTTL {
		delete(layoutCache, key)
		return nil
	}
	return l
}

func storeLayout(key string, l *streamLayout) {
	layoutMu.Lock()
	defer layoutMu.Unlock()
	for k, v := range layoutCache {
		if time.Since(v.created) > layoutTTL {
			delete(layoutCache, k)
		}
	}
	layoutCache[key] = l
}

func dropLayout(key string) {
	layoutMu.Lock()
	defer layoutMu.Unlock()
	delete(layoutCache, key)
}

// StreamedQuality returns the exact format of a track streamed recently at
// the given quality, or nil.
func StreamedQuality(trackID int, quality string) *AudioQuality {
	if l := cachedLayout(layoutKey(trackID, quality)); l != nil {
		q := l.quality
		return &q
	}
	return nil
}

// streamViaManifest returns a seekable reader over the track's audio, fetched
// through trackManifests. It errors (so the caller can fall back) on DRM,
// previews, or a manifest it cannot read.
func (c *Client) streamViaManifest(ctx context.Context, trackID int, quality string) (io.ReadCloser, io.Seeker, string, int64, error) {
	key := layoutKey(trackID, quality)
	layout := cachedLayout(key)
	if layout == nil {
		var err error
		layout, err = c.resolveLayout(ctx, trackID, quality)
		if err != nil {
			return nil, nil, "", 0, err
		}
		storeLayout(key, layout)
		q := layout.quality
		log.Debug(ctx, "Tidal stream resolved", "trackID", trackID, "requested", quality, "codec", q.Codec,
			"sampleRate", q.SampleRate, "bitDepth", q.BitDepth, "bitRate", q.BitRate, "size", layout.size)
	}
	r := &pieceReader{ctx: ctx, client: c.streamClient, layout: layout, onExpired: func() { dropLayout(key) }}
	return r, r, layout.quality.ContentType, layout.size, nil
}

func (c *Client) trackManifest(ctx context.Context, trackID int, quality string) (*dashTrack, error) {
	params := url.Values{
		"adaptive":     {"false"},
		"manifestType": {"MPEG_DASH"},
		"uriScheme":    {"HTTPS"},
		"usage":        {"PLAYBACK"},
		"formats":      manifestFormats(quality),
	}
	var resp trackManifestResponse
	u := fmt.Sprintf("%s/trackManifests/%d", tidalOpenAPIBaseURL, trackID)
	if err := c.getURL(ctx, u, params, false, &resp); err != nil {
		return nil, err
	}
	attrs := resp.Data.Attributes
	switch {
	case attrs.URI == "":
		return nil, errors.New("tidal: trackManifests returned no manifest")
	case attrs.DRMData != nil:
		return nil, errors.New("tidal: track is DRM-protected in the requested formats")
	case attrs.TrackPresentation != "" && attrs.TrackPresentation != "FULL":
		return nil, fmt.Errorf("tidal: trackManifests returned a %s presentation", attrs.TrackPresentation)
	}
	mpd, err := c.fetchBytes(ctx, attrs.URI, 4<<20)
	if err != nil {
		return nil, fmt.Errorf("tidal: fetching manifest: %w", err)
	}
	track, err := parseDASHTrack(string(mpd))
	if err != nil {
		return nil, err
	}
	return track, track.resolveURLs(attrs.URI)
}

// resolveURLs makes segment URLs absolute, relative to the manifest's URL
// (Tidal's are already absolute).
func (t *dashTrack) resolveURLs(manifestURL string) error {
	base, err := url.Parse(manifestURL)
	if err != nil {
		return err
	}
	for i, u := range t.urls {
		ref, err := url.Parse(u)
		if err != nil {
			return fmt.Errorf("tidal: bad segment URL: %w", err)
		}
		t.urls[i] = base.ResolveReference(ref).String()
	}
	return nil
}

func (c *Client) resolveLayout(ctx context.Context, trackID int, quality string) (*streamLayout, error) {
	track, err := c.trackManifest(ctx, trackID, quality)
	if err != nil {
		return nil, err
	}
	if track.codecs == "flac" {
		layout, err := c.nativeFLACLayout(ctx, track)
		if err == nil {
			return layout, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// Unexpected segment structure: serve Tidal's MP4 as is. Still
		// lossless and bit-perfect, just not a native .flac container.
		log.Warn(ctx, "Tidal: could not re-wrap FLAC, serving FLAC-in-MP4", "trackID", trackID, err)
	}
	return c.passthroughLayout(ctx, track)
}

// passthroughLayout serves the DASH segments concatenated, as Tidal sends them
// (fragmented MP4).
func (c *Client) passthroughLayout(ctx context.Context, track *dashTrack) (*streamLayout, error) {
	sizes, err := probeAll(ctx, track.urls, func(ctx context.Context, _ int, u string) (int64, error) {
		return probeSize(ctx, c.streamClient, u)
	})
	if err != nil {
		return nil, err
	}
	pieces := make([]piece, len(track.urls))
	for i, u := range track.urls {
		pieces[i] = piece{url: u, length: sizes[i]}
	}
	q := AudioQuality{
		Codec: "aac", Suffix: "m4a", ContentType: "audio/mp4",
		SampleRate: track.sampleRate, Channels: 2,
	}
	if track.codecs == "flac" {
		q.Codec = "flac"
		if info, err := c.fetchStreamInfo(ctx, track.urls[0]); err == nil {
			q.SampleRate, q.BitDepth, q.Channels = info.sampleRate, info.bitDepth, info.channels
		}
	}
	l := newStreamLayout(pieces, q)
	if secs := durationFromBandwidth(track, l.size); secs > 0 {
		l.quality.BitRate = int(math.Round(float64(l.size) * 8 / secs / 1000))
	}
	return l, nil
}

func durationFromBandwidth(track *dashTrack, size int64) float64 {
	if track.bandwidth <= 0 {
		return 0
	}
	return float64(size) * 8 / float64(track.bandwidth)
}

// nativeFLACLayout re-wraps Tidal's FLAC-in-MP4 segments as a native FLAC file.
func (c *Client) nativeFLACLayout(ctx context.Context, track *dashTrack) (*streamLayout, error) {
	init, err := c.fetchBytes(ctx, track.urls[0], 1<<20)
	if err != nil {
		return nil, fmt.Errorf("fetching init segment: %w", err)
	}
	info, err := parseFLACInit(init)
	if err != nil {
		return nil, err
	}

	media := track.urls[1:]
	frags := make([]fragment, len(media))
	_, err = probeAll(ctx, media, func(ctx context.Context, i int, u string) (int64, error) {
		f, err := probeFragment(ctx, c.streamClient, u)
		frags[i] = f
		return f.segSize, err
	})
	if err != nil {
		return nil, err
	}

	pieces := make([]piece, 0, len(frags)+1)
	points := make([]seekPoint, 0, len(frags))
	var frameBytes int64
	for i, f := range frags {
		if i > 0 && f.baseTime <= frags[i-1].baseTime {
			return nil, fmt.Errorf("fragment %d does not advance in time", i)
		}
		points = append(points, seekPoint{sample: f.baseTime, offset: uint64(frameBytes), frameSamples: uint16(info.maxBlockSize)})
		pieces = append(pieces, piece{url: media[i], start: f.payloadStart, length: f.payloadLen})
		frameBytes += f.payloadLen
	}
	header := buildFLACHeader(info.streamInfo, points)
	pieces = append([]piece{{data: header}}, pieces...)

	q := AudioQuality{
		Codec: "flac", Suffix: "flac", ContentType: "audio/flac",
		SampleRate: info.sampleRate, BitDepth: info.bitDepth, Channels: info.channels,
	}
	l := newStreamLayout(pieces, q)
	if info.totalSamples > 0 && info.sampleRate > 0 {
		secs := float64(info.totalSamples) / float64(info.sampleRate)
		l.quality.BitRate = int(math.Round(float64(frameBytes) * 8 / secs / 1000))
	}
	return l, nil
}

// ProbeQuality reports the format a track would stream in at the given
// quality, without probing every segment: the manifest and (for FLAC) the
// small init segment are enough. The bitrate is Tidal's declared average.
func (c *Client) ProbeQuality(ctx context.Context, trackID int, quality string) (*AudioQuality, error) {
	if q := StreamedQuality(trackID, quality); q != nil {
		return q, nil
	}
	track, err := c.trackManifest(ctx, trackID, quality)
	if err != nil {
		return nil, err
	}
	q := &AudioQuality{
		Codec: "aac", Suffix: "m4a", ContentType: "audio/mp4",
		SampleRate: track.sampleRate, Channels: 2, BitRate: track.bandwidth / 1000,
	}
	if track.codecs == "flac" {
		info, err := c.fetchStreamInfo(ctx, track.urls[0])
		if err != nil {
			return nil, err
		}
		q.Codec, q.Suffix, q.ContentType = "flac", "flac", "audio/flac"
		q.SampleRate, q.BitDepth, q.Channels = info.sampleRate, info.bitDepth, info.channels
	}
	return q, nil
}

func (c *Client) fetchStreamInfo(ctx context.Context, initURL string) (*flacInfo, error) {
	init, err := c.fetchBytes(ctx, initURL, 1<<20)
	if err != nil {
		return nil, err
	}
	return parseFLACInit(init)
}

func (c *Client) fetchBytes(ctx context.Context, u string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

var (
	startNumberRegex    = regexp.MustCompile(`startNumber="(\d+)"`)
	representationRegex = regexp.MustCompile(`<Representation\s[^>]*>`)
)

// parseDASHTrack expands a single-representation SegmentTemplate MPD.
func parseDASHTrack(mpd string) (*dashTrack, error) {
	if strings.Contains(mpd, "ContentProtection") {
		return nil, errors.New("tidal: manifest is DRM-protected")
	}
	if n := len(representationRegex.FindAllString(mpd, -1)); n != 1 {
		return nil, fmt.Errorf("tidal: expected one representation in manifest, found %d", n)
	}
	mInit := initRegex.FindStringSubmatch(mpd)
	mMedia := mediaRegex.FindStringSubmatch(mpd)
	if len(mInit) < 2 || len(mMedia) < 2 {
		return nil, errors.New("tidal: manifest has no segment template")
	}
	count := countDASHSegments(mpd)
	if count == 0 {
		return nil, errors.New("tidal: manifest has no segments")
	}
	start := 1
	if m := startNumberRegex.FindStringSubmatch(mpd); len(m) > 1 {
		start, _ = strconv.Atoi(m[1])
	}
	rep := parseXMLAttrs(representationRegex.FindString(mpd))
	unescape := func(s string) string { return strings.ReplaceAll(s, "&amp;", "&") }
	media := unescape(mMedia[1])
	t := &dashTrack{urls: make([]string, 0, count+1), codecs: rep["codecs"], id: rep["id"]}
	t.bandwidth, _ = strconv.Atoi(rep["bandwidth"])
	t.sampleRate, _ = strconv.Atoi(rep["audioSamplingRate"])
	t.urls = append(t.urls, unescape(mInit[1]))
	for i := 0; i < count; i++ {
		t.urls = append(t.urls, strings.ReplaceAll(media, "$Number$", strconv.Itoa(start+i)))
	}
	return t, nil
}

// --- MP4 / FLAC parsing ---

type flacInfo struct {
	streamInfo   []byte // the 34-byte STREAMINFO body
	sampleRate   int
	bitDepth     int
	channels     int
	totalSamples uint64
	maxBlockSize int
}

// mp4Box finds the first child box of the given type within b.
func mp4Box(b []byte, typ string) ([]byte, bool) {
	for off := 0; off+8 <= len(b); {
		size := int(binary.BigEndian.Uint32(b[off:]))
		hdr := 8
		if size == 1 {
			if off+16 > len(b) {
				return nil, false
			}
			size = int(binary.BigEndian.Uint64(b[off+8:]))
			hdr = 16
		} else if size == 0 {
			size = len(b) - off
		}
		if size < hdr || off+size > len(b) {
			return nil, false
		}
		if string(b[off+4:off+8]) == typ {
			return b[off+hdr : off+size], true
		}
		off += size
	}
	return nil, false
}

// mp4Path walks nested boxes; skip[i] bytes are skipped inside box i before
// its children (sample entries and full boxes have fixed fields first).
func mp4Path(b []byte, path []string, skip []int) ([]byte, bool) {
	cur := b
	for i, typ := range path {
		body, ok := mp4Box(cur, typ)
		if !ok || len(body) < skip[i] {
			return nil, false
		}
		cur = body[skip[i]:]
	}
	return cur, true
}

// parseFLACInit extracts the FLAC STREAMINFO from the init segment's dfLa box
// (moov/trak/mdia/minf/stbl/stsd/fLaC/dfLa).
func parseFLACInit(init []byte) (*flacInfo, error) {
	blocks, ok := mp4Path(init,
		[]string{"moov", "trak", "mdia", "minf", "stbl", "stsd", "fLaC", "dfLa"},
		[]int{0, 0, 0, 0, 0, 8, 28, 4})
	if !ok {
		return nil, errors.New("no dfLa box in init segment")
	}
	if len(blocks) < 4+34 || blocks[0]&0x7f != 0 {
		return nil, errors.New("dfLa does not start with STREAMINFO")
	}
	if n := int(blocks[1])<<16 | int(blocks[2])<<8 | int(blocks[3]); n != 34 {
		return nil, fmt.Errorf("STREAMINFO length %d", n)
	}
	si := blocks[4 : 4+34]
	v := binary.BigEndian.Uint64(si[10:18])
	info := &flacInfo{
		streamInfo:   append([]byte(nil), si...),
		maxBlockSize: int(binary.BigEndian.Uint16(si[2:4])),
		sampleRate:   int(v >> 44),
		channels:     int((v>>41)&7) + 1,
		bitDepth:     int((v>>36)&31) + 1,
		totalSamples: v & (1<<36 - 1),
	}
	if info.sampleRate == 0 || info.maxBlockSize == 0 {
		return nil, errors.New("invalid STREAMINFO")
	}
	return info, nil
}

type fragment struct {
	segSize      int64
	payloadStart int64 // offset of the FLAC frames within the segment
	payloadLen   int64
	baseTime     uint64 // tfdt: first sample number of the fragment
}

// fragmentProbeBytes covers moof plus the mdat header for any realistic
// segment (Tidal's moof is ~850 bytes at 192 kHz).
const fragmentProbeBytes = 8192

// probeFragment reads the head of a media segment: moof (for tfdt) and the
// mdat header (for where the FLAC frames start), plus the total size.
func probeFragment(ctx context.Context, client *http.Client, u string) (fragment, error) {
	head, total, err := rangeGet(ctx, client, u, 0, fragmentProbeBytes-1)
	if err != nil {
		return fragment{}, err
	}
	// Skip leading styp/sidx/prft boxes some packagers emit before moof.
	var lead int64
	for lead+8 <= int64(len(head)) && string(head[lead+4:lead+8]) != "moof" {
		typ := string(head[lead+4 : lead+8])
		if typ != "styp" && typ != "sidx" && typ != "prft" && typ != "emsg" {
			return fragment{}, fmt.Errorf("unexpected %q box before moof", typ)
		}
		lead += int64(binary.BigEndian.Uint32(head[lead:]))
	}
	if lead+16 > int64(len(head)) {
		return fragment{}, errors.New("no moof in segment head")
	}
	moofSize := int64(binary.BigEndian.Uint32(head[lead:]))
	if lead+moofSize+18 > int64(len(head)) {
		return fragment{}, fmt.Errorf("moof of %d bytes exceeds probe", moofSize)
	}
	traf, ok := mp4Path(head[lead:lead+moofSize], []string{"moof", "traf"}, []int{0, 0})
	if !ok {
		return fragment{}, errors.New("no traf in moof")
	}
	tfdt, ok := mp4Box(traf, "tfdt")
	if !ok || len(tfdt) < 8 {
		return fragment{}, errors.New("no tfdt in traf")
	}
	var base uint64
	if tfdt[0] == 1 {
		if len(tfdt) < 12 {
			return fragment{}, errors.New("short tfdt")
		}
		base = binary.BigEndian.Uint64(tfdt[4:12])
	} else {
		base = uint64(binary.BigEndian.Uint32(tfdt[4:8]))
	}
	m := head[lead+moofSize:]
	if string(m[4:8]) != "mdat" {
		return fragment{}, errors.New("moof is not followed by mdat")
	}
	mdatSize := int64(binary.BigEndian.Uint32(m))
	hdr := int64(8)
	if mdatSize == 1 {
		mdatSize = int64(binary.BigEndian.Uint64(m[8:16]))
		hdr = 16
	}
	start := lead + moofSize + hdr
	if lead+moofSize+mdatSize != total {
		return fragment{}, fmt.Errorf("segment is %d bytes, boxes add up to %d", total, lead+moofSize+mdatSize)
	}
	// FLAC frame sync code: 0xFFF8 (fixed blocksize) or 0xFFF9 (variable).
	if p := head[start:]; len(p) < 2 || p[0] != 0xFF || p[1]&0xFE != 0xF8 {
		return fragment{}, errors.New("mdat does not start with a FLAC frame")
	}
	return fragment{segSize: total, payloadStart: start, payloadLen: total - start, baseTime: base}, nil
}

type seekPoint struct {
	sample       uint64
	offset       uint64 // from the first frame
	frameSamples uint16
}

// buildFLACHeader returns "fLaC" + STREAMINFO + SEEKTABLE (last block).
func buildFLACHeader(streamInfo []byte, points []seekPoint) []byte {
	var b bytes.Buffer
	b.WriteString("fLaC")
	b.Write([]byte{0x00, 0, 0, 34}) // STREAMINFO, not last
	b.Write(streamInfo)
	n := 18 * len(points)
	b.Write([]byte{0x80 | 3, byte(n >> 16), byte(n >> 8), byte(n)}) // SEEKTABLE, last
	for _, p := range points {
		_ = binary.Write(&b, binary.BigEndian, p.sample)
		_ = binary.Write(&b, binary.BigEndian, p.offset)
		_ = binary.Write(&b, binary.BigEndian, p.frameSamples)
	}
	return b.Bytes()
}

// --- HTTP helpers ---

// probeAll runs probe over urls with bounded concurrency, returning results
// in order.
func probeAll(ctx context.Context, urls []string, probe func(ctx context.Context, i int, u string) (int64, error)) ([]int64, error) {
	out := make([]int64, len(urls))
	errs := make([]error, len(urls))
	sem := make(chan struct{}, 16)
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i], errs[i] = probe(ctx, i, u)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("tidal: probing segments: %w", err)
	}
	return out, nil
}

func probeSize(ctx context.Context, client *http.Client, u string) (int64, error) {
	_, total, err := rangeGet(ctx, client, u, 0, 0)
	return total, err
}

// rangeGet fetches bytes [from, to] of u and returns them with the resource's
// total size. A server that ignores Range (200) is handled too.
func rangeGet(ctx context.Context, client *http.Client, u string, from, to int64) ([]byte, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", from, to))
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
		total := parseContentRangeTotal(resp.Header.Get("Content-Range"))
		if total <= 0 {
			return nil, 0, fmt.Errorf("unparsable Content-Range %q", resp.Header.Get("Content-Range"))
		}
		b, err := io.ReadAll(io.LimitReader(resp.Body, to-from+1))
		return b, total, err
	case http.StatusOK:
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, 0, err
		}
		total := int64(len(b))
		if from >= total {
			return nil, total, nil
		}
		return b[from:min(to+1, total)], total, nil
	default:
		return nil, 0, &segmentHTTPError{status: resp.StatusCode}
	}
}

type segmentHTTPError struct{ status int }

func (e *segmentHTTPError) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

// segmentFetchTimeout bounds one piece download (a few seconds of audio,
// at most a few MB even for 24-bit/192 kHz).
const segmentFetchTimeout = 20 * time.Second

// pieceReader exposes a streamLayout as one io.ReadSeekCloser, so
// http.ServeContent can answer Range requests. It keeps the current piece in
// memory.
type pieceReader struct {
	ctx       context.Context
	client    *http.Client
	layout    *streamLayout
	onExpired func()

	pos    int64
	curIdx int
	cur    []byte
}

func (r *pieceReader) pieceAt(pos int64) int {
	offs := r.layout.offsets
	lo, hi := 0, len(offs)-1
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if offs[mid] <= pos {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

func (r *pieceReader) load(idx int) error {
	p := r.layout.pieces[idx]
	if p.data != nil {
		r.curIdx, r.cur = idx, p.data
		return nil
	}
	ctx, cancel := context.WithTimeout(r.ctx, segmentFetchTimeout)
	defer cancel()
	b, _, err := rangeGet(ctx, r.client, p.url, p.start, p.start+p.length-1)
	if err != nil {
		var he *segmentHTTPError
		if errors.As(err, &he) && (he.status == http.StatusForbidden || he.status == http.StatusGone) {
			// Signed URLs expired: make the next request resolve a fresh manifest.
			r.onExpired()
		}
		return fmt.Errorf("tidal: fetching segment %d: %w", idx, err)
	}
	if int64(len(b)) != p.length {
		r.onExpired()
		return fmt.Errorf("tidal: segment %d returned %d bytes, expected %d", idx, len(b), p.length)
	}
	r.curIdx, r.cur = idx, b
	return nil
}

func (r *pieceReader) Read(p []byte) (int, error) {
	if r.pos >= r.layout.size {
		return 0, io.EOF
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	idx := r.pieceAt(r.pos)
	if r.cur == nil || r.curIdx != idx {
		if err := r.load(idx); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.cur[r.pos-r.layout.offsets[idx]:])
	r.pos += int64(n)
	return n, nil
}

func (r *pieceReader) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = r.pos + offset
	case io.SeekEnd:
		abs = r.layout.size + offset
	default:
		return 0, errors.New("tidal: invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("tidal: negative position")
	}
	r.pos = abs
	return abs, nil
}

func (r *pieceReader) Close() error {
	r.cur = nil
	return nil
}
