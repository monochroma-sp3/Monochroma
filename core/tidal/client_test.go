package tidal

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/navidrome/navidrome/conf"
)

// fakeTidal serves both the OAuth token endpoint and the catalog API.
type fakeTidal struct {
	refreshes   atomic.Int32
	reject401   atomic.Int32 // API calls left to answer with 401
	rotateTo    string       // refresh token to hand out on refresh, if set
	lastQuery   atomic.Value
	lastAuthHdr atomic.Value
}

func (f *fakeTidal) handler(t *testing.T) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "cid" || pass != "secret" {
			t.Errorf("token request without client basic auth: %q %q", user, pass)
		}
		_ = r.ParseForm()
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") == "" {
			t.Errorf("unexpected token form: %v", r.Form)
		}
		n := f.refreshes.Add(1)
		resp := map[string]any{"access_token": "at" + string(rune('0'+n)), "expires_in": 3600}
		if f.rotateTo != "" {
			resp["refresh_token"] = f.rotateTo
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/v1/search/tracks", func(w http.ResponseWriter, r *http.Request) {
		f.lastQuery.Store(r.URL.Query())
		f.lastAuthHdr.Store(r.Header.Get("Authorization"))
		if f.reject401.Load() > 0 {
			f.reject401.Add(-1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"limit":1,"offset":0,"totalNumberOfItems":1,"items":[{"id":42,"title":"Song","album":{"id":7,"cover":"aa-bb"}}]}`))
	})
	mux.HandleFunc("/v1/tracks/42/playbackinfo", func(w http.ResponseWriter, r *http.Request) {
		f.lastQuery.Store(r.URL.Query())
		_, _ = w.Write([]byte(`{"trackId":42,"manifestMimeType":"application/vnd.tidal.bts","manifest":"e30="}`))
	})
	return mux
}

func setupFake(t *testing.T, tokenJSON string) (*fakeTidal, *Client, string) {
	t.Helper()
	f := &fakeTidal{}
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "tok.json")
	if err := os.WriteFile(tokenPath, []byte(tokenJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	oldAuth, oldTokenFile, oldCC := tidalAuthURL, conf.Server.Tidal.TokenFile, conf.Server.Tidal.CountryCode
	tidalAuthURL = srv.URL + "/oauth2/token"
	conf.Server.Tidal.TokenFile = tokenPath
	conf.Server.Tidal.CountryCode = "IT"
	t.Cleanup(func() {
		tidalAuthURL, conf.Server.Tidal.TokenFile, conf.Server.Tidal.CountryCode = oldAuth, oldTokenFile, oldCC
	})

	c := NewClient()
	c.baseURL = srv.URL + "/v1"
	c.tokens = &tokenStore{path: tokenPath}
	return f, c, tokenPath
}

const singleToken = `{"access_token":"stale","refresh_token":"rt","userID":1,"client_ID":"cid","client_secret":"secret"}`

func TestSearchRefreshesTokenAndAddsCountry(t *testing.T) {
	f, c, _ := setupFake(t, singleToken)
	resp, err := c.SearchTracks(context.Background(), "q", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Data.Items) != 1 || resp.Data.Items[0].ID != 42 {
		t.Fatalf("unexpected response: %+v", resp.Data)
	}
	q := f.lastQuery.Load().(url.Values)
	if q["countryCode"][0] != "IT" || q["query"][0] != "q" {
		t.Errorf("unexpected query: %v", q)
	}
	// The access token stored in the file is never trusted.
	if got := f.lastAuthHdr.Load(); got != "Bearer at1" {
		t.Errorf("Authorization = %v, want refreshed token", got)
	}
	// A second call reuses the cached access token.
	if _, err := c.SearchTracks(context.Background(), "q", 1, 0); err != nil {
		t.Fatal(err)
	}
	if n := f.refreshes.Load(); n != 1 {
		t.Errorf("refreshes = %d, want 1", n)
	}
}

func TestUnauthorizedForcesOneRefresh(t *testing.T) {
	f, c, _ := setupFake(t, singleToken)
	f.reject401.Store(1)
	if _, err := c.SearchTracks(context.Background(), "q", 1, 0); err != nil {
		t.Fatal(err)
	}
	if n := f.refreshes.Load(); n != 2 {
		t.Errorf("refreshes = %d, want 2", n)
	}

	// A persistent 401 is surfaced instead of looping.
	f.reject401.Store(10)
	_, err := c.SearchTracks(context.Background(), "q", 1, 0)
	if apiErr, ok := err.(*apiError); !ok || apiErr.Status != http.StatusUnauthorized {
		t.Errorf("err = %v, want 401 apiError", err)
	}
}

func TestPlaybackInfoHasNoCountryCode(t *testing.T) {
	f, c, _ := setupFake(t, singleToken)
	resp, err := c.GetTrackStream(context.Background(), 42, "LOSSLESS")
	if err != nil {
		t.Fatal(err)
	}
	if resp.Data.ManifestMimeType != "application/vnd.tidal.bts" {
		t.Errorf("unexpected stream data: %+v", resp.Data)
	}
	q := f.lastQuery.Load().(url.Values)
	if _, ok := q["countryCode"]; ok || q["audioquality"][0] != "LOSSLESS" {
		t.Errorf("unexpected query: %v", q)
	}
}

func TestRotatedRefreshTokenIsPersisted(t *testing.T) {
	f, c, path := setupFake(t, `[`+singleToken+`]`)
	f.rotateTo = "rt2"
	if _, err := c.SearchTracks(context.Background(), "q", 1, 0); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	entries, err := parseTokenFile(data)
	if err != nil || len(entries) != 1 || entries[0].RefreshToken != "rt2" || entries[0].ClientSecret != "secret" {
		t.Fatalf("token file not updated correctly: %s (%v)", data, err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %v, want 0600", fi.Mode().Perm())
	}
}

func TestMissingTokenFile(t *testing.T) {
	_, c, path := setupFake(t, singleToken)
	_ = os.Remove(path)
	if _, err := c.SearchTracks(context.Background(), "q", 1, 0); err != ErrNoCredentials {
		t.Errorf("err = %v, want ErrNoCredentials", err)
	}
}

func TestMigrateLegacyToken(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	_ = os.MkdirAll("hifi-api", 0o755)
	_ = os.WriteFile(legacyTokenPath, []byte(`[`+singleToken+`]`), 0o600)

	old := conf.Server.Tidal.TokenFile
	conf.Server.Tidal.TokenFile = filepath.Join(dir, "data", "tidal_token.json")
	t.Cleanup(func() { conf.Server.Tidal.TokenFile = old })

	MigrateLegacyToken()
	data, err := os.ReadFile(conf.Server.Tidal.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := parseTokenFile(data); err != nil || entries[0].RefreshToken != "rt" {
		t.Errorf("migrated file wrong: %s (%v)", data, err)
	}
}
