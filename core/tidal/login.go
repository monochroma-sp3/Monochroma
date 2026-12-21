package tidal

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// keysGistURL is the public list of Tidal client IDs that hifi-api's
// tidal_auth.py used for the device login. It is fetched only by
// `navidrome tidal login`, and only when no client ID is given explicitly.
const keysGistURL = "https://api.github.com/gists/48d01f5a24b4b7b37f19443977c22cd6"

// builtinKey is the Tidal app client key that hifi-api's tidal_auth.py ships
// (base64-encoded there too). It is a public app key, not a user secret: it
// only identifies the client during the device login; the account itself is
// authorised by the user approving the link.
var builtinKey = ClientKey{
	ID:     mustB64("ZlgySnhkbW50WldLMGl4VA=="),
	Secret: mustB64("MU5tNUFmREFqeHJnSkZKYktOV0xlQXlLR1ZHbUlOdVhQUExIVlhBdnhBZz0="),
}

func mustB64(s string) string {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// ClientKey is a Tidal OAuth client ID/secret pair.
type ClientKey struct {
	ID     string
	Secret string
}

// LoginKeys returns the client keys to try for the device login, like
// tidal_auth.py: the built-in key plus the hi-res capable keys from the public
// gist (shuffled together), then the other gist keys. If the gist cannot be
// fetched, the built-in key alone is used.
func LoginKeys(ctx context.Context) []ClientKey {
	keys, err := fetchGistKeys(ctx)
	if err != nil {
		return []ClientKey{builtinKey}
	}
	return keys
}

func fetchGistKeys(ctx context.Context) ([]ClientKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, keysGistURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching client keys: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetching client keys: HTTP %d", resp.StatusCode)
	}
	var gist struct {
		Files map[string]struct {
			Content string `json:"content"`
		} `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&gist); err != nil {
		return nil, fmt.Errorf("decoding gist: %w", err)
	}
	file, ok := gist.Files["tidal-api-key.json"]
	if !ok {
		return nil, errors.New("gist has no tidal-api-key.json")
	}
	var keys struct {
		Keys []struct {
			ClientID     string `json:"clientId"`
			ClientSecret string `json:"clientSecret"`
			Valid        string `json:"valid"`
			Formats      string `json:"formats"`
		} `json:"keys"`
	}
	if err := json.Unmarshal([]byte(file.Content), &keys); err != nil {
		return nil, fmt.Errorf("decoding key list: %w", err)
	}
	hifi := []ClientKey{builtinKey}
	var other []ClientKey
	for _, k := range keys.Keys {
		if k.Valid != "True" || k.ClientID == "" {
			continue
		}
		ck := ClientKey{ID: k.ClientID, Secret: k.ClientSecret}
		if strings.Contains(strings.ToLower(k.Formats), "hifi") {
			hifi = append(hifi, ck)
		} else {
			other = append(other, ck)
		}
	}
	rand.Shuffle(len(hifi), func(i, j int) { hifi[i], hifi[j] = hifi[j], hifi[i] })
	rand.Shuffle(len(other), func(i, j int) { other[i], other[j] = other[j], other[i] })
	return append(hifi, other...), nil
}

// DeviceAuthorization is Tidal's answer to a device login request.
type DeviceAuthorization struct {
	DeviceCode              string `json:"deviceCode"`
	UserCode                string `json:"userCode"`
	VerificationURI         string `json:"verificationUri"`
	VerificationURIComplete string `json:"verificationUriComplete"`
	ExpiresIn               int    `json:"expiresIn"`
	Interval                int    `json:"interval"`
}

// StartDeviceLogin requests a device code, trying each key until Tidal
// accepts one. It returns the key that worked.
func StartDeviceLogin(ctx context.Context, keys []ClientKey) (*DeviceAuthorization, ClientKey, error) {
	var lastErr error
	for _, k := range keys {
		form := url.Values{"client_id": {k.ID}, "scope": {tidalScope}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tidalDeviceURL, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, ClientKey{}, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		setTidalHeaders(req)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("client %s: HTTP %d", k.ID, resp.StatusCode)
			continue
		}
		var da DeviceAuthorization
		if err := json.Unmarshal(body, &da); err != nil || da.DeviceCode == "" {
			lastErr = fmt.Errorf("client %s: bad device authorization response", k.ID)
			continue
		}
		// Some keys get a device code but have a secret Tidal no longer
		// accepts, which only shows when polling for the token. Probe once
		// now: a usable key answers "authorization_pending".
		_, err = postTokenForm(ctx, http.DefaultClient, k.ID, k.Secret, deviceTokenForm(k, &da))
		var oe *oauthError
		if !errors.As(err, &oe) || oe.Code != "authorization_pending" {
			lastErr = fmt.Errorf("client %s: token endpoint refused the key: %v", k.ID, err)
			continue
		}
		return &da, k, nil
	}
	if lastErr == nil {
		lastErr = errors.New("no client keys to try")
	}
	return nil, ClientKey{}, fmt.Errorf("device login refused by every client key: %w", lastErr)
}

// WaitForDeviceLogin polls until the user approves the device code, then
// appends the resulting credential to the token file.
func WaitForDeviceLogin(ctx context.Context, da *DeviceAuthorization, key ClientKey) error {
	interval := time.Duration(max(da.Interval, 2)) * time.Second
	expires := time.Duration(max(da.ExpiresIn, 60)) * time.Second
	ctx, cancel := context.WithTimeout(ctx, expires)
	defer cancel()

	form := deviceTokenForm(key, da)
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("login not completed in time: %w", ctx.Err())
		case <-time.After(interval):
		}
		tok, err := postTokenForm(ctx, http.DefaultClient, key.ID, key.Secret, form)
		var oe *oauthError
		if errors.As(err, &oe) {
			switch oe.Code {
			case "authorization_pending":
				continue
			case "slow_down":
				interval += 2 * time.Second
				continue
			}
			return err
		}
		if err != nil {
			return err
		}
		if tok.RefreshToken == "" {
			return errors.New("tidal returned no refresh token")
		}
		return saveTokenEntry(tokenEntry{
			AccessToken:  tok.AccessToken,
			RefreshToken: tok.RefreshToken,
			UserID:       tok.User.UserID,
			ClientID:     key.ID,
			ClientSecret: key.Secret,
		})
	}
}

func deviceTokenForm(key ClientKey, da *DeviceAuthorization) url.Values {
	return url.Values{
		"client_id":   {key.ID},
		"scope":       {tidalScope},
		"device_code": {da.DeviceCode},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
}

// saveTokenEntry adds e to the token file, replacing an entry with the same
// client ID and refresh token.
func saveTokenEntry(e tokenEntry) error {
	path := TokenFilePath()
	var entries []tokenEntry
	if data, err := os.ReadFile(path); err == nil {
		if entries, err = parseTokenFile(data); err != nil {
			return fmt.Errorf("existing token file %s is unreadable: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	kept := entries[:0]
	for _, old := range entries {
		if old.ClientID != e.ClientID || old.RefreshToken != e.RefreshToken {
			kept = append(kept, old)
		}
	}
	out, err := json.MarshalIndent(append(kept, e), "", "    ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, out)
}

// CheckCredentials makes one authenticated catalog call to confirm the token
// file works.
func CheckCredentials(ctx context.Context) error {
	_, err := NewClient().SearchTracks(ctx, "test", 1, 0)
	return err
}
