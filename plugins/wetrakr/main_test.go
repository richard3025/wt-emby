package main

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Mzxya/novaemby-plugins/sdk"
)

func TestExtIDsFromProviders(t *testing.T) {
	ids := extIDsFromProviders(map[string]string{"Tmdb": " 123 ", "Imdb": "TT0133093", "Tvdb": "456"})
	if ids.Tmdb == nil || *ids.Tmdb != 123 {
		t.Fatalf("tmdb = %v", ids.Tmdb)
	}
	if ids.Imdb != "tt0133093" {
		t.Fatalf("imdb = %q", ids.Imdb)
	}
	if ids.Tvdb == nil || *ids.Tvdb != 456 {
		t.Fatalf("tvdb = %v", ids.Tvdb)
	}
	empty := extIDsFromProviders(map[string]string{"Tmdb": "abc"})
	if !empty.empty() {
		t.Fatalf("expected empty ids, got %+v", empty)
	}
}

func TestPlaybackEventDecode(t *testing.T) {
	raw := []byte(`{"Session":{"UserID":"7","UserName":"alice","ItemID":"99","PlaySessionID":"s1","PositionTicks":"120000000","IsPaused":true},"ItemType":"Episode","ItemName":"Pilot","PlayedToCompletion":false}`)
	info, err := decodePlaybackEvent(raw)
	if err != nil {
		t.Fatal(err)
	}
	if info.userID != "7" || info.userName != "alice" || info.itemID != "99" {
		t.Fatalf("bad ids: %+v", info)
	}
	if info.positionTick != 120000000 || !info.paused || info.completed {
		t.Fatalf("bad fields: %+v", info)
	}
	if info.sessionID != "s1" {
		t.Fatalf("session = %q", info.sessionID)
	}
	if _, err := decodePlaybackEvent([]byte(`{"Session":null}`)); err == nil {
		t.Fatal("expected error for missing session")
	}
}

func TestSyncSettingsDefaults(t *testing.T) {
	var s syncSettings
	if err := json.Unmarshal([]byte(`{"push_watched":false}`), &s); err != nil {
		t.Fatal(err)
	}
	if s.PushWatched {
		t.Fatal("explicit false should be kept")
	}
	if !s.ImportWatched || !s.PushRatings || !s.PushPlanning {
		t.Fatalf("missing fields should default to true: %+v", s)
	}
}

func TestKeepLocalUnwatch(t *testing.T) {
	now := time.Now()
	st := &itemState{UnwatchedInEmby: true, LastPlayed: &now}
	older := now.Add(-time.Hour)
	if !keepLocalUnwatch(st, &watchedState{IsWatched: false, LastWatchedAt: &older}) {
		t.Fatal("older WeTrakr watch should not override local unwatch")
	}
	newer := now.Add(time.Hour)
	if keepLocalUnwatch(st, &watchedState{IsWatched: false, LastWatchedAt: &newer}) {
		t.Fatal("newer WeTrakr watch should override")
	}
	if !keepLocalUnwatch(st, &watchedState{Unknown: true}) {
		t.Fatal("unknown watch times should keep local unwatch")
	}
}

func TestBuildImportPayloadEpisode(t *testing.T) {
	season, episode := 2, 5
	tmdb := int64(123)
	runtime := int64(2700000000)
	item := embyItem{
		ID: "e1", Name: "Episode 5", Type: "Episode", SeriesID: "s1", SeriesName: "Show",
		ParentIndexNumber: &season, IndexNumber: &episode, RunTimeTicks: &runtime,
		ProviderIDs: map[string]string{"Tvdb": "555"},
	}
	ud := embyUserData{Played: false, PlaybackPositionTicks: 100, PlayCount: 0}
	ids := extIDsFromProviders(item.ProviderIDs)
	series := extIDs{Tmdb: &tmdb}
	p, ok := buildImportPayload(item, ud, ids, &series, "episode", false)
	if !ok {
		t.Fatal("expected payload")
	}
	if p["type"] != "episode" || p["season"] != 2 || p["episode"] != 5 || p["series_title"] != "Show" {
		t.Fatalf("bad payload: %#v", p)
	}
	if _, ok := p["series_ids"]; !ok {
		t.Fatal("missing series_ids")
	}
	if p["new_play"] != false || p["played"] != false {
		t.Fatalf("unexpected flags: %#v", p)
	}
}

func TestDiffNewPlayAndLiveDedupe(t *testing.T) {
	now := time.Now()
	it := embyItem{
		ID: "m1", Name: "Movie", Type: "Movie",
		ProviderIDs: map[string]string{"Tmdb": "42"},
		UserData:    &embyUserData{Played: true, LastPlayedDate: &now},
	}
	app := &application{liveSent: map[string]time.Time{}}
	ud := it.userData()
	ids := extIDsFromProviders(it.ProviderIDs)
	p, changed := app.diffImportPayload("u", it, ud, ids, nil, "movie", &itemState{Played: false})
	if !changed || p == nil || p["new_play"] != true {
		t.Fatalf("expected new play: changed=%v payload=%#v", changed, p)
	}
	app.liveSent[liveKey("u", "m1")] = now.Add(time.Second)
	if _, changed := app.diffImportPayload("u", it, ud, ids, nil, "movie", &itemState{Played: false}); changed {
		t.Fatal("live-scrobbled play should not be uploaded again")
	}
	// 已经记住这个已看状态后也不应再次上报。
	if _, changed := app.diffImportPayload("u", it, ud, ids, nil, "movie", &itemState{Played: true, LastPlayed: &now}); changed {
		t.Fatal("unchanged state should not be uploaded")
	}
}

func TestPageAssetExists(t *testing.T) {
	b, err := os.ReadFile("assets/page.html")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{"/api/wetrakr/me", "/api/wetrakr/status", "X-Nova-CSRF", "X-Nova-CSRF-Cookie", "nova.csrf_cookie", "nova_csrf", "wetrakr.com"} {
		if !strings.Contains(s, want) {
			t.Fatalf("page missing %q", want)
		}
	}
}

func TestLinkMatchesInternalAndExternalIDs(t *testing.T) {
	l := &link{UserID: "ext", InternalID: "int", ExternalID: "ext"}
	for _, id := range []string{"ext", "int", "EXT", " int "} {
		if !l.matchesID(id) {
			t.Fatalf("matchesID(%q) = false", id)
		}
	}
	if l.matchesID("other") || l.matchesID("") {
		t.Fatal("unexpected match")
	}

	app := &application{
		links: []*link{
			{UserID: "ext1", ExternalID: "ext1", InternalID: "int1", UserName: "Alice"},
			{UserID: "int2", InternalID: "int2", UserName: "Bob"},
		},
		userNames: map[string]string{"int1": "Alice", "int2": "Bob"},
	}
	if got := app.findLinkLocked("int1", ""); got == nil || got.UserName != "Alice" {
		t.Fatalf("internal id did not resolve: %+v", got)
	}
	if got := app.findLinkLocked("ext1", ""); got == nil || got.UserName != "Alice" {
		t.Fatalf("external id did not resolve: %+v", got)
	}
	if got := app.findLinkLocked("", " bob "); got == nil || got.UserID != "int2" {
		t.Fatalf("name did not resolve: %+v", got)
	}
	if got := app.internalIDForNameLocked("Alice"); got != "int1" {
		t.Fatalf("internalIDForNameLocked = %q", got)
	}
}

func TestUserRenameUpdatesLink(t *testing.T) {
	app := &application{
		links:     []*link{{UserID: "int1", InternalID: "int1", UserName: "Old"}},
		userNames: map[string]string{"int1": "Old"},
	}
	ev := sdk.Event{Name: "user.updated", Data: []byte(`{"UserID":"int1","UserName":"New"}`)}
	app.handleUserEvent(nil, ev)
	if len(app.links) != 1 || app.links[0].UserName != "New" {
		t.Fatalf("link not renamed: %+v", app.links)
	}
	if app.userNames["int1"] != "New" {
		t.Fatalf("directory not updated: %+v", app.userNames)
	}
	// 用户删除：链接与目录一起清掉
	del := sdk.Event{Name: "user.deleted", Data: []byte(`{"UserID":"int1","UserName":"New"}`)}
	app.handleUserEvent(nil, del)
	if len(app.links) != 0 || len(app.userNames) != 0 {
		t.Fatalf("delete did not clean up: links=%+v users=%+v", app.links, app.userNames)
	}
}

func TestUserUpdatedMatchesAdminLinkedByOldName(t *testing.T) {
	app := &application{
		links:     []*link{{UserID: "external-id", ExternalID: "external-id", UserName: "Old"}},
		userNames: map[string]string{"internal-id": "Old"},
	}
	ev := sdk.Event{Name: "user.updated", Data: []byte(`{"UserID":"internal-id","UserName":"New"}`)}
	app.handleUserEvent(nil, ev)
	if len(app.links) != 1 {
		t.Fatalf("links = %+v", app.links)
	}
	if app.links[0].UserName != "New" || app.links[0].InternalID != "internal-id" {
		t.Fatalf("admin link not bridged to internal id: %+v", app.links[0])
	}
}

func TestEmbyClientBypassesProxy(t *testing.T) {
	cfg := sdk.Config{"serverUrl": "http://127.0.0.1:8098", "apiKey": "k"}
	c := newEmbyClient(cfg)
	if c == nil {
		t.Fatal("client should be configured")
	}
	tr, ok := c.hc.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("local Emby calls must not use the configured proxy: %#v", c.hc.Transport)
	}
}
