package tidal

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/utils/cache"
)

const (
	lyricsTimeout    = 10 * time.Second
	lyricsCacheSize  = 1000
	lyricsTTL        = 24 * time.Hour
	lyricsMissingTTL = time.Hour // tracks without lyrics may get them later
)

// LyricsProvider gets the lyrics of Tidal tracks on demand. Results, including
// "no lyrics", are kept in memory only.
type LyricsProvider struct {
	client *Client
	cache  cache.SimpleCache[int, model.LyricList]
}

func newLyricsProvider(client *Client) *LyricsProvider {
	return &LyricsProvider{
		client: client,
		cache: cache.NewSimpleCache[int, model.LyricList](cache.Options{
			SizeLimit:  lyricsCacheSize,
			DefaultTTL: lyricsTTL,
		}),
	}
}

// Lyrics returns the shared LyricsProvider.
var Lyrics = sync.OnceValue(func() *LyricsProvider {
	return newLyricsProvider(NewClient())
})

// GetLyrics returns the synced lyrics of a Tidal track, or the plain ones when
// Tidal has no timing for them. It returns nothing for tracks that are not
// from Tidal or have no lyrics.
func (p *LyricsProvider) GetLyrics(ctx context.Context, mf *model.MediaFile) (model.LyricList, error) {
	if !conf.Server.Tidal.Enabled || mf.ExternalSource != ExternalSourceTidal {
		return nil, nil
	}
	id, err := strconv.Atoi(mf.ExternalID)
	if err != nil {
		return nil, nil //nolint:nilerr // not a Tidal track ID: nothing to look up
	}
	if list, err := p.cache.Get(id); err == nil {
		return list, nil
	}

	reqCtx, cancel := context.WithTimeout(ctx, lyricsTimeout)
	defer cancel()
	resp, err := p.client.GetLyrics(reqCtx, id)
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
			log.Debug(ctx, "Tidal has no lyrics for track", "trackID", id, "title", mf.Title)
			_ = p.cache.AddWithTTL(id, nil, lyricsMissingTTL)
			return nil, nil
		}
		if ctx.Err() != nil { // the client moved on, e.g. skipped the song
			return nil, nil
		}
		return nil, err
	}

	list, err := toLyricList(resp.Lyrics)
	if err != nil {
		return nil, err
	}
	ttl := lyricsTTL
	if len(list) == 0 {
		ttl = lyricsMissingTTL
	}
	_ = p.cache.AddWithTTL(id, list, ttl)
	return list, nil
}

func toLyricList(data LyricsData) (model.LyricList, error) {
	text := data.Subtitles // LRC
	if strings.TrimSpace(text) == "" {
		text = data.Lyrics
	}
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	lyrics, err := model.ToLyrics("xxx", text)
	if err != nil {
		return nil, err
	}
	if lyrics.IsEmpty() {
		return nil, nil
	}
	return model.LyricList{*lyrics}, nil
}
