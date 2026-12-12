package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The parts of the public API this module calls: start, get, list and stop a game server. Plain HTTP and JSON, so the
// plugin shares no package with Nakama beyond nakama-common (a Go plugin must match Nakama's packages exactly).

type startRequest struct {
	App        string            `json:"app"`
	Version    string            `json:"version,omitempty"`
	Branch     string            `json:"branch,omitempty"`
	Placement  *placement        `json:"placement,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	ExternalID string            `json:"external_id,omitempty"`
	TTL        string            `json:"ttl,omitempty"`
}

type placement struct {
	Regions     []string                  `json:"regions,omitempty"`
	Continents  []string                  `json:"continents,omitempty"`
	PlayerPings map[string]map[string]int `json:"player_pings,omitempty"`
}

type gameServer struct {
	ID         string            `json:"id"`
	Status     string            `json:"status"`
	App        string            `json:"app"`
	Version    string            `json:"version"`
	Region     string            `json:"region"`
	ExternalID *string           `json:"external_id"`
	Labels     map[string]string `json:"labels"`
	CreatedAt  time.Time         `json:"created_at"`
	Address    struct {
		IPv4  *string `json:"ipv4"`
		Ports map[string]struct {
			Port int `json:"port"`
		} `json:"ports"`
	} `json:"address"`
	Players struct {
		Count int `json:"count"`
	} `json:"players"`
	Exit *struct {
		Reason string `json:"reason"`
		Code   *int   `json:"code"`
	} `json:"exit"`
}

type gameServerList struct {
	Data       []gameServer `json:"data"`
	NextCursor *string      `json:"next_cursor"`
}

// apiError is a refused call: its HTTP status (0 when the call did not complete) and the problem's code and words.
type apiError struct {
	Status int
	Code   string
	Detail string
}

func (e *apiError) Error() string {
	if e.Status == 0 {
		return "the API did not answer: " + e.Detail
	}
	return fmt.Sprintf("the API answered %d %s: %s", e.Status, e.Code, e.Detail)
}

// transient says whether asking again later may work: no answer, a rate limit, a server-side error or a start with
// the same key still in progress, but never "no capacity" (another start would only be refused again; the
// matchmaker should match again).
func transient(err error) bool {
	var e *apiError
	if !errors.As(err, &e) {
		return false
	}
	return e.Status == 0 || e.Status == http.StatusTooManyRequests || e.Code == "idempotency_key_in_use" ||
		(e.Status >= 500 && e.Code != "capacity_unavailable")
}

type apiClient struct {
	base  string
	key   string
	http  *http.Client
	sleep func(context.Context, time.Duration) error
}

func newAPIClient(base, key string) *apiClient {
	return &apiClient{base: strings.TrimRight(base, "/"), key: key, http: &http.Client{Timeout: 30 * time.Second}, sleep: sleepCtx}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// attempts is how many times a call is tried when the failure is transient; the waits double from 500 ms, or follow
// Retry-After when the API sends it (at most 5 s).
const attempts = 4

func (c *apiClient) do(ctx context.Context, method, path string, body any, idempotencyKey string, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	wait := 500 * time.Millisecond
	var last error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			if err := c.sleep(ctx, wait); err != nil {
				return last
			}
			wait *= 2
		}
		retryAfter, err := c.once(ctx, method, path, payload, idempotencyKey, out)
		if err == nil || !transient(err) {
			return err
		}
		last = err
		if retryAfter > 0 {
			wait = min(retryAfter, 5*time.Second)
		}
	}
	return last
}

func (c *apiClient) once(ctx context.Context, method, path string, payload []byte, idempotencyKey string, out any) (time.Duration, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "gs-nakama/"+moduleVersion)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return 0, &apiError{Detail: err.Error()}
	}
	defer res.Body.Close()
	text, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return 0, &apiError{Detail: err.Error()}
	}
	if res.StatusCode >= 300 {
		var p struct {
			Code   string `json:"code"`
			Title  string `json:"title"`
			Detail string `json:"detail"`
		}
		_ = json.Unmarshal(text, &p)
		detail := p.Detail
		if detail == "" {
			detail = p.Title
		}
		if detail == "" {
			detail = strings.TrimSpace(string(text))
		}
		var after time.Duration
		if s, err := strconv.Atoi(res.Header.Get("Retry-After")); err == nil && s > 0 {
			after = time.Duration(s) * time.Second
		}
		return after, &apiError{Status: res.StatusCode, Code: p.Code, Detail: detail}
	}
	if out != nil && len(text) > 0 {
		if err := json.Unmarshal(text, out); err != nil {
			return 0, fmt.Errorf("the API's reply is not what this module expects: %w", err)
		}
	}
	return 0, nil
}

func (c *apiClient) start(ctx context.Context, r startRequest, idempotencyKey string) (*gameServer, error) {
	var gs gameServer
	if err := c.do(ctx, http.MethodPost, "/v0/game-servers", r, idempotencyKey, &gs); err != nil {
		return nil, err
	}
	if gs.ID == "" {
		return nil, errors.New("the API's reply has no game server ID")
	}
	return &gs, nil
}

func (c *apiClient) get(ctx context.Context, id string) (*gameServer, error) {
	var gs gameServer
	if err := c.do(ctx, http.MethodGet, "/v0/game-servers/"+url.PathEscape(id), nil, "", &gs); err != nil {
		return nil, err
	}
	return &gs, nil
}

func (c *apiClient) list(ctx context.Context, q url.Values) (*gameServerList, error) {
	var l gameServerList
	if err := c.do(ctx, http.MethodGet, "/v0/game-servers?"+q.Encode(), nil, "", &l); err != nil {
		return nil, err
	}
	return &l, nil
}

func (c *apiClient) stop(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/v0/game-servers/"+url.PathEscape(id), nil, "", nil)
}
