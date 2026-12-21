package tidal

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/tests"
)

func TestManifestFormats(t *testing.T) {
	cases := map[string]string{
		"LOSSLESS":        "FLAC,AACLC",
		"HI_RES_LOSSLESS": "FLAC_HIRES,FLAC,AACLC",
		"HIGH":            "AACLC",
		"":                "FLAC_HIRES,FLAC,AACLC",
	}
	for q, want := range cases {
		if got := strings.Join(manifestFormats(q), ","); got != want {
			t.Errorf("manifestFormats(%q) = %s, want %s", q, got, want)
		}
	}
}

const testMPD = `<MPD><Period><AdaptationSet mimeType="audio/mp4">` +
	`<Representation id="FLAC_HIRES,96000,24" codecs="flac" bandwidth="3000000" audioSamplingRate="96000">` +
	`<SegmentTemplate timescale="96000" initialization="init.mp4?a=1&amp;b=2" media="seg/$Number$.mp4?a=1&amp;b=2" startNumber="1">` +
	`<SegmentTimeline><S d="4" r="1"/><S d="4"/></SegmentTimeline></SegmentTemplate></Representation>` +
	`</AdaptationSet></Period></MPD>`

func TestParseDASHTrack(t *testing.T) {
	tr, err := parseDASHTrack(testMPD)
	if err != nil {
		t.Fatal(err)
	}
	if err := tr.resolveURLs("https://cdn.example/x/manifest.mpd?token=t"); err != nil {
		t.Fatal(err)
	}
	want := "https://cdn.example/x/init.mp4?a=1&b=2 https://cdn.example/x/seg/1.mp4?a=1&b=2 " +
		"https://cdn.example/x/seg/2.mp4?a=1&b=2 https://cdn.example/x/seg/3.mp4?a=1&b=2"
	if got := strings.Join(tr.urls, " "); got != want {
		t.Errorf("urls = %s", got)
	}
	if tr.codecs != "flac" || tr.sampleRate != 96000 || tr.bandwidth != 3000000 {
		t.Errorf("track = %+v", tr)
	}
	drm := strings.Replace(testMPD, "<Representation", "<ContentProtection/><Representation", 1)
	if _, err := parseDASHTrack(drm); err == nil {
		t.Error("DRM manifest accepted")
	}
}

// TestNativeFLACRewrap packages real FLAC audio as FLAC-in-fragmented-MP4
// DASH with ffmpeg (the structure Tidal serves), re-wraps it, and checks the
// result is a valid FLAC whose decoded audio matches the embedded MD5, i.e.
// bit-perfect, and that seeking returns the same bytes.
func TestNativeFLACRewrap(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "flac"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not installed", bin)
		}
	}
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	run("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anoisesrc=d=9:r=96000:a=0.3",
		"-af", "aformat=sample_fmts=s32:channel_layouts=stereo",
		"-c:a", "flac", "-sample_fmt", "s32", "-bits_per_raw_sample", "24", "src.flac")
	run("ffmpeg", "-v", "error", "-i", "src.flac", "-c", "copy", "-strict", "-2", "-f", "dash",
		"-seg_duration", "2", "-use_template", "1", "-use_timeline", "1",
		"-init_seg_name", "init.m4s", "-media_seg_name", "seg-$Number$.m4s", "out.mpd")

	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()
	mpd, err := os.ReadFile(filepath.Join(dir, "out.mpd"))
	if err != nil {
		t.Fatal(err)
	}
	track, err := parseDASHTrack(string(mpd))
	if err != nil {
		t.Fatal(err)
	}
	if err := track.resolveURLs(srv.URL + "/out.mpd"); err != nil {
		t.Fatal(err)
	}

	c := &Client{httpClient: srv.Client(), streamClient: srv.Client()}
	layout, err := c.nativeFLACLayout(context.Background(), track)
	if err != nil {
		t.Fatal(err)
	}
	q := layout.quality
	if q.Codec != "flac" || q.Suffix != "flac" || q.ContentType != "audio/flac" ||
		q.SampleRate != 96000 || q.BitDepth != 24 || q.Channels != 2 || q.BitRate <= 0 || q.Size != layout.size {
		t.Errorf("quality = %+v", q)
	}

	r := &pieceReader{ctx: context.Background(), client: srv.Client(), layout: layout, onExpired: func() {}}
	whole, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(whole)) != layout.size {
		t.Fatalf("read %d bytes, layout says %d", len(whole), layout.size)
	}
	out := filepath.Join(dir, "rewrapped.flac")
	if err := os.WriteFile(out, whole, 0o600); err != nil {
		t.Fatal(err)
	}
	// flac -t decodes every frame and checks the audio against the MD5 in
	// STREAMINFO (Tidal's/ffmpeg's original), so passing means bit-perfect.
	run("flac", "-s", "-t", out)

	for _, off := range []int64{0, 1, 41, 42 + 10, layout.offsets[2] - 1, layout.offsets[2], layout.size / 2, layout.size - 1} {
		if _, err := r.Seek(off, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, 4096)
		n, err := io.ReadFull(r, buf)
		if err != nil && err != io.ErrUnexpectedEOF {
			t.Fatalf("read at %d: %v", off, err)
		}
		if !bytes.Equal(buf[:n], whole[off:min(off+4096, int64(len(whole)))]) {
			t.Errorf("bytes after Seek(%d) differ", off)
		}
	}
}

func TestPieceReaderExpiredURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	expired := false
	r := &pieceReader{
		ctx: context.Background(), client: srv.Client(),
		layout:    newStreamLayout([]piece{{url: srv.URL, length: 10}}, AudioQuality{}),
		onExpired: func() { expired = true },
	}
	if _, err := r.Read(make([]byte, 4)); err == nil || !expired {
		t.Errorf("err = %v, expired = %v; want an error and the layout dropped", err, expired)
	}
}

func TestEstimateAudio(t *testing.T) {
	hires := TidalTrack{AudioQuality: "LOSSLESS", MediaMetadata: MediaMetadata{Tags: []string{"LOSSLESS", "HIRES_LOSSLESS"}}}
	cd := TidalTrack{AudioQuality: "LOSSLESS", MediaMetadata: MediaMetadata{Tags: []string{"LOSSLESS"}}}
	atmos := TidalTrack{AudioQuality: "LOW", MediaMetadata: MediaMetadata{Tags: []string{"DOLBY_ATMOS"}}}

	if p := EstimateAudio(hires, "HI_RES_LOSSLESS"); p.Codec != "flac" || p.BitDepth != 24 || p.SampleRate != 0 || p.Size != 0 {
		t.Errorf("hires = %+v", p)
	}
	if p := EstimateAudio(hires, "LOSSLESS"); p.BitDepth != 16 || p.SampleRate != 44100 {
		t.Errorf("hires capped at LOSSLESS = %+v", p)
	}
	if p := EstimateAudio(cd, "HI_RES_LOSSLESS"); p.Suffix != "flac" || p.BitDepth != 16 || p.SampleRate != 44100 {
		t.Errorf("cd = %+v", p)
	}
	if p := EstimateAudio(atmos, "HI_RES_LOSSLESS"); p.Suffix != "m4a" || p.Codec != "aac" {
		t.Errorf("no lossless = %+v", p)
	}
	if p := EstimateAudio(hires, "HIGH"); p.Codec != "aac" || p.BitRate != 320 {
		t.Errorf("HIGH = %+v", p)
	}
}

// Re-syncing a track (every search re-saves its results) must keep measured
// audio properties rather than revert them to the estimate.
func TestSaveTrackKeepsMeasuredProperties(t *testing.T) {
	ctx := context.Background()
	ds := &tests.MockDataStore{}
	measured := model.AudioProperties{Suffix: "flac", Codec: "flac", BitRate: 5400, SampleRate: 192000, BitDepth: 24, Channels: 2, Size: 278277169}

	mf := model.MediaFile{ID: "tidal-track-1", ExternalSource: ExternalSourceTidal, ExternalID: "1"}
	setAudioProperties(&mf, measured)
	if err := ds.MediaFile(ctx).Put(&mf); err != nil {
		t.Fatal(err)
	}

	again := model.MediaFile{ID: "tidal-track-1", ExternalSource: ExternalSourceTidal, ExternalID: "1", Title: "new"}
	setAudioProperties(&again, model.AudioProperties{Suffix: "flac", Codec: "flac", BitDepth: 24, Channels: 2})
	if err := SaveTrack(ctx, ds, &again); err != nil {
		t.Fatal(err)
	}
	got, _ := ds.MediaFile(ctx).Get("tidal-track-1")
	if audioPropertiesOf(got) != measured || got.Title != "new" {
		t.Errorf("after re-sync: %+v", audioPropertiesOf(got))
	}

	// A codec change (e.g. quality set to HIGH) replaces them.
	aac := model.MediaFile{ID: "tidal-track-1", ExternalSource: ExternalSourceTidal, ExternalID: "1"}
	setAudioProperties(&aac, model.AudioProperties{Suffix: "m4a", Codec: "aac", BitRate: 320, SampleRate: 44100, Channels: 2})
	if err := SaveTrack(ctx, ds, &aac); err != nil {
		t.Fatal(err)
	}
	got, _ = ds.MediaFile(ctx).Get("tidal-track-1")
	if got.Codec != "aac" || got.Size != 0 {
		t.Errorf("after codec change: %+v", audioPropertiesOf(got))
	}
}
