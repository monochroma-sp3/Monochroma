package tidal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/navidrome/navidrome/conf"
	"github.com/navidrome/navidrome/log"
)

const (
	tidalDeviceURL    = "https://auth.tidal.com/v1/oauth2/device_authorization"
	tidalScope        = "r_usr+w_usr+w_sub"
	defaultTokenName  = "tidal_token.json"
	legacyTokenPath   = "hifi-api/token.json"
	tokenExpirySlack  = 60 * time.Second
	defaultExpiresSec = 3600
)

// tidalAuthURL is Tidal's OAuth token endpoint (a var so tests can stub it).
var tidalAuthURL = "https://auth.tidal.com/v1/oauth2/token"

// ErrNoCredentials is returned when no usable Tidal token is configured.
var ErrNoCredentials = errors.New("tidal: no credentials available; run `navidrome tidal login`")

// tokenEntry is one credential as stored on disk. The field names match the
// token.json written by hifi-api's tidal_auth.py, so an existing file can be
// reused as-is (and a file written here stays readable by hifi-api).
type tokenEntry struct {
	AccessToken  string `json:"access_token,omitempty"`
	RefreshToken string `json:"refresh_token"`
	UserID       any    `json:"userID,omitempty"`
	ClientID     string `json:"client_ID"`
	ClientSecret string `json:"client_secret"`
}

// credential is a tokenEntry plus its in-memory access token state. The access
// token stored in the file has an unknown expiry, so it is never trusted:
// the first request through each credential refreshes it.
type credential struct {
	entry tokenEntry

	mu          sync.Mutex
	accessToken string
	expiresAt   time.Time
}

// tokenStore loads credentials from the token file and keeps them fresh. It
// reloads the file when its mtime changes, so `navidrome tidal login` run
// against a live server takes effect without a restart.
type tokenStore struct {
	mu      sync.Mutex
	path    string
	modTime time.Time
	creds   []*credential
}

var (
	sharedStoreOnce sync.Once
	sharedStore     *tokenStore
)

func getTokenStore() *tokenStore {
	sharedStoreOnce.Do(func() {
		sharedStore = &tokenStore{path: TokenFilePath()}
	})
	return sharedStore
}

// TokenFilePath returns the configured token file, defaulting to
// <DataFolder>/tidal_token.json.
func TokenFilePath() string {
	if p := conf.Server.Tidal.TokenFile; p != "" {
		return p
	}
	return filepath.Join(conf.Server.DataFolder, defaultTokenName)
}

// MigrateLegacyToken copies hifi-api's token.json to the token file when the
// latter does not exist yet, so upgrading instances keep their Tidal login.
func MigrateLegacyToken() {
	dst := TokenFilePath()
	if _, err := os.Stat(dst); err == nil {
		return
	}
	data, err := os.ReadFile(legacyTokenPath)
	if err != nil {
		return
	}
	if _, err := parseTokenFile(data); err != nil {
		log.Warn("Tidal: ignoring unreadable legacy token file", "path", legacyTokenPath, err)
		return
	}
	if err := writeFileAtomic(dst, data); err != nil {
		log.Error("Tidal: could not migrate legacy token file", "from", legacyTokenPath, "to", dst, err)
		return
	}
	log.Info("Tidal: imported credentials from hifi-api", "from", legacyTokenPath, "to", dst)
}

func parseTokenFile(data []byte) ([]tokenEntry, error) {
	trimmed := strings.TrimSpace(string(data))
	if strings.HasPrefix(trimmed, "{") {
		var one tokenEntry
		if err := json.Unmarshal(data, &one); err != nil {
			return nil, err
		}
		return []tokenEntry{one}, nil
	}
	var many []tokenEntry
	if err := json.Unmarshal(data, &many); err != nil {
		return nil, err
	}
	return many, nil
}

// reload re-reads the token file if it changed. Caller holds s.mu.
func (s *tokenStore) reload() error {
	fi, err := os.Stat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			s.creds, s.modTime = nil, time.Time{}
			return ErrNoCredentials
		}
		return fmt.Errorf("tidal: reading token file: %w", err)
	}
	if fi.ModTime().Equal(s.modTime) && s.creds != nil {
		return nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return fmt.Errorf("tidal: reading token file: %w", err)
	}
	entries, err := parseTokenFile(data)
	if err != nil {
		return fmt.Errorf("tidal: parsing token file %s: %w", s.path, err)
	}

	// Keep the in-memory access tokens of credentials that survived the reload.
	old := make(map[string]*credential, len(s.creds))
	for _, c := range s.creds {
		old[c.entry.ClientID+":"+c.entry.RefreshToken] = c
	}
	creds := make([]*credential, 0, len(entries))
	for _, e := range entries {
		if e.RefreshToken == "" || e.ClientID == "" {
			continue
		}
		if c, ok := old[e.ClientID+":"+e.RefreshToken]; ok {
			creds = append(creds, c)
			continue
		}
		creds = append(creds, &credential{entry: e})
	}
	s.creds, s.modTime = creds, fi.ModTime()
	log.Debug("Tidal: loaded credentials", "path", s.path, "count", len(creds))
	return nil
}

// pick returns a random credential, spreading load across accounts like
// hifi-api did.
func (s *tokenStore) pick() (*credential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reload(); err != nil && len(s.creds) == 0 {
		return nil, err
	}
	if len(s.creds) == 0 {
		return nil, ErrNoCredentials
	}
	return s.creds[rand.IntN(len(s.creds))], nil
}

// persist writes a credential whose refresh token Tidal rotated back to disk.
func (s *tokenStore) persist(clientID, oldRefresh, newRefresh string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.path)
	if err != nil {
		log.Error("Tidal: could not persist rotated refresh token", err)
		return
	}
	entries, err := parseTokenFile(data)
	if err != nil {
		log.Error("Tidal: could not persist rotated refresh token", err)
		return
	}
	for i := range entries {
		if entries[i].ClientID == clientID && entries[i].RefreshToken == oldRefresh {
			entries[i].RefreshToken = newRefresh
		}
	}
	out, _ := json.MarshalIndent(entries, "", "    ")
	if err := writeFileAtomic(s.path, out); err != nil {
		log.Error("Tidal: could not persist rotated refresh token", err)
		return
	}
	if fi, err := os.Stat(s.path); err == nil {
		s.modTime = fi.ModTime()
	}
}

// token returns a valid access token for c, refreshing it when expired or
// when force is set.
func (s *tokenStore) token(ctx context.Context, hc *http.Client, c *credential, force bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !force && c.accessToken != "" && time.Now().Before(c.expiresAt) {
		return c.accessToken, nil
	}

	form := url.Values{
		"client_id":     {c.entry.ClientID},
		"refresh_token": {c.entry.RefreshToken},
		"grant_type":    {"refresh_token"},
		"scope":         {tidalScope},
	}
	tok, err := postTokenForm(ctx, hc, c.entry.ClientID, c.entry.ClientSecret, form)
	if err != nil {
		return "", err
	}
	c.accessToken = tok.AccessToken
	c.expiresAt = time.Now().Add(time.Duration(tok.ExpiresIn)*time.Second - tokenExpirySlack)
	if tok.RefreshToken != "" && tok.RefreshToken != c.entry.RefreshToken {
		old := c.entry.RefreshToken
		c.entry.RefreshToken = tok.RefreshToken
		s.persist(c.entry.ClientID, old, tok.RefreshToken)
	}
	return c.accessToken, nil
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
	User         struct {
		UserID any `json:"userId"`
	} `json:"user"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// postTokenForm posts to Tidal's OAuth token endpoint with HTTP Basic client
// authentication. Non-2xx responses are returned as *oauthError.
func postTokenForm(ctx context.Context, hc *http.Client, clientID, clientSecret string, form url.Values) (*tokenResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tidalAuthURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	setTidalHeaders(req)
	req.SetBasicAuth(clientID, clientSecret)

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("tidal: token request failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))

	var tok tokenResponse
	_ = json.Unmarshal(body, &tok)
	if resp.StatusCode != http.StatusOK {
		return nil, &oauthError{Status: resp.StatusCode, Code: tok.Error, Description: tok.ErrorDescription}
	}
	if tok.AccessToken == "" {
		return nil, fmt.Errorf("tidal: token response without access_token")
	}
	if tok.ExpiresIn <= 0 {
		tok.ExpiresIn = defaultExpiresSec
	}
	return &tok, nil
}

type oauthError struct {
	Status      int
	Code        string
	Description string
}

func (e *oauthError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("tidal: auth error %d: %s (%s)", e.Status, e.Code, e.Description)
	}
	return fmt.Sprintf("tidal: auth error %d", e.Status)
}

// userAgents mimics the Android client, which is what the stored client IDs
// belong to. Same list hifi-api used.
var userAgents = []string{
	"Dalvik/2.1.0 (Linux; U; Android 14; SM-S928B Build/AP2A.240905.003)",
	"Dalvik/2.1.0 (Linux; U; Android 14; Pixel 8 Pro Build/AP2A.240905.003)",
	"Dalvik/2.1.0 (Linux; U; Android 14; SM-G998B Build/UP1A.231005.007)",
	"Dalvik/2.1.0 (Linux; U; Android 13; SM-A546B Build/TP1A.220624.014)",
	"Dalvik/2.1.0 (Linux; U; Android 13; Pixel 7 Build/TQ3A.230901.001)",
	"Dalvik/2.1.0 (Linux; U; Android 13; SM-S911B Build/TP1A.220624.014)",
	"Dalvik/2.1.0 (Linux; U; Android 12; SM-G991B Build/SP1A.210812.016)",
	"Dalvik/2.1.0 (Linux; U; Android 12; Pixel 6 Build/SP2A.220405.004)",
	"Dalvik/2.1.0 (Linux; U; Android 14; OnePlus CPH2423 Build/AP2A.240905.003)",
	"Dalvik/2.1.0 (Linux; U; Android 13; moto g84 5G Build/U1TDS33.73-27)",
}

// setTidalHeaders sets the Android-client headers. Accept-Encoding is left to
// net/http so it keeps decompressing gzip transparently.
func setTidalHeaders(req *http.Request) {
	req.Header.Set("User-Agent", userAgents[rand.IntN(len(userAgents))])
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("X-Platform", "android")
	req.Header.Set("X-Tidal-Platform", "android")
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tidal-token-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
