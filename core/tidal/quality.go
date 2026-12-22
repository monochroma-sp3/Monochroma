package tidal

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
)

// Audio-format labels for Tidal tracks.
//
// Tidal's track metadata cannot say what a stream really is: audioQuality is
// capped by the client key ("LOSSLESS" even for hi-res masters, see
// manifest.go), and nothing in it gives the sample rate or bit depth. So a
// track is saved with an estimate from mediaMetadata.tags, and the exact
// values are filled in from the stream itself: by a background probe right
// after the track is imported (manifest + FLAC STREAMINFO, ~3 small requests),
// and again whenever it is actually streamed.
//
// An estimate never carries a size; a measured value always does. Size > 0 is
// therefore what marks a row as measured, so re-syncing a track (every search
// re-saves its results) keeps the measured values instead of reverting to the
// estimate.

// EstimateAudio guesses the format a track will stream in at the given
// quality, from Tidal's tags. The bit rate and, for hi-res, the sample rate
// stay 0 (unknown) until measured.
func EstimateAudio(t TidalTrack, quality string) model.AudioProperties {
	hires := slices.Contains(t.MediaMetadata.Tags, "HIRES_LOSSLESS") || t.AudioQuality == "HI_RES_LOSSLESS"
	lossless := hires || slices.Contains(t.MediaMetadata.Tags, "LOSSLESS") || t.AudioQuality == "LOSSLESS"
	aac := model.AudioProperties{Suffix: "m4a", Codec: "aac", BitRate: 320, SampleRate: 44100, Channels: 2}

	switch strings.ToUpper(quality) {
	case "HIGH":
		return aac
	case "LOW":
		aac.BitRate = 96
		return aac
	case "LOSSLESS":
		hires = false
	}
	switch {
	case hires:
		return model.AudioProperties{Suffix: "flac", Codec: "flac", BitDepth: 24, Channels: 2}
	case lossless:
		return model.AudioProperties{Suffix: "flac", Codec: "flac", BitDepth: 16, SampleRate: 44100, Channels: 2}
	default:
		return aac
	}
}

func (q AudioQuality) properties() model.AudioProperties {
	return model.AudioProperties{
		Suffix: q.Suffix, Codec: q.Codec, BitRate: q.BitRate,
		SampleRate: q.SampleRate, BitDepth: q.BitDepth, Channels: q.Channels, Size: q.Size,
	}
}

func setAudioProperties(mf *model.MediaFile, p model.AudioProperties) {
	mf.Suffix, mf.Codec, mf.BitRate = p.Suffix, p.Codec, p.BitRate
	mf.SampleRate, mf.BitDepth, mf.Channels = p.SampleRate, p.BitDepth, p.Channels
	mf.Size = p.Size
}

func audioPropertiesOf(mf *model.MediaFile) model.AudioProperties {
	return model.AudioProperties{
		Suffix: mf.Suffix, Codec: mf.Codec, BitRate: mf.BitRate,
		SampleRate: mf.SampleRate, BitDepth: mf.BitDepth, Channels: mf.Channels, Size: mf.Size,
	}
}

// SaveTrack stores a track built by TrackToMediaFile. If the row already holds
// measured audio properties of the same codec they are kept; otherwise the
// track is queued for measuring.
func SaveTrack(ctx context.Context, ds model.DataStore, mf *model.MediaFile) error {
	measured, err := saveTrackUnprobed(ctx, ds, mf)
	if err != nil {
		return err
	}
	if !measured {
		if id, err := strconv.Atoi(mf.ExternalID); err == nil {
			queueQualityProbe(ds, id)
		}
	}
	return nil
}

// saveTrackUnprobed is SaveTrack without the quality probe, which costs extra
// Tidal requests per track. It reports whether the row holds measured values.
func saveTrackUnprobed(ctx context.Context, ds model.DataStore, mf *model.MediaFile) (bool, error) {
	repo := ds.MediaFile(ctx)
	measured := false
	if old, err := repo.Get(mf.ID); err == nil && old.Size > 0 && old.Codec == mf.Codec && old.SampleRate > 0 {
		setAudioProperties(mf, audioPropertiesOf(old))
		measured = true
	}
	return measured, repo.Put(mf)
}

// RecordStreamedQuality updates a track's labels with the format it was just
// streamed in at the configured quality, when they differ.
func RecordStreamedQuality(ctx context.Context, ds model.DataStore, mf *model.MediaFile, trackID int) {
	q := StreamedQuality(trackID, conf.Server.Tidal.DefaultQuality)
	if q == nil {
		return
	}
	p := q.properties()
	if p == audioPropertiesOf(mf) {
		return
	}
	if err := ds.MediaFile(ctx).UpdateAudioProperties(mf.ID, p); err != nil {
		log.Warn(ctx, "Could not update Tidal track audio properties", "id", mf.ID, err)
		return
	}
	log.Debug(ctx, "Updated Tidal track audio properties from stream", "id", mf.ID,
		"codec", p.Codec, "sampleRate", p.SampleRate, "bitDepth", p.BitDepth, "bitRate", p.BitRate)
}

// --- background prober ---

const (
	probeWorkers = 3
	probeQueue   = 512
	probeTimeout = 20 * time.Second
)

var prober struct {
	once     sync.Once
	ch       chan probeJob
	mu       sync.Mutex
	inFlight map[int]bool
}

type probeJob struct {
	ds model.DataStore
	id int
}

func queueQualityProbe(ds model.DataStore, trackID int) {
	if !conf.Server.Tidal.Enabled {
		return
	}
	prober.once.Do(func() {
		prober.ch = make(chan probeJob, probeQueue)
		prober.inFlight = map[int]bool{}
		for range probeWorkers {
			go probeWorker()
		}
	})
	prober.mu.Lock()
	defer prober.mu.Unlock()
	if prober.inFlight[trackID] {
		return
	}
	select {
	case prober.ch <- probeJob{ds: ds, id: trackID}:
		prober.inFlight[trackID] = true
	default: // queue full: the track gets measured when it is streamed
	}
}

func probeWorker() {
	client := NewClient()
	for job := range prober.ch {
		probeOne(client, job)
		prober.mu.Lock()
		delete(prober.inFlight, job.id)
		prober.mu.Unlock()
	}
}

func probeOne(client *Client, job probeJob) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	quality := conf.Server.Tidal.DefaultQuality
	q, err := client.ProbeQuality(ctx, job.id, quality)
	if err != nil {
		log.Debug(ctx, "Tidal quality probe failed", "trackID", job.id, err)
		return
	}
	p := q.properties()
	if p.Size == 0 {
		p.Size = estimatedSize(ctx, job.ds, job.id, q.BitRate)
	}
	if err := job.ds.MediaFile(ctx).UpdateAudioProperties(TidalTrackID(job.id), p); err != nil {
		log.Debug(ctx, "Could not store Tidal track audio properties", "trackID", job.id, err)
	}
}

// estimatedSize derives a size from the declared bit rate and the duration.
// It is replaced by the exact size the first time the track is streamed.
func estimatedSize(ctx context.Context, ds model.DataStore, trackID, kbps int) int64 {
	mf, err := ds.MediaFile(ctx).Get(TidalTrackID(trackID))
	if err != nil || kbps <= 0 {
		return 1 // still marks the row as measured
	}
	return max(1, int64(float64(mf.Duration)*float64(kbps)*1000/8))
}
