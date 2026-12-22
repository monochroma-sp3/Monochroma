package tidal

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/model"
)

func TestLyricsProvider(t *testing.T) {
	calls := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls[r.URL.Path]++
		switch r.URL.Path {
		case "/oauth2/token":
			_, _ = w.Write([]byte(`{"access_token":"at","expires_in":3600}`))
		case "/v1/tracks/1/lyrics":
			_, _ = w.Write([]byte(`{"lyrics":"One\nTwo","subtitles":"[00:01.50] One\n[00:02.00] \n[01:03.25] Two"}`))
		case "/v1/tracks/2/lyrics":
			_, _ = w.Write([]byte(`{"lyrics":"One\nTwo","subtitles":null}`))
		case "/v1/tracks/4/lyrics":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	tokenPath := filepath.Join(t.TempDir(), "tok.json")
	if err := os.WriteFile(tokenPath, []byte(singleToken), 0o600); err != nil {
		t.Fatal(err)
	}
	oldAuth, oldEnabled := tidalAuthURL, conf.Server.Tidal.Enabled
	tidalAuthURL, conf.Server.Tidal.Enabled = srv.URL+"/oauth2/token", true
	t.Cleanup(func() { tidalAuthURL, conf.Server.Tidal.Enabled = oldAuth, oldEnabled })

	c := NewClient()
	c.baseURL = srv.URL + "/v1"
	c.tokens = &tokenStore{path: tokenPath}
	p := newLyricsProvider(c)
	get := func(source, id string) (model.LyricList, error) {
		return p.GetLyrics(context.Background(), &model.MediaFile{ExternalSource: source, ExternalID: id})
	}

	for range 2 { // the second round must come from the cache
		list, err := get(ExternalSourceTidal, "1")
		if err != nil || len(list) != 1 || !list[0].Synced || len(list[0].Line) != 3 {
			t.Fatalf("synced lyrics = %+v, %v", list, err)
		}
		if l := list[0].Line[2]; *l.Start != 63250 || l.Value != "Two" {
			t.Errorf("last line = %d %q, want 63250 Two", *l.Start, l.Value)
		}
		list, err = get(ExternalSourceTidal, "2")
		if err != nil || len(list) != 1 || list[0].Synced || len(list[0].Line) != 2 {
			t.Errorf("plain lyrics = %+v, %v", list, err)
		}
		if list, err = get(ExternalSourceTidal, "3"); err != nil || len(list) != 0 {
			t.Errorf("missing lyrics = %+v, %v; want none", list, err)
		}
		if _, err = get(ExternalSourceTidal, "4"); err == nil {
			t.Error("server error was swallowed")
		}
		if list, err = get("", "1"); err != nil || len(list) != 0 {
			t.Errorf("local file = %+v, %v; want none", list, err)
		}
	}
	for path, want := range map[string]int{"1": 1, "2": 1, "3": 1, "4": 2} {
		if got := calls["/v1/tracks/"+path+"/lyrics"]; got != want {
			t.Errorf("track %s fetched %d times, want %d", path, got, want)
		}
	}
}
