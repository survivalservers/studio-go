package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

// fakeAPI is the platform's API as far as this module uses it: starts (with Idempotency-Key), reads, lists, stops.
type fakeAPI struct {
	mu         sync.Mutex
	t          *testing.T
	starts     []startRequest
	keys       []string
	byKey      map[string]string // Idempotency-Key -> game server ID
	servers    map[string]*gameServer
	readsLeft  int   // reads that still answer "starting"
	failStarts []int // HTTP statuses for the next starts
	failCode   string
	stopped    []string
	listQuery  string
	endAs      string // a status the game server ends in instead of running
}

func newFakeAPI(t *testing.T) (*fakeAPI, *httptest.Server) {
	f := &fakeAPI{t: t, byKey: map[string]string{}, servers: map[string]*gameServer{}}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer k_test" {
		http.Error(w, `{"code":"unauthenticated"}`, 401)
		return
	}
	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/v0/game-servers":
		key := r.Header.Get("Idempotency-Key")
		f.keys = append(f.keys, key)
		if len(f.failStarts) > 0 {
			status := f.failStarts[0]
			f.failStarts = f.failStarts[1:]
			reply(status, map[string]string{"code": f.failCode, "detail": "made to fail"})
			return
		}
		var body startRequest
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &body); err != nil {
			reply(422, map[string]string{"code": "validation_failed"})
			return
		}
		f.starts = append(f.starts, body)
		if id, ok := f.byKey[key]; ok {
			reply(201, f.servers[id])
			return
		}
		id := fmt.Sprintf("gs_%d", len(f.servers)+1)
		gs := &gameServer{ID: id, Status: "starting", App: body.App, Version: "1.0.0", Region: "europe-west", Labels: body.Labels,
			CreatedAt: time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)}
		ip := "203.0.113.24"
		gs.Address.IPv4 = &ip
		gs.Address.Ports = map[string]struct {
			Port int `json:"port"`
		}{"game": {Port: 31042}}
		ext := body.ExternalID
		gs.ExternalID = &ext
		f.servers[id] = gs
		f.byKey[key] = id
		reply(201, gs)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v0/game-servers/"):
		gs, ok := f.servers[strings.TrimPrefix(r.URL.Path, "/v0/game-servers/")]
		if !ok {
			reply(404, map[string]string{"code": "not_found"})
			return
		}
		if gs.Status == "starting" {
			if f.readsLeft > 0 {
				f.readsLeft--
			} else if f.endAs != "" {
				gs.Status = f.endAs
				gs.Exit = &struct {
					Reason string `json:"reason"`
					Code   *int   `json:"code"`
				}{Reason: "crashed"}
			} else {
				gs.Status = "running"
			}
		}
		reply(200, gs)
	case r.Method == http.MethodGet && r.URL.Path == "/v0/game-servers":
		f.listQuery = r.URL.RawQuery
		var data []gameServer
		for _, gs := range f.servers {
			data = append(data, *gs)
		}
		next := "c_next"
		reply(200, map[string]any{"data": data, "next_cursor": next})
	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v0/game-servers/"):
		id := strings.TrimPrefix(r.URL.Path, "/v0/game-servers/")
		f.stopped = append(f.stopped, id)
		if gs, ok := f.servers[id]; ok {
			gs.Status = "stopping"
		}
		reply(202, map[string]string{"id": id, "status": "stopping"})
	default:
		reply(404, map[string]string{"code": "not_found"})
	}
}

// callbacks is Nakama's callback handler: it keeps each Create's callback and runs it when the module says so.
type callbacks struct {
	mu   sync.Mutex
	n    int
	fns  map[string]runtime.FmCreateCallbackFn
	done chan result
}

type result struct {
	status   runtime.FmCreateStatus
	info     *runtime.InstanceInfo
	sessions []*runtime.SessionInfo
	err      error
}

func newCallbacks() *callbacks {
	return &callbacks{fns: map[string]runtime.FmCreateCallbackFn{}, done: make(chan result, 8)}
}

func (c *callbacks) GenerateCallbackId() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	return fmt.Sprintf("cb%d", c.n)
}

func (c *callbacks) SetCallback(id string, fn runtime.FmCreateCallbackFn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fns[id] = fn
}

func (c *callbacks) InvokeCallback(id string, status runtime.FmCreateStatus, info *runtime.InstanceInfo, sessions []*runtime.SessionInfo, metadata map[string]any, err error) {
	c.mu.Lock()
	fn := c.fns[id]
	delete(c.fns, id)
	c.mu.Unlock()
	if fn != nil {
		fn(status, info, sessions, metadata, err)
	}
}

type testLogger struct{ t *testing.T }

func (l testLogger) Debug(f string, v ...interface{})                 { l.t.Logf("debug: "+f, v...) }
func (l testLogger) Info(f string, v ...interface{})                  { l.t.Logf("info: "+f, v...) }
func (l testLogger) Warn(f string, v ...interface{})                  { l.t.Logf("warn: "+f, v...) }
func (l testLogger) Error(f string, v ...interface{})                 { l.t.Logf("error: "+f, v...) }
func (l testLogger) WithField(string, interface{}) runtime.Logger     { return l }
func (l testLogger) WithFields(map[string]interface{}) runtime.Logger { return l }
func (l testLogger) Fields() map[string]interface{}                   { return nil }

func testFleet(t *testing.T, base string, extra map[string]string) (*fleet, *callbacks) {
	t.Helper()
	env := map[string]string{"GS_API_URL": base, "GS_API_KEY": "k_test", "GS_APP": "breakwire-windows", "GS_CONTINENTS": "europe",
		"GS_START_TIMEOUT": "5s"}
	for k, v := range extra {
		env[k] = v
	}
	cfg, err := configFromEnv(env)
	if err != nil {
		t.Fatal(err)
	}
	f := newFleet(cfg, testLogger{t})
	f.poll = 10 * time.Millisecond
	f.api.sleep = func(context.Context, time.Duration) error { return nil }
	cb := newCallbacks()
	if err := f.Init(nil, nil, cb, ""); err != nil {
		t.Fatal(err)
	}
	return f, cb
}

func create(t *testing.T, f *fleet, cb *callbacks, userIds []string, latencies []runtime.FleetUserLatencies, metadata map[string]any) result {
	t.Helper()
	_, err := f.Create(context.Background(), len(userIds), userIds, latencies, metadata, func(s runtime.FmCreateStatus, info *runtime.InstanceInfo, sessions []*runtime.SessionInfo, _ map[string]any, err error) {
		cb.done <- result{s, info, sessions, err}
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-cb.done:
		return r
	case <-time.After(10 * time.Second):
		t.Fatal("no callback")
	}
	return result{}
}

func TestCreateStartsOneGameServerAndCallsBackWithTheAddress(t *testing.T) {
	api, srv := newFakeAPI(t)
	api.readsLeft = 2
	f, cb := testFleet(t, srv.URL, nil)
	r := create(t, f, cb, []string{"u1", "u2"}, []runtime.FleetUserLatencies{
		{UserId: "u1", RegionIdentifier: "us-east", LatencyInMilliseconds: 31.6},
		{UserId: "u2", RegionIdentifier: "us-east", LatencyInMilliseconds: 48},
	}, map[string]any{"match_id": "m-88231", "queue": "ranked", "Bad Key": "x", "count": 3})
	if r.status != runtime.CreateSuccess || r.err != nil {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if r.info.Id != "gs_1" || r.info.ConnectionInfo.IpAddress != "203.0.113.24" || r.info.ConnectionInfo.Port != 31042 || r.info.Status != "running" {
		t.Fatalf("instance %+v %+v", r.info, r.info.ConnectionInfo)
	}
	if len(r.sessions) != 2 || r.sessions[0].UserId != "u1" {
		t.Fatalf("sessions %+v", r.sessions)
	}
	s := api.starts[0]
	if s.App != "breakwire-windows" || s.ExternalID != "m-88231" || api.keys[0] != "nakama-m-88231" {
		t.Fatalf("start %+v key %q", s, api.keys[0])
	}
	if s.Env["MATCH_ID"] != "m-88231" || s.Env["MATCH_PLAYERS"] != "u1,u2" || s.Env["MAX_PLAYERS"] != "2" {
		t.Fatalf("env %v", s.Env)
	}
	if s.Labels["queue"] != "ranked" || s.Labels["source"] != "nakama" || s.Labels["match_id"] != "m-88231" || s.Labels["Bad Key"] != "" {
		t.Fatalf("labels %v", s.Labels)
	}
	if s.Placement == nil || s.Placement.Continents[0] != "europe" || s.Placement.PlayerPings["u1"]["us-east"] != 32 || s.Placement.PlayerPings["u2"]["us-east"] != 48 {
		t.Fatalf("placement %+v", s.Placement)
	}
}

func TestATransientRefusalIsRetriedWithTheSameKey(t *testing.T) {
	api, srv := newFakeAPI(t)
	api.failStarts = []int{503, 429}
	api.failCode = "unavailable"
	f, cb := testFleet(t, srv.URL, nil)
	r := create(t, f, cb, []string{"u1"}, nil, map[string]any{"match_id": "m1"})
	if r.status != runtime.CreateSuccess {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if len(api.keys) != 3 || api.keys[0] != api.keys[2] || len(api.servers) != 1 {
		t.Fatalf("keys %v servers %d", api.keys, len(api.servers))
	}
}

func TestNoCapacityFailsAtOnce(t *testing.T) {
	api, srv := newFakeAPI(t)
	api.failStarts = []int{503, 503}
	api.failCode = "capacity_unavailable"
	f, cb := testFleet(t, srv.URL, nil)
	r := create(t, f, cb, []string{"u1"}, nil, nil)
	if r.status != runtime.CreateError || r.err == nil || !strings.Contains(r.err.Error(), "capacity_unavailable") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if len(api.keys) != 1 {
		t.Fatalf("tried %d times", len(api.keys))
	}
}

func TestAStartThatNeverRunsIsStoppedAndTimesOut(t *testing.T) {
	api, srv := newFakeAPI(t)
	api.readsLeft = 1 << 30
	f, cb := testFleet(t, srv.URL, map[string]string{"GS_START_TIMEOUT": "200ms"})
	r := create(t, f, cb, []string{"u1"}, nil, nil)
	if r.status != runtime.CreateTimeout {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
	if len(api.stopped) != 1 || api.stopped[0] != "gs_1" {
		t.Fatalf("stopped %v", api.stopped)
	}
}

func TestAGameServerThatFailsBeforeRunningIsAnError(t *testing.T) {
	api, srv := newFakeAPI(t)
	api.endAs = "failed"
	f, cb := testFleet(t, srv.URL, nil)
	r := create(t, f, cb, []string{"u1"}, nil, nil)
	if r.status != runtime.CreateError || !strings.Contains(r.err.Error(), "failed (crashed)") {
		t.Fatalf("status %v err %v", r.status, r.err)
	}
}

func TestGetListJoinDelete(t *testing.T) {
	api, srv := newFakeAPI(t)
	f, cb := testFleet(t, srv.URL, nil)
	create(t, f, cb, []string{"u1"}, nil, map[string]any{"match_id": "m7"})
	info, err := f.Get(context.Background(), "gs_1")
	if err != nil || info.ConnectionInfo.Port != 31042 || info.Metadata["match_id"] != "m7" {
		t.Fatalf("get %+v %v", info, err)
	}
	list, next, err := f.List(context.Background(), "queue:ranked status:running", 10, "c_prev")
	if err != nil || len(list) != 1 || next != "c_next" {
		t.Fatalf("list %v %q %v", list, next, err)
	}
	for _, want := range []string{"app=breakwire-windows", "label=queue%3Aranked", "status=running", "limit=10", "cursor=c_prev"} {
		if !strings.Contains(api.listQuery, want) {
			t.Fatalf("list query %q has no %q", api.listQuery, want)
		}
	}
	if _, _, err := f.List(context.Background(), "nocolon", 0, ""); err == nil {
		t.Fatal("a query term without a colon was taken")
	}
	join, err := f.Join(context.Background(), "gs_1", []string{"u3"}, nil)
	if err != nil || join.InstanceInfo.Id != "gs_1" || join.SessionInfo[0].UserId != "u3" {
		t.Fatalf("join %+v %v", join, err)
	}
	if err := f.Delete(context.Background(), "gs_1"); err != nil || api.stopped[0] != "gs_1" {
		t.Fatalf("delete %v %v", err, api.stopped)
	}
	if _, err := f.Join(context.Background(), "gs_1", []string{"u3"}, nil); err == nil {
		t.Fatal("joined a game server that is stopping")
	}
	if _, err := f.Get(context.Background(), "gs_404"); err == nil {
		t.Fatal("no error for a missing game server")
	}
}

func TestSettings(t *testing.T) {
	if _, err := configFromEnv(map[string]string{}); err == nil || !strings.Contains(err.Error(), "GS_API_KEY, GS_API_URL, GS_APP") {
		t.Fatalf("err %v", err)
	}
	base := map[string]string{"GS_API_URL": "https://api.example.com", "GS_API_KEY": "k", "GS_APP": "a"}
	c, err := configFromEnv(base)
	if err != nil || c.Port != "game" || c.StartTimeout != 2*time.Minute {
		t.Fatalf("%+v %v", c, err)
	}
	base["GS_START_TIMEOUT"] = "soon"
	if _, err := configFromEnv(base); err == nil {
		t.Fatal("a bad timeout was taken")
	}
	base["GS_START_TIMEOUT"] = "90s"
	base["GS_API_URL"] = "api.example.com"
	if _, err := configFromEnv(base); err == nil {
		t.Fatal("an address with no scheme was taken")
	}
}

// The matchmaker hook: one Create per match with a match ID from its tickets, and the address to every player.
type entry struct{ user, ticket string }

func (e entry) GetPresence() runtime.Presence         { return presence(e.user) }
func (e entry) GetTicket() string                     { return e.ticket }
func (e entry) GetProperties() map[string]interface{} { return nil }
func (e entry) GetPartyId() string                    { return "" }
func (e entry) GetCreateTime() int64                  { return 0 }

type presence string

func (p presence) GetHidden() bool                   { return false }
func (p presence) GetPersistence() bool              { return false }
func (p presence) GetUsername() string               { return string(p) }
func (p presence) GetStatus() string                 { return "" }
func (p presence) GetReason() runtime.PresenceReason { return 0 }
func (p presence) GetUserId() string                 { return string(p) }
func (p presence) GetSessionId() string              { return "s-" + string(p) }
func (p presence) GetNodeId() string                 { return "nakama1" }

func TestTheMatchmakerHookSendsEveryPlayerTheAddress(t *testing.T) {
	api, srv := newFakeAPI(t)
	f, _ := testFleet(t, srv.URL, nil)
	sent := make(chan []*runtime.NotificationSend, 4)
	send := func(_ context.Context, n []*runtime.NotificationSend) error { sent <- n; return nil }
	entries := []runtime.MatchmakerEntry{entry{"u1", "t1"}, entry{"u2", "t2"}}
	if id, err := onMatched(context.Background(), testLogger{t}, f, send, entries); id != "" || err != nil {
		t.Fatalf("hook %q %v", id, err)
	}
	n := <-sent
	if len(n) != 2 || n[0].UserID != "u1" || n[1].UserID != "u2" || n[0].Subject != "game_server_ready" || n[0].Code != 101 {
		t.Fatalf("notifications %+v", n)
	}
	if n[0].Content["ip"] != "203.0.113.24" || n[0].Content["port"] != float64(31042) || n[0].Content["game_server_id"] != "gs_1" {
		t.Fatalf("content %v", n[0].Content)
	}
	// The same match again (a retried hook) gets the same game server.
	if _, err := onMatched(context.Background(), testLogger{t}, f, send, []runtime.MatchmakerEntry{entry{"u2", "t2"}, entry{"u1", "t1"}}); err != nil {
		t.Fatal(err)
	}
	<-sent
	if len(api.servers) != 1 || api.keys[0] != api.keys[1] {
		t.Fatalf("servers %d keys %v", len(api.servers), api.keys)
	}
	// A match that cannot start tells its players so.
	api.failStarts = []int{503}
	api.failCode = "capacity_unavailable"
	if _, err := onMatched(context.Background(), testLogger{t}, f, send, []runtime.MatchmakerEntry{entry{"u3", "t3"}}); err != nil {
		t.Fatal(err)
	}
	n = <-sent
	if n[0].Subject != "game_server_failed" || n[0].Code != 102 || !strings.Contains(n[0].Content["error"].(string), "capacity_unavailable") {
		t.Fatalf("failure notification %+v", n[0])
	}
}
