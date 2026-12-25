package main

import (
	"bufio"
	"bytes"
	"context"

	"fmt"
	"io"
	"net/http"
	"strings"
)

type upstream struct {
	baseURL string
	auth    *Auth
	http    *http.Client
}

func newUpstream(baseURL string, auth *Auth) *upstream {
	return &upstream{
		baseURL: strings.TrimRight(baseURL, "/"),
		auth:    auth,
		http:    &http.Client{},
	}
}

func (u *upstream) chatCompletions(ctx context.Context, body []byte) (*http.Response, error) {
	resp, err := u.postChat(ctx, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusUnauthorized {
		return resp, nil
	}
	drainAndClose(resp)
	stale := u.auth.Current().AccessToken
	if err := u.auth.Refresh(ctx, stale); err != nil {
		return nil, err
	}
	return u.postChat(ctx, body)
}

func (u *upstream) postChat(ctx context.Context, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.baseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	setSessionHeaders(req, u.auth.Current())
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	return u.http.Do(req)
}

func (u *upstream) models(ctx context.Context) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.baseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	setSessionHeaders(req, u.auth.Current())
	return u.http.Do(req)
}

func setSessionHeaders(req *http.Request, s Session) {
	req.Header.Set("Authorization", "Bearer "+s.AccessToken)
	req.Header.Set("x-pm-uid", s.UID)
	if s.ClientID != "" && s.ClientID != "env" {
		req.Header.Set("x-pm-appversion", appVersionHeader(s))
	}
}

func drainAndClose(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
}

type upstreamError struct {
	status int
	body   []byte
}

func (e *upstreamError) Error() string {
	return fmt.Sprintf("upstream HTTP %d: %s", e.status, truncated(string(e.body)))
}

func truncated(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	return s
}

func sseScanner(body io.Reader) *sseScannerImpl {
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	return &sseScannerImpl{sc: sc}
}

type sseScannerImpl struct {
	sc *bufio.Scanner
}

func (s *sseScannerImpl) next() (string, bool, error) {
	for s.sc.Scan() {
		line := strings.TrimRight(s.sc.Text(), "\r")
		if payload, ok := strings.CutPrefix(line, "data: "); ok {
			return payload, true, nil
		}
		if payload, ok := strings.CutPrefix(line, "data:"); ok {
			return strings.TrimLeft(payload, " "), true, nil
		}
	}
	return "", false, s.sc.Err()
}
