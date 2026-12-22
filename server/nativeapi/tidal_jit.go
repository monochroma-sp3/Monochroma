package nativeapi

import (
	"encoding/json"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/core/tidal"
	"github.com/navidrome/navidrome/log"
	"golang.org/x/sync/errgroup"
)

// jitRecentQueries throttles identical JIT syncs so a single user keystroke that
// fires /song, /album, /artist in parallel doesn't trigger three Tidal searches
// per character. Entries expire after ttl.
type jitThrottle struct {
	mu   sync.Mutex
	seen map[string]time.Time
	ttl  time.Duration
}

var jitRecent = &jitThrottle{seen: map[string]time.Time{}, ttl: 10 * time.Second}

func (j *jitThrottle) shouldRun(key string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	if t, ok := j.seen[key]; ok && now.Sub(t) < j.ttl {
		return false
	}
	j.seen[key] = now
	// Opportunistic cleanup
	for k, t := range j.seen {
		if now.Sub(t) > j.ttl {
			delete(j.seen, k)
		}
	}
	return true
}

// tidalJITMiddleware intercepts REST list requests (e.g. GET /api/song?_filter=...)
// and syncs matching Tidal results into the DB before the request is served, so
// the default web UI can discover Tidal content on-demand.
func (api *Router) tidalJITMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conf.Server.Tidal.Enabled && r.Method == http.MethodGet {
			if q := extractFilterQuery(r); q != "" {
				if jitRecent.shouldRun(q) {
					ctx := r.Context()
					client := tidal.NewClient()
					if err := tidal.SyncSearch(ctx, api.ds, client, q, 20); err != nil {
						log.Debug(ctx, "REST JIT Tidal sync failed", "query", q, err)
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

// maxConcurrentAlbumSyncs bounds parallel Tidal album fetches per request.
const maxConcurrentAlbumSyncs = 4

// tidalAlbumJITMiddleware imports the full track list of any Tidal album being
// opened (GET /album/{id}) or listed (GET /song?album_id=...). Search only
// imports the tracks that matched the query, so without this an album shows
// just those. The Subsonic handlers do the same, but Feishin and the admin UI
// open albums through this API.
func (api *Router) tidalAlbumJITMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conf.Server.Tidal.Enabled && r.Method == http.MethodGet {
			if ids := requestedTidalAlbums(r); len(ids) > 0 {
				ctx := r.Context()
				client := tidal.NewClient()
				var g errgroup.Group
				g.SetLimit(maxConcurrentAlbumSyncs)
				for _, id := range ids {
					g.Go(func() error {
						if err := tidal.SyncAlbumOnce(ctx, api.ds, client, id); err != nil {
							log.Error(ctx, "Failed to JIT sync Tidal album tracks", "tidalID", id, err)
						}
						return nil
					})
				}
				_ = g.Wait()
			}
		}
		next.ServeHTTP(w, r)
	})
}

// tidalArtistOpenedMiddleware puts the discography of a Tidal artist being
// opened (GET /artist/{id}) at the front of the background sync queue. It never
// delays the request.
func (api *Router) tidalArtistOpenedMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			tidal.ArtistOpened(api.ds, path.Base(r.URL.Path))
		}
		next.ServeHTTP(w, r)
	})
}

// requestedTidalAlbums returns the Tidal IDs of the albums a request opens.
func requestedTidalAlbums(r *http.Request) []int {
	candidates := r.URL.Query()["album_id"]
	if dir, id := path.Split(strings.TrimSuffix(r.URL.Path, "/")); strings.HasSuffix(dir, "/album/") {
		candidates = append(candidates, id)
	}
	var ids []int
	for _, c := range candidates {
		if id, ok := tidal.ParseTidalAlbumID(c); ok && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// extractFilterQuery returns the user-typed search text from a REST list request.
// React-admin serializes filters as a JSON object in the `_filter` query param,
// e.g. `?_filter={"title":"radiohead"}` for songs, `{"name":"..."}` for albums/artists.
func extractFilterQuery(r *http.Request) string {
	raw := r.URL.Query().Get("_filter")
	if raw == "" {
		// Direct filter keys (e.g. title=radiohead) used by some clients
		for _, k := range []string{"title", "name"} {
			if v := strings.TrimSpace(r.URL.Query().Get(k)); v != "" {
				return v
			}
		}
		return ""
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return ""
	}
	for _, k := range []string{"title", "name"} {
		if v, ok := parsed[k].(string); ok {
			v = strings.TrimSpace(v)
			if v != "" && v != `""` {
				return v
			}
		}
	}
	return ""
}
