package tidal

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/db"
	"github.com/navidrome/navidrome/model"
	"github.com/navidrome/navidrome/persistence"
)

// fakeCatalog serves artists whose releases have two tracks each; the second
// track credits a guest artist (ID 900).
type fakeCatalog struct {
	mu       sync.Mutex
	releases map[int][]int // artist -> album IDs
	fail     map[string]int
	calls    []string
}

func (f *fakeCatalog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/oauth2/token" {
		_, _ = w.Write([]byte(`{"access_token":"at","expires_in":3600}`))
		return
	}
	f.calls = append(f.calls, r.URL.Path)
	if f.fail[r.URL.Path] > 0 {
		f.fail[r.URL.Path]--
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	var id int
	var what string
	if n, _ := fmt.Sscanf(r.URL.Path, "/v1/albums/%d/%s", &id, &what); n == 2 {
		artist := map[string]any{"id": id / 1000, "name": "Artist"}
		_ = json.NewEncoder(w).Encode(map[string]any{"totalNumberOfItems": 2, "items": []any{
			map[string]any{"type": "track", "item": map[string]any{"id": id*10 + 1, "title": "One", "artist": artist}},
			map[string]any{"type": "track", "item": map[string]any{"id": id*10 + 2, "title": "Two", "artist": artist,
				"artists": []any{artist, map[string]any{"id": 900, "name": "Guest"}}}},
		}})
		return
	}
	if n, _ := fmt.Sscanf(r.URL.Path, "/v1/artists/%d/%s", &id, &what); n == 2 {
		all := f.releases[id]
		if r.URL.Query().Get("filter") != "" {
			all = nil
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		items := []any{}
		for _, al := range all[min(offset, len(all)):min(offset+limit, len(all))] {
			items = append(items, map[string]any{"id": al, "title": fmt.Sprintf("Album %d", al), "numberOfTracks": 2,
				"releaseDate": "2001-02-03", "artist": map[string]any{"id": id, "name": "Artist"}})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"totalNumberOfItems": len(all), "items": items})
		return
	}
	_, _ = fmt.Sscanf(r.URL.Path, "/v1/artists/%d", &id)
	_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "name": "Artist", "picture": "aa-bb"})
}

func (f *fakeCatalog) takeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

var initTestDB sync.Once

func setupDiscography(t *testing.T) (*fakeCatalog, *discographySyncer) {
	t.Helper()
	initTestDB.Do(func() {
		conf.Server.DbPath = "file:discography?mode=memory&cache=shared&_foreign_keys=on"
		db.Db().SetMaxOpenConns(1)
		db.Init(context.Background())
	})
	f := &fakeCatalog{releases: map[int][]int{}, fail: map[string]int{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	tokenPath := filepath.Join(t.TempDir(), "tok.json")
	if err := os.WriteFile(tokenPath, []byte(singleToken), 0o600); err != nil {
		t.Fatal(err)
	}
	oldAuth := tidalAuthURL
	tidalAuthURL = srv.URL + "/oauth2/token"
	t.Cleanup(func() { tidalAuthURL = oldAuth })
	c := NewClient()
	c.baseURL = srv.URL + "/v1"
	c.tokens = &tokenStore{path: tokenPath}
	s := newDiscographySyncer(persistence.New(db.Db()), c)
	s.pace, s.backoff = 0, 0
	return f, s
}

// drainQueue runs queued steps on this goroutine until the queue is empty.
func drainQueue(s *discographySyncer) {
	for step := s.next(); step != nil; step = s.next() {
		s.process(context.Background(), step)
	}
}

func artistStats(t *testing.T, s *discographySyncer, id int) model.ArtistStats {
	t.Helper()
	a, err := s.ds.Artist(context.Background()).Get(TidalArtistID(id))
	if err != nil {
		t.Fatalf("artist %d: %v", id, err)
	}
	return a.Stats[model.RoleArtist]
}

func TestDiscographyImportsEverythingOnce(t *testing.T) {
	f, s := setupDiscography(t)
	f.releases[1] = []int{1001, 1002, 1003}
	s.enqueue(1, false)
	drainQueue(s)

	if st := artistStats(t, s, 1); st.AlbumCount != 3 || st.SongCount != 6 {
		t.Errorf("artist stats = %+v, want 3 albums and 6 songs", st)
	}
	if st := artistStats(t, s, 900); st.AlbumCount != 3 || st.SongCount != 3 {
		t.Errorf("guest stats = %+v, want 3 albums and 3 songs", st)
	}
	mf, err := s.ds.MediaFile(context.Background()).Get(TidalTrackID(10011))
	if err != nil || mf.Year != 2001 {
		t.Errorf("track = %+v, %v; want year 2001", mf, err)
	}
	for _, c := range f.takeCalls() {
		if c == "/v1/artists/900" {
			t.Error("guest artists must not be crawled")
		}
	}

	// Recently synced: nothing is requested.
	s.enqueue(1, true)
	drainQueue(s)
	if calls := f.takeCalls(); len(calls) != 0 || len(s.pending) != 0 {
		t.Errorf("fresh artist requested %v, pending %d", calls, len(s.pending))
	}

	// Once stale, only the new release has its tracks fetched.
	key := discographyPropertyPrefix + "1"
	_ = s.ds.Property(context.Background()).Put(key, time.Now().Add(-48*time.Hour).UTC().Format(time.RFC3339))
	f.releases[1] = append(f.releases[1], 1004)
	s.enqueue(1, true)
	drainQueue(s)
	calls := f.takeCalls()
	if len(calls) != 4 || calls[3] != "/v1/albums/1004/items" {
		t.Errorf("refresh requested %v", calls)
	}
	if st := artistStats(t, s, 1); st.AlbumCount != 4 {
		t.Errorf("albums after refresh = %d, want 4", st.AlbumCount)
	}
}

func TestDiscographyFollowsPaging(t *testing.T) {
	f, s := setupDiscography(t)
	for i := range 250 {
		f.releases[2] = append(f.releases[2], 2000+i)
	}
	got, err := s.client.GetArtistReleases(context.Background(), 2)
	if err != nil || len(got) != 250 {
		t.Errorf("got %d releases, %v; want 250", len(got), err)
	}
}

func TestDiscographyRetriesAndForgetsFailures(t *testing.T) {
	f, s := setupDiscography(t)
	f.releases[3] = []int{3001, 3002}
	f.fail["/v1/albums/3001/items"] = 1
	s.enqueue(3, false)
	drainQueue(s)
	if st := artistStats(t, s, 3); st.AlbumCount != 2 {
		t.Errorf("albums = %d, want 2 after a retry", st.AlbumCount)
	}

	f.releases[4] = []int{4001, 4002}
	f.fail["/v1/albums/4001/items"] = 100
	s.enqueue(4, false)
	drainQueue(s)
	if st := artistStats(t, s, 4); st.AlbumCount != 1 {
		t.Errorf("albums = %d, want the one that worked", st.AlbumCount)
	}
	if v, _ := s.ds.Property(context.Background()).DefaultGet(discographyPropertyPrefix+"4", ""); v != "" {
		t.Error("an incomplete sync must not be recorded as done")
	}
	if len(s.pending) != 0 {
		t.Error("a failed artist must be queueable again")
	}
}

func TestDiscographyOpenedArtistJumpsTheQueue(t *testing.T) {
	f, s := setupDiscography(t)
	f.releases[5], f.releases[6], f.releases[7] = []int{5001, 5002}, []int{6001}, []int{7001}
	s.enqueue(5, false)
	s.enqueue(6, false)
	s.enqueue(tidalVariousArtistsID, false)
	s.process(context.Background(), s.next()) // releases of 5
	s.enqueue(7, true)
	s.enqueue(5, true) // already queued: promoted, ahead of 7

	var order []string
	for step := s.next(); step != nil; step = s.next() {
		name := strconv.Itoa(step.artist.id)
		if step.album != nil {
			name = strconv.Itoa(step.album.ID)
		}
		order = append(order, name)
		s.process(context.Background(), step)
	}
	if got, want := fmt.Sprint(order), "[5001 5002 7 7001 6 6001]"; got != want {
		t.Errorf("order = %v, want %v", got, want)
	}
}

func TestDiscographyWorkerStops(t *testing.T) {
	f, s := setupDiscography(t)
	f.releases[8] = []int{8001}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.run(ctx); close(done) }()
	s.enqueue(8, false)
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		n := len(s.pending)
		s.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if st := artistStats(t, s, 8); st.SongCount != 2 {
		t.Errorf("songs = %d, want 2", st.SongCount)
	}
}
