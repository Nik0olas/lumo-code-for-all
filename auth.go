package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	forkPollInterval = 2 * time.Second
	forkTimeout      = 10 * time.Minute
	protonRedirect   = "https://protonmail.com"
)

type Session struct {
	UID          string `json:"uid"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	UserID       string `json:"user_id,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	AppVersion   string `json:"app_version,omitempty"`
	Obtained     int64  `json:"obtained,omitempty"`
}

type Auth struct {
	mu     sync.Mutex
	sess   Session
	path   string
	apiURL string
	client *http.Client
}

type forkSlot struct {
	selector string
	userCode string
}

type forkPull struct {
	UID          string
	AccessToken  string
	RefreshToken string
	UserID       string
}

type apiError struct {
	Status int
	Code   int64
	Msg    string
}

func NewAuth(sess Session, path, apiURL string) *Auth {
	return &Auth{sess: sess, path: path, apiURL: strings.TrimRight(apiURL, "/"), client: &http.Client{Timeout: 30 * time.Second}}
}

func (a *Auth) Current() Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sess
}

type sessionEndedError struct{ status int }

func (e *sessionEndedError) Error() string {
	return fmt.Sprintf("the Proton session has ended (HTTP %d); run `lumo-code-for-all login` to sign in again", e.status)
}

type jailedError struct{ wait time.Duration }

func (e *jailedError) Error() string { return fmt.Sprintf("rate limited for %s", e.wait) }

var errRefreshConflict = errors.New("refresh conflict")

func (a *Auth) Refresh(ctx context.Context, staleAccessToken string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.sess.AccessToken != staleAccessToken {
		return nil
	}
	if a.sess.RefreshToken == "" {
		return errors.New("this session has no refresh token; sign in again")
	}
	for attempt := 0; attempt < 3; attempt++ {
		next, err := a.doRefresh(ctx, a.sess)
		if err == nil {
			a.sess.AccessToken = next.AccessToken
			a.sess.RefreshToken = next.RefreshToken
			if next.UID != "" {
				a.sess.UID = next.UID
			}
			a.sess.Obtained = time.Now().Unix()
			if err := saveSession(a.path, &a.sess); err != nil {
				log.Printf("warning: could not persist refreshed tokens: %v", err)
			}
			return nil
		}
		var jail *jailedError
		switch {
		case errors.Is(err, errRefreshConflict):
			continue
		case errors.As(err, &jail) && attempt < 2:
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(jail.wait):
			}
			continue
		default:
			return err
		}
	}
	return errors.New("could not refresh the Proton session after repeated conflicts")
}

func (a *Auth) doRefresh(ctx context.Context, old Session) (Session, error) {
	body, err := json.Marshal(map[string]any{
		"UID":          old.UID,
		"ResponseType": "token",
		"GrantType":    "refresh_token",
		"RefreshToken": old.RefreshToken,
		"RedirectURI":  protonRedirect,
	})
	if err != nil {
		return Session{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.apiURL+"/auth/v4/refresh", bytes.NewReader(body))
	if err != nil {
		return Session{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-pm-uid", old.UID)
	if old.ClientID != "" && old.ClientID != "env" {
		req.Header.Set("x-pm-appversion", appVersionHeader(old))
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return Session{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return Session{}, err
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode <= 299:
	case resp.StatusCode == 400 || resp.StatusCode == 422:
		return Session{}, &sessionEndedError{status: resp.StatusCode}
	case resp.StatusCode == 409:
		return Session{}, errRefreshConflict
	case resp.StatusCode == 429:
		wait := time.Second
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if secs, perr := time.ParseDuration(ra + "s"); perr == nil && secs > 0 {
				wait = secs
			}
		}
		if wait > 60*time.Second {
			wait = 60 * time.Second
		}
		return Session{}, &jailedError{wait: wait}
	default:
		return Session{}, &apiError{Status: resp.StatusCode, Msg: envelopeMessage(raw, resp.StatusCode)}
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		return Session{}, fmt.Errorf("bad refresh response: %w", err)
	}
	next := Session{
		UID:          str(v, "UID"),
		AccessToken:  str(v, "AccessToken"),
		RefreshToken: str(v, "RefreshToken"),
	}
	if next.AccessToken == "" || next.RefreshToken == "" {
		return Session{}, fmt.Errorf("refresh response has no tokens")
	}
	return next, nil
}

func isLumoPaid(ctx context.Context, client *http.Client, apiURL string, s Session) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiURL, "/")+"/core/v4/users", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-pm-uid", s.UID)
	req.Header.Set("Authorization", "Bearer "+s.AccessToken)
	if s.ClientID != "" && s.ClientID != "env" {
		req.Header.Set("x-pm-appversion", appVersionHeader(s))
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	env, err := decodeEnvelope(resp)
	if err != nil {
		return false, err
	}
	user, _ := env["User"].(map[string]any)
	numLumo, _ := user["NumLumo"].(float64)
	return numLumo > 0, nil
}

func appVersionHeader(s Session) string { return s.ClientID + "@" + s.AppVersion }

func saveSession(path string, s *Session) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func loadSession(path string) (*Session, error) {
	if tok, uid := os.Getenv("LUMO_TOKEN"), os.Getenv("LUMO_UID"); tok != "" && uid != "" {
		return &Session{UID: uid, AccessToken: tok, ClientID: "env"}, nil
	}
	if tok := os.Getenv("LUMO_TOKEN"); tok != "" {
		return nil, errors.New("LUMO_TOKEN is set but LUMO_UID is missing; set both")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var s Session
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s is not a valid session file: %w", path, err)
	}
	if s.AccessToken == "" || s.UID == "" {
		return nil, fmt.Errorf("%s has no tokens; run `lumo-code-for-all login`", path)
	}
	return &s, nil
}

func (e *apiError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("HTTP %d (code %d): %s", e.Status, e.Code, e.Msg)
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, e.Msg)
}

func decodeEnvelope(resp *http.Response) (map[string]any, error) {
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &apiError{Status: resp.StatusCode, Msg: envelopeMessage(raw, resp.StatusCode)}
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("bad JSON from Proton API: %w", err)
	}
	return v, nil
}

func envelopeMessage(raw []byte, status int) string {
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err == nil {
		if m, ok := v["Error"].(string); ok && m != "" {
			if code, ok := v["Code"].(float64); ok {
				return fmt.Sprintf("%s (code %d)", m, int64(code))
			}
			return m
		}
	}
	s := strings.TrimSpace(string(raw))
	if s == "" {
		return fmt.Sprintf("HTTP %d", status)
	}
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func str(v map[string]any, key string) string {
	s, _ := v[key].(string)
	return s
}

func reserveFork(ctx context.Context, client *http.Client, apiURL, clientID, appVersion string) (forkSlot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiURL, "/")+"/auth/v4/sessions/forks", nil)
	if err != nil {
		return forkSlot{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-pm-appversion", clientID+"@"+appVersion)
	resp, err := client.Do(req)
	if err != nil {
		return forkSlot{}, err
	}
	env, err := decodeEnvelope(resp)
	if err != nil {
		return forkSlot{}, fmt.Errorf("fork reservation failed: %w", err)
	}
	slot := forkSlot{selector: str(env, "Selector"), userCode: str(env, "UserCode")}
	if err := validateSlot(slot); err != nil {
		return forkSlot{}, err
	}
	return slot, nil
}

func validateSlot(slot forkSlot) error {
	ok := len(slot.userCode) == 8
	for i := 0; ok && i < len(slot.userCode); i++ {
		c := slot.userCode[i]
		ok = c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' && !strings.ContainsRune("ILOU", rune(c))
	}
	if !ok {
		return errors.New("the fork reservation returned an invalid user code")
	}
	if slot.selector == "" || len(slot.selector) > 256 {
		return errors.New("the fork reservation returned an invalid selector")
	}
	return nil
}

func pullFork(ctx context.Context, client *http.Client, apiURL, clientID, appVersion, selector string) (*forkPull, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiURL, "/")+"/auth/v4/sessions/forks/"+url.PathEscape(selector), nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-pm-appversion", clientID+"@"+appVersion)
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, err
	}
	if resp.StatusCode == http.StatusUnprocessableEntity {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil, true, nil
	}
	env, err := decodeEnvelope(resp)
	if err != nil {
		return nil, false, err
	}
	return &forkPull{
		UID:          str(env, "UID"),
		AccessToken:  str(env, "AccessToken"),
		RefreshToken: str(env, "RefreshToken"),
		UserID:       str(env, "UserID"),
	}, false, nil
}

func accountURLFrom(apiURL string) (string, error) {
	u, err := url.Parse(apiURL)
	if err != nil {
		return "", fmt.Errorf("%q is not a URL: %w", apiURL, err)
	}
	if !strings.HasPrefix(u.Host, "lumo.") {
		return "", fmt.Errorf("expected a 'lumo.' host in %q", apiURL)
	}
	u.Host = "account." + strings.TrimPrefix(u.Host, "lumo.")
	u.User, u.Path, u.RawPath, u.RawQuery, u.Fragment = nil, "", "", "", ""
	return u.String(), nil
}

func buildLoginURL(accountURL, userCode string, key []byte, clientID string) (string, error) {
	parts := strings.Split(clientID, "-")
	if len(parts) < 2 || parts[1] == "" {
		return "", fmt.Errorf("client ID %q is not <platform>-<product>", clientID)
	}
	if userCode == "" || strings.Contains(userCode, ":") || strings.Contains(clientID, ":") {
		return "", errors.New("sign-in payload fields must not contain ':'")
	}
	payload := fmt.Sprintf("0:%s:%s:%s", userCode, base64.StdEncoding.EncodeToString(key), clientID)
	return fmt.Sprintf("%s/desktop/login?app=%s&pv=3#payload=%s", strings.TrimRight(accountURL, "/"), parts[1], percentEncode(payload)), nil
}

func percentEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func runLogin(ctx context.Context, apiURL, clientID, appVersion string, poll, timeout time.Duration, open func(string), logf func(string, ...any)) (Session, error) {
	accountURL, err := accountURLOrFallback(apiURL)
	if err != nil {
		return Session{}, err
	}
	client := &http.Client{Timeout: 30 * time.Second}
	slot, err := reserveFork(ctx, client, apiURL, clientID, appVersion)
	if err != nil {
		return Session{}, err
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return Session{}, err
	}
	loginURL, err := buildLoginURL(accountURL, slot.userCode, key, clientID)
	if err != nil {
		return Session{}, err
	}
	open(loginURL)
	logf("waiting for sign-in (user code %s); it expires after %s", slot.userCode, timeout)
	deadline := time.Now().Add(timeout)
	for {
		pulled, pending, err := pullFork(ctx, client, apiURL, clientID, appVersion, slot.selector)
		if err != nil {
			return Session{}, err
		}
		if !pending && pulled != nil {
			if pulled.AccessToken == "" {
				return Session{}, errors.New("the sign-in returned no access token")
			}

			session := Session{
				UID:          pulled.UID,
				AccessToken:  pulled.AccessToken,
				RefreshToken: pulled.RefreshToken,
				UserID:       pulled.UserID,
				ClientID:     clientID,
				AppVersion:   appVersion,
				Obtained:     time.Now().Unix(),
			}
			if paid, err := isLumoPaid(ctx, client, apiURL, session); err == nil && !paid {
				return Session{}, errors.New("login aborted: Need a paid plan to continue")
			}
			return session, nil
		}
		if time.Now().After(deadline) {
			return Session{}, errors.New("timed out waiting for the browser sign-in; run `lumo-code-for-all login` again")
		}
		select {
		case <-ctx.Done():
			return Session{}, ctx.Err()
		case <-time.After(poll):
		}
	}
}

func accountURLOrFallback(apiURL string) (string, error) {
	if u, err := accountURLFrom(apiURL); err == nil {
		return u, nil
	}
	u, err := url.Parse(apiURL)
	if err != nil {
		return "", fmt.Errorf("%q is not a URL: %w", apiURL, err)
	}
	return fmt.Sprintf("%s://%s", u.Scheme, u.Host), nil
}
