package tidal

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/squirrel"
	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/log"
	"github.com/navidrome/navidrome/model"
)

// Background discography sync.
//
// Searches and album pages only import what they touch, so an artist would show
// a handful of releases. Artists found that way are queued here and a single
// worker imports everything they released, one album per step with a pause in
// between, so playback and searches keep Tidal's rate limit and SQLite's write
// lock to themselves.
//
// Artists credited on the imported releases are NOT queued: following them
// would end up crawling the whole Tidal catalog. They get their turn when they
// show up in a search or somebody opens them.

const (
	discographyPace       = 500 * time.Millisecond // pause between steps
	discographyBackoff    = 30 * time.Second       // pause after a failed step
	discographyAttempts   = 3
	discographyTimeout    = 2 * time.Minute // per step
	discographyMaxPending = 500             // artists; opened ones are always accepted

	// How old a finished sync may be before it is checked for new releases.
	discographyOpenedTTL = 24 * time.Hour
	discographySeenTTL   = 7 * 24 * time.Hour

	discographyPropertyPrefix = "TidalDiscography-"

	// tidalVariousArtistsID is Tidal's "Various Artists" placeholder.
	tidalVariousArtistsID = 2935
)

// Lanes, in the order they are served.
const (
	laneOpened   = iota // everything about artists a user has opened, latest first
	laneReleases        // release lists: quick, and enough to fill an artist page
	laneTracks
	laneCount
)

// artistSync is the progress of one queued artist. The worker owns it, except
// for opened, which is guarded by discographySyncer.mu.
type artistSync struct {
	id        int
	opened    bool
	remaining int // album steps left
	failed    bool
	touched   map[string]struct{} // artist IDs whose stats need a refresh
}

// discographyStep is one unit of work: listing an artist's releases when album
// is nil, or importing the tracks of that album.
type discographyStep struct {
	artist   *artistSync
	album    *TidalAlbum
	attempts int
}

type discographySyncer struct {
	ds      model.DataStore
	client  *Client
	pace    time.Duration
	backoff time.Duration

	mu      sync.Mutex
	lanes   [laneCount][]*discographyStep
	pending map[int]*artistSync
	wake    chan struct{}
}

func newDiscographySyncer(ds model.DataStore, client *Client) *discographySyncer {
	return &discographySyncer{
		ds:      ds,
		client:  client,
		pace:    discographyPace,
		backoff: discographyBackoff,
		pending: map[int]*artistSync{},
		wake:    make(chan struct{}, 1),
	}
}

var (
	discographyOnce sync.Once
	discography     *discographySyncer
)

func getDiscographySyncer(ds model.DataStore) *discographySyncer {
	discographyOnce.Do(func() {
		discography = newDiscographySyncer(ds, NewClient())
		go discography.run(context.Background())
	})
	return discography
}

func discographyEnabled() bool {
	return conf.Server.Tidal.Enabled && conf.Server.Tidal.SyncDiscography
}

// DiscoverArtists queues the discographies of artists that turned up in a
// search or an import. It returns immediately; artists synced recently are
// skipped by the worker.
func DiscoverArtists(ds model.DataStore, tidalIDs ...int) {
	if !discographyEnabled() {
		return
	}
	s := getDiscographySyncer(ds)
	for _, id := range tidalIDs {
		s.enqueue(id, false)
	}
}

// ArtistOpened moves an artist somebody is looking at to the front of the
// queue. IDs that are not Tidal artists are ignored. It returns immediately.
func ArtistOpened(ds model.DataStore, artistID string) {
	raw, ok := strings.CutPrefix(artistID, "tidal-artist-")
	if !ok || !discographyEnabled() {
		return
	}
	if id, err := strconv.Atoi(raw); err == nil {
		getDiscographySyncer(ds).enqueue(id, true)
	}
}

// discoverSearched queues the main artists of a search's results.
func discoverSearched(ds model.DataStore, tracks, artists, albums *SearchResponse) {
	var ids []int
	if artists != nil && artists.Data.Artists != nil {
		for _, a := range artists.Data.Artists.Items {
			ids = append(ids, a.ID)
		}
	}
	if tracks != nil {
		for _, t := range tracks.Data.Items {
			ids = append(ids, t.Artist.ID)
		}
	}
	if albums != nil && albums.Data.Albums != nil {
		for _, al := range albums.Data.Albums.Items {
			ids = append(ids, al.Artist.ID)
		}
	}
	DiscoverArtists(ds, ids...)
}

func (s *discographySyncer) enqueue(id int, opened bool) {
	if id <= 0 || id == tidalVariousArtistsID {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if a, ok := s.pending[id]; ok {
		if opened {
			s.promote(a)
		}
		return
	}
	if !opened && len(s.pending) >= discographyMaxPending {
		return // it is queued again the next time it is seen
	}
	a := &artistSync{id: id, opened: opened, touched: map[string]struct{}{TidalArtistID(id): {}}}
	s.pending[id] = a
	s.push(&discographyStep{artist: a})
}

// promote moves an artist's queued steps to the front. Callers hold mu.
func (s *discographySyncer) promote(a *artistSync) {
	a.opened = true
	var steps []*discographyStep
	for i := range s.lanes {
		s.lanes[i] = slices.DeleteFunc(s.lanes[i], func(st *discographyStep) bool {
			if st.artist == a {
				steps = append(steps, st)
				return true
			}
			return false
		})
	}
	s.push(steps...)
}

// push queues steps of one artist in the lane they belong to. Callers hold mu.
func (s *discographySyncer) push(steps ...*discographyStep) {
	if len(steps) == 0 {
		return
	}
	switch {
	case steps[0].artist.opened:
		s.lanes[laneOpened] = append(slices.Clone(steps), s.lanes[laneOpened]...)
	case steps[0].album == nil:
		s.lanes[laneReleases] = append(s.lanes[laneReleases], steps...)
	default:
		s.lanes[laneTracks] = append(s.lanes[laneTracks], steps...)
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *discographySyncer) next() *discographyStep {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, lane := range s.lanes {
		if len(lane) > 0 {
			step := lane[0]
			lane[0] = nil
			s.lanes[i] = lane[1:]
			return step
		}
	}
	return nil
}

func (s *discographySyncer) run(ctx context.Context) {
	for ctx.Err() == nil {
		step := s.next()
		if step == nil {
			select {
			case <-ctx.Done():
			case <-s.wake:
			}
			continue
		}
		pause := s.process(ctx, step)
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

// process runs one step and returns how long to wait before the next one.
func (s *discographySyncer) process(ctx context.Context, step *discographyStep) time.Duration {
	stepCtx, cancel := context.WithTimeout(ctx, discographyTimeout)
	defer cancel()

	a := step.artist
	if step.album == nil && s.isFresh(stepCtx, a) {
		s.forget(a)
		return 0
	}

	var err error
	if step.album == nil {
		err = s.syncReleases(stepCtx, a)
	} else {
		err = s.syncTracks(stepCtx, a, *step.album)
	}

	pause := s.pace
	var apiErr *apiError
	if err != nil && errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound {
		// Withdrawn from the catalog: nothing to retry.
		log.Debug(ctx, "Tidal discography item not found", "artistID", a.id, err)
		err = nil
	}
	if err != nil {
		pause = s.backoff
		step.attempts++
		log.Warn(ctx, "Tidal discography sync step failed", "artistID", a.id, "attempt", step.attempts, err)
		if step.attempts < discographyAttempts {
			s.retry(step)
			return pause
		}
		a.failed = true
	}
	if step.album != nil {
		a.remaining--
	}
	if a.remaining == 0 {
		s.finish(ctx, a)
	}
	return pause
}

// retry queues a failed step behind the others of its lane.
func (s *discographySyncer) retry(step *discographyStep) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lane := laneTracks
	if step.artist.opened {
		lane = laneOpened
	} else if step.album == nil {
		lane = laneReleases
	}
	s.lanes[lane] = append(s.lanes[lane], step)
}

func (s *discographySyncer) forget(a *artistSync) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, a.id)
}

func (s *discographySyncer) isFresh(ctx context.Context, a *artistSync) bool {
	value, err := s.ds.Property(ctx).DefaultGet(discographyPropertyPrefix+strconv.Itoa(a.id), "")
	if err != nil || value == "" {
		return false
	}
	syncedAt, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.opened {
		return time.Since(syncedAt) < discographyOpenedTTL
	}
	return time.Since(syncedAt) < discographySeenTTL
}

// syncReleases refreshes the artist's own data, stores all their releases and
// queues those whose tracks are not all in the database yet.
func (s *discographySyncer) syncReleases(ctx context.Context, a *artistSync) error {
	libraryID, err := GetOrCreateTidalLibrary(ctx, s.ds)
	if err != nil {
		return err
	}
	info, err := s.client.GetArtist(ctx, a.id)
	if err != nil {
		return err
	}
	if err := s.saveArtist(ctx, info.Artist, libraryID); err != nil {
		return err
	}
	releases, err := s.client.GetArtistReleases(ctx, a.id)
	if err != nil {
		return err
	}

	var steps []*discographyStep
	for _, al := range releases {
		complete, err := s.saveRelease(ctx, al, libraryID)
		if err != nil {
			return err
		}
		if !complete {
			steps = append(steps, &discographyStep{artist: a, album: &al})
		}
	}
	a.remaining = len(steps)
	log.Debug(ctx, "Tidal artist releases synced", "artist", info.Artist.Name, "artistID", a.id,
		"releases", len(releases), "toImport", len(steps))

	s.mu.Lock()
	defer s.mu.Unlock()
	s.push(steps...)
	return nil
}

// saveArtist creates the artist or updates its name and picture, leaving
// biography, uploaded image and the rest alone.
func (s *discographySyncer) saveArtist(ctx context.Context, ta TidalArtist, libraryID int) error {
	ref := TidalArtistRef{ID: ta.ID, Name: ta.Name}
	if ta.Picture != ta.SelectedAlbumCoverFallback { // covers don't come in the artist picture size
		ref.Picture = ta.Picture
	}
	if ref.ID == 0 || ref.Name == "" {
		return nil
	}
	artistID := TidalArtistID(ref.ID)
	current, err := s.ds.Artist(ctx).Get(artistID)
	if errors.Is(err, model.ErrNotFound) {
		return EnsureTidalArtist(ctx, s.ds, ref, libraryID)
	}
	if err != nil {
		return err
	}
	imageURL := TidalArtistImageURL(ref.Picture, 750)
	if imageURL == "" {
		imageURL = current.MediumImageUrl
	}
	if current.Name == ref.Name && current.MediumImageUrl == imageURL {
		return nil
	}
	current.Name, current.MediumImageUrl = ref.Name, imageURL
	return s.ds.Artist(ctx).Put(current, "name", "medium_image_url", "full_text", "search_normalized", "updated_at")
}

// saveRelease stores a release if it is new or changed on Tidal, and reports
// whether all its tracks are already in the database.
func (s *discographySyncer) saveRelease(ctx context.Context, al TidalAlbum, libraryID int) (bool, error) {
	albumID := TidalAlbumID(al.ID)
	want := AlbumToModel(al, libraryID)
	current, err := s.ds.Album(ctx).Get(albumID)
	if err != nil && !errors.Is(err, model.ErrNotFound) {
		return false, err
	}
	if err != nil || current.Name != want.Name || current.ReleaseDate != want.ReleaseDate ||
		current.SongCount != want.SongCount || current.AlbumArtist != want.AlbumArtist ||
		current.LargeImageUrl != want.LargeImageUrl {
		ensureAlbumArtists(ctx, s.ds, al, libraryID)
		if err := ensureTidalAlbumFull(ctx, s.ds, al, libraryID); err != nil && !isUniqueViolation(err) {
			return false, err
		}
	}
	tracks, err := s.ds.MediaFile(ctx).CountAll(model.QueryOptions{Filters: squirrel.Eq{"media_file.album_id": albumID}})
	if err != nil {
		return false, err
	}
	return tracks > 0 && tracks >= int64(al.NumberOfTracks), nil
}

func (s *discographySyncer) syncTracks(ctx context.Context, a *artistSync, al TidalAlbum) error {
	libraryID, err := GetOrCreateTidalLibrary(ctx, s.ds)
	if err != nil {
		return err
	}
	items, err := s.client.getAlbumItems(ctx, al.ID)
	if err != nil {
		return err
	}
	al.Items = slices.DeleteFunc(items, func(it AlbumItem) bool { return it.Type != "" && it.Type != "track" })
	// No quality probes: with whole discographies they would be thousands of
	// requests. Tracks are measured when their album is opened or played.
	_, err = importAlbum(ctx, s.ds, al, libraryID, a.touched,
		func(ctx context.Context, ds model.DataStore, mf *model.MediaFile) error {
			_, err := saveTrackUnprobed(ctx, ds, mf)
			return err
		})
	return err
}

// finish updates the counts of every artist involved and, if nothing failed,
// records the sync so it isn't repeated until it gets old.
func (s *discographySyncer) finish(ctx context.Context, a *artistSync) {
	defer s.forget(a)

	// A library scan drops the library link of artists that had no tracks at
	// that moment, which may have hit these while they were being imported.
	if libraryID, err := GetOrCreateTidalLibrary(ctx, s.ds); err == nil {
		for id := range a.touched {
			if err := s.ds.Library(ctx).AddArtist(libraryID, id); err != nil {
				log.Debug(ctx, "Could not link artist to the Tidal library", "artistID", id, err)
			}
		}
	}
	refreshArtistStats(ctx, s.ds, a.touched)

	if a.failed {
		return
	}
	key := discographyPropertyPrefix + strconv.Itoa(a.id)
	if err := s.ds.Property(ctx).Put(key, time.Now().UTC().Format(time.RFC3339)); err != nil {
		log.Warn(ctx, "Could not record Tidal discography sync", "artistID", a.id, err)
	}
	log.Debug(ctx, "Tidal discography synced", "artistID", a.id, "artistsTouched", len(a.touched))
}
