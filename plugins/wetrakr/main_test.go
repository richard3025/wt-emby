package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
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
	for _, want := range []string{"/api/wetrakr/me", "/api/wetrakr/status", "X-Nova-CSRF", "wetrakr.com"} {
		if !strings.Contains(s, want) {
			t.Fatalf("page missing %q", want)
		}
	}
}
