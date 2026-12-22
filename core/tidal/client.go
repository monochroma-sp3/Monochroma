package tidal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/log"
)

// Client calls Tidal's API (api.tidal.com) directly, authenticating with the
// OAuth credentials in the token file (see auth.go).
// httpClient has a bounded timeout for JSON API calls; streamClient has no
// overall timeout because http.Client.Timeout covers body reads too, which
// would kill any stream longer than the timeout while it's being consumed.
type Client struct {
	httpClient   *http.Client
	streamClient *http.Client
	baseURL      string
	tokens       *tokenStore
}

// Shared HTTP clients. We initialize once so every NewClient() call reuses
// the same connection pool — otherwise iOS AVPlayer, which opens many short
// Range requests, would keep dialing fresh TCP+TLS connections to the CDN.
var (
	sharedClientsOnce  sync.Once
	sharedHTTPClient   *http.Client
	sharedStreamClient *http.Client
)

func initSharedClients() {
	// streamTransport bounds connection and response-header time so a dead
	// CDN route surfaces an error instead of hanging past the AVPlayer
	// stall threshold. Body reads aren't covered here (that would cap the
	// whole download); the ranged reader polices those with stallTimeout.
	streamTransport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 8 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   10,
		ForceAttemptHTTP2:     true,
	}
	sharedHTTPClient = &http.Client{Timeout: 30 * time.Second}
	sharedStreamClient = &http.Client{Timeout: 0, Transport: streamTransport}
}

func NewClient() *Client {
	sharedClientsOnce.Do(initSharedClients)
	return &Client{
		httpClient:   sharedHTTPClient,
		streamClient: sharedStreamClient,
		baseURL:      tidalAPIBaseURL,
		tokens:       getTokenStore(),
	}
}

const (
	tidalAPIBaseURL     = "https://api.tidal.com/v1"
	rateLimitMaxRetries = 3
	rateLimitBaseDelay  = time.Second
	rateLimitMaxDelay   = 10 * time.Second
	albumItemsPageSize  = 100
	albumItemsMax       = 1000

	artistReleasesPageSize = 100
	artistReleasesMax      = 500
)

// apiError is a non-2xx answer from Tidal's API.
type apiError struct {
	Status int
	Body   string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("tidal: upstream returned %d: %s", e.Status, e.Body)
}

// countryCode returns the configured catalog region.
func countryCode() string {
	if cc := conf.Server.Tidal.CountryCode; cc != "" {
		return cc
	}
	return "US"
}

// doGet performs an authenticated GET against Tidal's API and decodes the
// JSON response into `out`. A 401 forces one token refresh and retry; a 429 is
// retried with exponential backoff (honouring Retry-After, capped at 10s).
// countryCode is added unless params already carry one, or skipCountry is set.
func (c *Client) doGet(ctx context.Context, path string, params url.Values, out any) error {
	return c.get(ctx, path, params, true, out)
}

func (c *Client) get(ctx context.Context, path string, params url.Values, withCountry bool, out any) error {
	return c.getURL(ctx, c.baseURL+path, params, withCountry, out)
}

// getURL is get for an absolute URL (e.g. the v2 openapi host).
func (c *Client) getURL(ctx context.Context, u string, params url.Values, withCountry bool, out any) error {
	path := u
	if params == nil {
		params = url.Values{}
	}
	if withCountry && params.Get("countryCode") == "" {
		params.Set("countryCode", countryCode())
	}
	if len(params) > 0 {
		u += "?" + params.Encode()
	}

	cred, err := c.tokens.pick()
	if err != nil {
		return err
	}
	token, err := c.tokens.token(ctx, c.httpClient, cred, false)
	if err != nil {
		return err
	}

	refreshed := false
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return fmt.Errorf("tidal: creating request: %w", err)
		}
		setTidalHeaders(req)
		req.Header.Set("Authorization", "Bearer "+token)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("tidal: request failed: %w", err)
		}

		switch {
		case resp.StatusCode == http.StatusUnauthorized && !refreshed:
			drain(resp)
			refreshed = true
			if token, err = c.tokens.token(ctx, c.httpClient, cred, true); err != nil {
				return err
			}
			continue
		case resp.StatusCode == http.StatusTooManyRequests && attempt < rateLimitMaxRetries:
			delay := retryDelay(attempt, resp.Header.Get("Retry-After"))
			drain(resp)
			log.Warn(ctx, "Tidal rate limited, retrying", "path", path, "delay", delay, "attempt", attempt+1)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			continue
		}

		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
			return &apiError{Status: resp.StatusCode, Body: string(body)}
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			return fmt.Errorf("tidal: decoding response: %w", err)
		}
		return nil
	}
}

func drain(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
	resp.Body.Close()
}

func retryDelay(attempt int, retryAfter string) time.Duration {
	delay := min(rateLimitBaseDelay<<attempt, rateLimitMaxDelay)
	if secs, err := strconv.ParseFloat(retryAfter, 64); err == nil && secs >= 0 {
		delay = min(delay, time.Duration(secs*float64(time.Second)))
	}
	return delay
}

func pagingParams(limit, offset int) url.Values {
	return url.Values{
		"limit":  {strconv.Itoa(limit)},
		"offset": {strconv.Itoa(offset)},
	}
}

// SearchTracks searches for tracks on Tidal.
func (c *Client) SearchTracks(ctx context.Context, query string, limit, offset int) (*SearchResponse, error) {
	params := pagingParams(limit, offset)
	params.Set("query", query)
	var resp SearchResponse
	err := c.doGet(ctx, "/search/tracks", params, &resp.Data)
	return &resp, err
}

// SearchAlbums searches for albums on Tidal.
func (c *Client) SearchAlbums(ctx context.Context, query string, limit, offset int) (*SearchResponse, error) {
	params := pagingParams(limit, offset)
	params.Set("query", query)
	params.Set("types", "ALBUMS")
	var resp SearchResponse
	err := c.doGet(ctx, "/search/top-hits", params, &resp.Data)
	return &resp, err
}

// SearchArtists searches for artists on Tidal.
func (c *Client) SearchArtists(ctx context.Context, query string, limit, offset int) (*SearchResponse, error) {
	params := pagingParams(limit, offset)
	params.Set("query", query)
	params.Set("types", "ARTISTS")
	var resp SearchResponse
	err := c.doGet(ctx, "/search/top-hits", params, &resp.Data)
	return &resp, err
}

// GetTrackInfo gets detailed info about a track.
func (c *Client) GetTrackInfo(ctx context.Context, id int) (*TrackInfoResponse, error) {
	var resp TrackInfoResponse
	err := c.doGet(ctx, fmt.Sprintf("/tracks/%d", id), nil, &resp.Data)
	return &resp, err
}

// GetTrackStream gets the playback info (manifest/URL) for a track.
func (c *Client) GetTrackStream(ctx context.Context, id int, quality string) (*TrackStreamResponse, error) {
	if quality == "" {
		quality = conf.Server.Tidal.DefaultQuality
	}
	params := url.Values{
		"audioquality":      {quality},
		"playbackmode":      {"STREAM"},
		"assetpresentation": {"FULL"},
		"immersiveaudio":    {"false"},
	}
	var resp TrackStreamResponse
	err := c.get(ctx, fmt.Sprintf("/tracks/%d/playbackinfo", id), params, false, &resp.Data)
	return &resp, err
}

// GetAlbum gets album details including all tracks.
func (c *Client) GetAlbum(ctx context.Context, id int) (*AlbumResponse, error) {
	var resp AlbumResponse
	if err := c.doGet(ctx, fmt.Sprintf("/albums/%d", id), nil, &resp.Data); err != nil {
		return &resp, err
	}
	items, err := c.getAlbumItems(ctx, id)
	resp.Data.Items = items
	return &resp, err
}

// getAlbumItems pages through an album's items until all are fetched.
func (c *Client) getAlbumItems(ctx context.Context, id int) ([]AlbumItem, error) {
	var all []AlbumItem
	for offset := 0; offset < albumItemsMax; offset += albumItemsPageSize {
		var page struct {
			TotalNumberOfItems int         `json:"totalNumberOfItems"`
			Items              []AlbumItem `json:"items"`
		}
		err := c.doGet(ctx, fmt.Sprintf("/albums/%d/items", id), pagingParams(albumItemsPageSize, offset), &page)
		if err != nil {
			return all, err
		}
		all = append(all, page.Items...)
		if len(page.Items) < albumItemsPageSize || len(all) >= page.TotalNumberOfItems {
			break
		}
	}
	return all, nil
}

// GetArtist gets basic artist metadata.
func (c *Client) GetArtist(ctx context.Context, id int) (*ArtistResponse, error) {
	var resp ArtistResponse
	if err := c.doGet(ctx, fmt.Sprintf("/artists/%d", id), nil, &resp.Artist); err != nil {
		return &resp, err
	}
	if resp.Artist.Picture == "" && resp.Artist.SelectedAlbumCoverFallback != "" {
		resp.Artist.Picture = resp.Artist.SelectedAlbumCoverFallback
	}
	if resp.Artist.Picture != "" {
		resp.Cover = &ArtistCover{
			ID:   resp.Artist.ID,
			Name: resp.Artist.Name,
			URL:  TidalArtistImageURL(resp.Artist.Picture, 750),
		}
	}
	return &resp, nil
}

// GetArtistReleases gets every album, EP and single of an artist, up to
// artistReleasesMax of each. Unlike GetArtistAlbums it follows the paging and
// fails if any page does, so a nil error means the list is complete.
func (c *Client) GetArtistReleases(ctx context.Context, id int) ([]TidalAlbum, error) {
	var all []TidalAlbum
	seen := map[int]bool{}
	for _, filter := range []string{"", "EPSANDSINGLES"} {
		for offset := 0; ; offset += artistReleasesPageSize {
			if offset >= artistReleasesMax {
				log.Warn(ctx, "Tidal artist has too many releases, list truncated", "artistID", id, "filter", filter, "max", artistReleasesMax)
				break
			}
			params := pagingParams(artistReleasesPageSize, offset)
			if filter != "" {
				params.Set("filter", filter)
			}
			var page struct {
				TotalNumberOfItems int          `json:"totalNumberOfItems"`
				Items              []TidalAlbum `json:"items"`
			}
			if err := c.doGet(ctx, fmt.Sprintf("/artists/%d/albums", id), params, &page); err != nil {
				return nil, err
			}
			for _, al := range page.Items {
				if al.ID != 0 && !seen[al.ID] {
					seen[al.ID] = true
					all = append(all, al)
				}
			}
			if len(page.Items) == 0 || offset+artistReleasesPageSize >= page.TotalNumberOfItems {
				break
			}
		}
	}
	return all, nil
}

// GetArtistAlbums gets an artist's albums and EPs/singles. With skipTracks it
// adds the artist's top tracks; otherwise it collects every track of every
// release (one request per release, so this is expensive).
func (c *Client) GetArtistAlbums(ctx context.Context, id int, skipTracks bool) (*ArtistAlbumsResponse, error) {
	var resp ArtistAlbumsResponse
	path := fmt.Sprintf("/artists/%d/albums", id)
	seen := map[int]bool{}
	for _, filter := range []string{"", "EPSANDSINGLES"} {
		params := url.Values{"limit": {"100"}}
		if filter != "" {
			params.Set("filter", filter)
		}
		var page AlbumPaging
		if err := c.doGet(ctx, path, params, &page); err != nil {
			log.Warn(ctx, "Tidal: error fetching artist releases", "artistID", id, "filter", filter, err)
			continue
		}
		for _, al := range page.Items {
			if al.ID != 0 && !seen[al.ID] {
				seen[al.ID] = true
				resp.Albums.Items = append(resp.Albums.Items, al)
			}
		}
	}

	if skipTracks {
		var top struct {
			Items []TidalTrack `json:"items"`
		}
		params := url.Values{"limit": {"15"}}
		if err := c.doGet(ctx, fmt.Sprintf("/artists/%d/toptracks", id), params, &top); err != nil {
			log.Warn(ctx, "Tidal: error fetching top tracks", "artistID", id, err)
		}
		resp.Tracks = top.Items
		return &resp, nil
	}

	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		sem = make(chan struct{}, 4)
	)
	trackLists := make([][]TidalTrack, len(resp.Albums.Items))
	for i, al := range resp.Albums.Items {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			items, err := c.getAlbumItems(ctx, al.ID)
			if err != nil {
				return
			}
			tracks := make([]TidalTrack, 0, len(items))
			for _, it := range items {
				if it.Type == "" || it.Type == "track" {
					tracks = append(tracks, it.Item)
				}
			}
			mu.Lock()
			trackLists[i] = tracks
			mu.Unlock()
		}()
	}
	wg.Wait()
	for _, t := range trackLists {
		resp.Tracks = append(resp.Tracks, t...)
	}
	return &resp, nil
}

// GetCoverArt gets cover art URLs for a track.
func (c *Client) GetCoverArt(ctx context.Context, id int) (*CoverResponse, error) {
	info, err := c.GetTrackInfo(ctx, id)
	if err != nil {
		return nil, err
	}
	album := info.Data.Album
	if album.Cover == "" {
		return nil, &apiError{Status: http.StatusNotFound, Body: "cover not found"}
	}
	name := album.Title
	if name == "" {
		name = info.Data.Title
	}
	entryID := album.ID
	if entryID == 0 {
		entryID = id
	}
	return &CoverResponse{Covers: []CoverEntry{{
		ID:      entryID,
		Name:    name,
		URL1280: TidalCoverURL(album.Cover, 1280),
		URL640:  TidalCoverURL(album.Cover, 640),
		URL80:   TidalCoverURL(album.Cover, 80),
	}}}, nil
}

// GetLyrics gets lyrics for a track.
func (c *Client) GetLyrics(ctx context.Context, id int) (*LyricsResponse, error) {
	params := url.Values{"locale": {"en_US"}, "deviceType": {"BROWSER"}}
	var resp LyricsResponse
	err := c.doGet(ctx, fmt.Sprintf("/tracks/%d/lyrics", id), params, &resp.Lyrics)
	return &resp, err
}

// GetRecommendations gets track recommendations based on a track ID.
func (c *Client) GetRecommendations(ctx context.Context, id int) (*RecommendationsResponse, error) {
	params := url.Values{"limit": {"20"}}
	var resp RecommendationsResponse
	err := c.doGet(ctx, fmt.Sprintf("/tracks/%d/recommendations", id), params, &resp.Data)
	return &resp, err
}

// StreamAudio fetches the raw audio stream for a Tidal track.
// It returns:
//   - body: the HTTP response body (caller must close)
//   - seeker: non-nil when the stream supports seeking (BTS/direct file). http.ServeContent
//     uses this to serve Range requests, which iOS AVPlayer (Arpeggi) requires.
//   - contentType / size: metadata for response headers (size==0 means unknown, e.g. DASH).
func (c *Client) StreamAudio(ctx context.Context, trackID int, quality string) (io.ReadCloser, io.Seeker, string, int64, error) {
	if quality == "" {
		quality = conf.Server.Tidal.DefaultQuality
	}

	// Preferred path: trackManifests delivers the lossless formats that
	// playbackinfo only pretends to (see manifest.go).
	body, seeker, ct, size, err := c.streamViaManifest(ctx, trackID, quality)
	if err == nil {
		return body, seeker, ct, size, nil
	}
	if ctx.Err() != nil {
		return nil, nil, "", 0, ctx.Err()
	}
	log.Warn(ctx, "Tidal trackManifests failed, falling back to playbackinfo (may be lossy)",
		"trackID", trackID, "quality", quality, err)

	streamResp, err := c.GetTrackStream(ctx, trackID, quality)
	if err != nil {
		return nil, nil, "", 0, fmt.Errorf("tidal: getting stream info: %w", err)
	}
	if got := streamResp.Data.AudioQuality; got == "HIGH" || got == "LOW" {
		log.Warn(ctx, "Tidal served lossy audio", "trackID", trackID, "requested", quality, "received", got)
	}

	if streamResp.Data.ManifestMimeType == "application/dash+xml" {
		log.Debug(ctx, "Streaming Tidal DASH track", "trackID", trackID, "quality", quality,
			"audioQuality", streamResp.Data.AudioQuality)
		r, ct, err := ExtractDASHStream(ctx, streamResp.Data.Manifest, c.streamClient)
		if err != nil {
			return nil, nil, "", 0, fmt.Errorf("tidal: dash extraction: %w", err)
		}
		// DASH is segmented; size is unknown and seeking isn't supported here.
		return r, nil, ct, 0, nil
	}

	audioURL, contentType, err := streamResp.Data.ExtractAudioURL()
	if err != nil {
		return nil, nil, "", 0, fmt.Errorf("tidal: extracting audio URL: %w", err)
	}

	log.Debug(ctx, "Streaming Tidal track", "trackID", trackID, "quality", quality,
		"audioQuality", streamResp.Data.AudioQuality, "contentType", contentType)

	rr, err := newHTTPRangeReader(ctx, c.streamClient, audioURL)
	if err != nil {
		return nil, nil, "", 0, fmt.Errorf("tidal: opening ranged reader: %w", err)
	}
	return rr, rr, contentType, rr.Size(), nil
}
