package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/heroiclabs/nakama-common/runtime"
)

// config is the module's settings, from Nakama's runtime environment (runtime.env in its config file). They never
// reach the game server.
type config struct {
	APIURL       string        // GS_API_URL
	APIKey       string        // GS_API_KEY: a key with game_servers:write and game_servers:read
	App          string        // GS_APP: the app's slug or ID
	Version      string        // GS_VERSION: a version name; empty means the branch
	Branch       string        // GS_BRANCH: default the live branch
	Regions      []string      // GS_REGIONS: preferred regions, in order
	Continents   []string      // GS_CONTINENTS: any region in these, after the regions
	Port         string        // GS_PORT: the named port players join (default game)
	StartTimeout time.Duration // GS_START_TIMEOUT: how long a start may take to be running (default 2m)
	TTL          string        // GS_TTL: stop a match's game server after this long (optional)
}

func configFromEnv(env map[string]string) (config, error) {
	c := config{
		APIURL:  strings.TrimSpace(env["GS_API_URL"]),
		APIKey:  strings.TrimSpace(env["GS_API_KEY"]),
		App:     strings.TrimSpace(env["GS_APP"]),
		Version: strings.TrimSpace(env["GS_VERSION"]),
		Branch:  strings.TrimSpace(env["GS_BRANCH"]),
		Port:    strings.TrimSpace(env["GS_PORT"]),
		TTL:     strings.TrimSpace(env["GS_TTL"]),
	}
	for _, s := range []struct {
		name string
		to   *[]string
	}{{"GS_REGIONS", &c.Regions}, {"GS_CONTINENTS", &c.Continents}} {
		for _, v := range strings.Split(env[s.name], ",") {
			if v = strings.TrimSpace(v); v != "" {
				*s.to = append(*s.to, v)
			}
		}
	}
	if c.Port == "" {
		c.Port = "game"
	}
	c.StartTimeout = 2 * time.Minute
	if v := strings.TrimSpace(env["GS_START_TIMEOUT"]); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return c, fmt.Errorf("GS_START_TIMEOUT=%q is not a duration such as 90s", v)
		}
		c.StartTimeout = d
	}
	var missing []string
	for name, v := range map[string]string{"GS_API_URL": c.APIURL, "GS_API_KEY": c.APIKey, "GS_APP": c.App} {
		if v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return c, fmt.Errorf("set %s in Nakama's runtime.env", strings.Join(missing, ", "))
	}
	if u, err := url.Parse(c.APIURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return c, fmt.Errorf("GS_API_URL=%q is not an http(s) address", c.APIURL)
	}
	return c, nil
}

// fleet is Nakama's fleet manager for our platform: Create starts a game server for a match and hands the address
// back through Nakama's callback; Get, List, Join and Delete read and stop them.
type fleet struct {
	cfg       config
	api       *apiClient
	nk        runtime.NakamaModule
	callbacks runtime.FmCallbackHandler
	logger    runtime.Logger
	poll      time.Duration
}

var _ runtime.FleetManagerInitializer = (*fleet)(nil)

func newFleet(cfg config, logger runtime.Logger) *fleet {
	return &fleet{cfg: cfg, api: newAPIClient(cfg.APIURL, cfg.APIKey), logger: logger, poll: time.Second}
}

func (f *fleet) Init(_ runtime.Initializer, nk runtime.NakamaModule, callbacks runtime.FmCallbackHandler, _ string) error {
	f.nk = nk
	f.callbacks = callbacks
	return nil
}

// Create starts a game server for maxPlayers players, in the region that suits them best when latencies are given,
// and calls back once it is running (or failed, or was not running within GS_START_TIMEOUT, when it is stopped).
// metadata's "match_id", if set, becomes the game server's external ID and the start's Idempotency-Key, so a second
// Create for the same match returns the same game server; string values of metadata become its labels where they
// fit the label rules. The game server gets MATCH_ID, MATCH_PLAYERS (the user IDs, comma separated) and
// MAX_PLAYERS. It returns at once with the callback's ID; the start happens in the background.
func (f *fleet) Create(ctx context.Context, maxPlayers int, userIds []string, latencies []runtime.FleetUserLatencies, metadata map[string]any, callback runtime.FmCreateCallbackFn) (map[string]string, error) {
	if f.callbacks == nil {
		return nil, errors.New("the fleet manager is not registered with Nakama")
	}
	if callback == nil {
		return nil, errors.New("Create needs a callback")
	}
	if maxPlayers < 0 {
		return nil, errors.New("maxPlayers is negative")
	}
	matchID, _ := metadata["match_id"].(string)
	if matchID == "" {
		matchID = matchKey(userIds)
	}
	id := f.callbacks.GenerateCallbackId()
	f.callbacks.SetCallback(id, callback)
	req := f.startRequest(matchID, maxPlayers, userIds, latencies, metadata)
	go f.bringUp(id, matchID, req, userIds, metadata)
	return map[string]string{"callback_id": id, "match_id": matchID}, nil
}

// matchKey names a match that came with no ID by its players, so a retried Create starts nothing new.
func matchKey(userIds []string) string {
	ids := append([]string(nil), userIds...)
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	return "nk-" + hex.EncodeToString(sum[:12])
}

func (f *fleet) startRequest(matchID string, maxPlayers int, userIds []string, latencies []runtime.FleetUserLatencies, metadata map[string]any) startRequest {
	r := startRequest{
		App:        f.cfg.App,
		Version:    f.cfg.Version,
		Branch:     f.cfg.Branch,
		ExternalID: matchID,
		TTL:        f.cfg.TTL,
		Env: map[string]string{
			"MATCH_ID":      matchID,
			"MATCH_PLAYERS": strings.Join(userIds, ","),
			"MAX_PLAYERS":   strconv.Itoa(maxPlayers),
		},
		Labels: map[string]string{"match_id": label(matchID), "source": "nakama"},
	}
	for k, v := range metadata {
		s, ok := v.(string)
		if ok && labelKey(k) && len(r.Labels) < 32 && len(s) <= 256 && k != "source" {
			r.Labels[k] = s
		}
	}
	if len(f.cfg.Regions) > 0 || len(f.cfg.Continents) > 0 || len(latencies) > 0 {
		r.Placement = &placement{Regions: f.cfg.Regions, Continents: f.cfg.Continents}
		for _, l := range latencies {
			if l.UserId == "" || l.RegionIdentifier == "" || !(l.LatencyInMilliseconds >= 0) {
				continue
			}
			if r.Placement.PlayerPings == nil {
				r.Placement.PlayerPings = map[string]map[string]int{}
			}
			if r.Placement.PlayerPings[l.UserId] == nil {
				r.Placement.PlayerPings[l.UserId] = map[string]int{}
			}
			r.Placement.PlayerPings[l.UserId][l.RegionIdentifier] = int(math.Min(math.Round(float64(l.LatencyInMilliseconds)), 10000))
		}
	}
	return r
}

func labelKey(k string) bool {
	if k == "" || len(k) > 63 {
		return false
	}
	for _, c := range k {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

func label(v string) string {
	if len(v) > 256 {
		return v[:256]
	}
	return v
}

// bringUp starts the game server and waits until it is running, then calls back.
func (f *fleet) bringUp(callbackID, matchID string, req startRequest, userIds []string, metadata map[string]any) {
	ctx, cancel := context.WithTimeout(context.Background(), f.cfg.StartTimeout)
	defer cancel()
	fail := func(status runtime.FmCreateStatus, err error) {
		f.logger.Warn("match %s: no game server: %v", matchID, err)
		f.callbacks.InvokeCallback(callbackID, status, nil, nil, nil, err)
	}
	gs, err := f.api.start(ctx, req, "nakama-"+matchID)
	if err != nil {
		if ctx.Err() != nil {
			fail(runtime.CreateTimeout, fmt.Errorf("the start did not finish within %s: %w", f.cfg.StartTimeout, err))
			return
		}
		fail(runtime.CreateError, err)
		return
	}
	f.logger.Info("match %s: game server %s is %s in %s", matchID, gs.ID, gs.Status, gs.Region)
	for gs.Status == "starting" {
		if err := sleepCtx(ctx, f.poll); err != nil {
			break
		}
		next, err := f.api.get(ctx, gs.ID)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			f.logger.Warn("match %s: reading game server %s: %v", matchID, gs.ID, err)
			continue
		}
		gs = next
	}
	switch gs.Status {
	case "running":
		info, err := f.instance(gs)
		if err != nil {
			_ = f.api.stop(context.Background(), gs.ID)
			fail(runtime.CreateError, err)
			return
		}
		sessions := make([]*runtime.SessionInfo, 0, len(userIds))
		for _, u := range userIds {
			sessions = append(sessions, &runtime.SessionInfo{UserId: u})
		}
		f.logger.Info("match %s: game server %s running at %s:%d", matchID, gs.ID, info.ConnectionInfo.IpAddress, info.ConnectionInfo.Port)
		f.callbacks.InvokeCallback(callbackID, runtime.CreateSuccess, info, sessions, metadata, nil)
	case "starting":
		// Not running in time: stop it, so it is not billed while nobody joins.
		if err := f.api.stop(context.Background(), gs.ID); err != nil {
			f.logger.Warn("match %s: stopping game server %s after the timeout: %v", matchID, gs.ID, err)
		}
		fail(runtime.CreateTimeout, fmt.Errorf("game server %s was not running within %s", gs.ID, f.cfg.StartTimeout))
	default:
		reason := gs.Status
		if gs.Exit != nil && gs.Exit.Reason != "" {
			reason += " (" + gs.Exit.Reason + ")"
		}
		fail(runtime.CreateError, fmt.Errorf("game server %s %s before it was running", gs.ID, reason))
	}
}

// instance is a game server as Nakama sees it: its ID, the address and port players join, its player count.
func (f *fleet) instance(gs *gameServer) (*runtime.InstanceInfo, error) {
	info := &runtime.InstanceInfo{
		Id:          gs.ID,
		CreateTime:  gs.CreatedAt,
		PlayerCount: gs.Players.Count,
		Status:      gs.Status,
		Metadata: map[string]any{
			"app": gs.App, "version": gs.Version, "region": gs.Region, "labels": gs.Labels,
		},
	}
	if gs.ExternalID != nil {
		info.Metadata["match_id"] = *gs.ExternalID
	}
	port, ok := gs.Address.Ports[f.cfg.Port]
	if gs.Address.IPv4 == nil || *gs.Address.IPv4 == "" || !ok || port.Port == 0 {
		if gs.Status == "running" {
			return nil, fmt.Errorf("game server %s has no IPv4 address with a port named %q", gs.ID, f.cfg.Port)
		}
		return info, nil
	}
	info.ConnectionInfo = &runtime.ConnectionInfo{IpAddress: *gs.Address.IPv4, Port: port.Port}
	return info, nil
}

// Get reads one game server.
func (f *fleet) Get(ctx context.Context, id string) (*runtime.InstanceInfo, error) {
	gs, err := f.api.get(ctx, id)
	if err != nil {
		return nil, err
	}
	return f.instance(gs)
}

// List reads the app's game servers. query is space-separated key:value label filters (all must match) and, as
// status:running,starting, which states (default: starting, running and stopping).
func (f *fleet) List(ctx context.Context, query string, limit int, previousCursor string) ([]*runtime.InstanceInfo, string, error) {
	q := url.Values{"app": {f.cfg.App}}
	for _, term := range strings.Fields(query) {
		k, v, ok := strings.Cut(term, ":")
		if !ok || k == "" {
			return nil, "", fmt.Errorf("query term %q is not key:value", term)
		}
		if k == "status" {
			q.Set("status", v)
		} else {
			q.Add("label", k+":"+v)
		}
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(min(limit, 500)))
	}
	if previousCursor != "" {
		q.Set("cursor", previousCursor)
	}
	l, err := f.api.list(ctx, q)
	if err != nil {
		return nil, "", err
	}
	out := make([]*runtime.InstanceInfo, 0, len(l.Data))
	for i := range l.Data {
		info, err := f.instance(&l.Data[i])
		if err != nil {
			continue
		}
		out = append(out, info)
	}
	next := ""
	if l.NextCursor != nil {
		next = *l.NextCursor
	}
	return out, next, nil
}

// Join returns the game server's address for more players. The platform reserves no player slots: players connect
// to the address, and the game server reports them.
func (f *fleet) Join(ctx context.Context, id string, userIds []string, _ map[string]string) (*runtime.JoinInfo, error) {
	info, err := f.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if info.Status != "running" {
		return nil, fmt.Errorf("game server %s is %s, not running", id, info.Status)
	}
	sessions := make([]*runtime.SessionInfo, 0, len(userIds))
	for _, u := range userIds {
		sessions = append(sessions, &runtime.SessionInfo{UserId: u})
	}
	return &runtime.JoinInfo{InstanceInfo: info, SessionInfo: sessions}, nil
}

// Update has nothing to send: the game server reports its own players to the platform (the SDKs and engine add-ons
// do it from logins and logouts).
func (f *fleet) Update(context.Context, string, int, map[string]any) error { return nil }

// Delete stops the game server, with its version's shutdown time.
func (f *fleet) Delete(ctx context.Context, id string) error { return f.api.stop(ctx, id) }

// notification is what each matched player is sent once their game server is running, or could not start.
type notification struct {
	MatchID      string `json:"match_id"`
	GameServerID string `json:"game_server_id,omitempty"`
	IP           string `json:"ip,omitempty"`
	Port         int    `json:"port,omitempty"`
	Error        string `json:"error,omitempty"`
}

const (
	// Notification codes (Nakama reserves 0 and below) and subjects the game client listens for.
	codeReady     = 101
	codeFailed    = 102
	subjectReady  = "game_server_ready"
	subjectFailed = "game_server_failed"
)

// onMatched is the matchmaker hook: one game server per match, its address sent to every player in it. It returns
// "" so Nakama makes no match of its own (the game server is the match).
func onMatched(ctx context.Context, logger runtime.Logger, fm runtime.FleetManager, send func(context.Context, []*runtime.NotificationSend) error, entries []runtime.MatchmakerEntry) (string, error) {
	if len(entries) == 0 {
		return "", nil
	}
	userIds := make([]string, 0, len(entries))
	tickets := make([]string, 0, len(entries))
	for _, e := range entries {
		userIds = append(userIds, e.GetPresence().GetUserId())
		tickets = append(tickets, e.GetTicket())
	}
	// The match ID: the same for every retry of this match (its tickets), different for the next match.
	matchID := matchKey(tickets)
	notify := func(subject string, code int, n notification) {
		content := map[string]any{}
		b, _ := json.Marshal(n)
		_ = json.Unmarshal(b, &content)
		list := make([]*runtime.NotificationSend, 0, len(userIds))
		for _, u := range userIds {
			list = append(list, &runtime.NotificationSend{UserID: u, Subject: subject, Content: content, Code: code, Persistent: false})
		}
		if err := send(context.Background(), list); err != nil {
			logger.Error("match %s: notifying the players: %v", matchID, err)
		}
	}
	cb := func(status runtime.FmCreateStatus, info *runtime.InstanceInfo, _ []*runtime.SessionInfo, _ map[string]any, err error) {
		if status == runtime.CreateSuccess && info != nil && info.ConnectionInfo != nil {
			notify(subjectReady, codeReady, notification{MatchID: matchID, GameServerID: info.Id, IP: info.ConnectionInfo.IpAddress, Port: info.ConnectionInfo.Port})
			return
		}
		msg := "the game server did not start"
		if err != nil {
			msg = err.Error()
		}
		notify(subjectFailed, codeFailed, notification{MatchID: matchID, Error: msg})
	}
	if _, err := fm.Create(ctx, len(entries), userIds, nil, map[string]any{"match_id": matchID}, cb); err != nil {
		notify(subjectFailed, codeFailed, notification{MatchID: matchID, Error: err.Error()})
		return "", nil
	}
	return "", nil
}
