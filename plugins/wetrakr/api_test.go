package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDeviceCodeFlow(t *testing.T) {
	mux := http.NewServeMux()
	pending := true
	mux.HandleFunc("/oauth/device/code", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		if r.URL.Query().Get("platform") != "emby" {
			t.Errorf("platform = %s", r.URL.Query().Get("platform"))
		}
		_, _ = w.Write([]byte(`{"device_code":"dc","user_code":"ABCD","verification_url":"https://wetrakr.com/activate","expires_in":600,"interval":5}`))
	})
	mux.HandleFunc("/oauth/device/token", func(w http.ResponseWriter, r *http.Request) {
		if pending {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"authorization_pending","message":"pending"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok","username":"alice"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := newWTClient(srv.URL, "1.2.3")
	if c.userAgent != "WeTrakr-NovaEmby/1.2.3" {
		t.Fatalf("user agent = %q", c.userAgent)
	}
	code, err := c.requestDeviceCode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if code.DeviceCode != "dc" || code.UserCode != "ABCD" {
		t.Fatalf("code = %+v", code)
	}
	tok, err := c.pollDeviceToken(context.Background(), "dc")
	if err != nil {
		t.Fatal(err)
	}
	if tok != nil {
		t.Fatal("expected pending")
	}
	pending = false
	tok, err = c.pollDeviceToken(context.Background(), "dc")
	if err != nil {
		t.Fatal(err)
	}
	if tok == nil || tok.AccessToken != "tok" || tok.Username != "alice" {
		t.Fatalf("token = %+v", tok)
	}
}

func TestSyncEndpointsParse(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/integrations/emby/status", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Errorf("missing bearer: %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("X-Emby-User-Id") != "u1" {
			t.Errorf("user header = %q", r.Header.Get("X-Emby-User-Id"))
		}
		_, _ = w.Write([]byte(`{"username":"alice","server_time":"2026-12-21T12:00:00Z","max_batch":500,"settings":{"sync":{"push_watched":false}}}`))
	})
	mux.HandleFunc("/integrations/emby/changes", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("since") == "" {
			t.Errorf("missing since")
		}
		if r.URL.Query().Get("full") != "1" {
			t.Errorf("missing full")
		}
		_, _ = w.Write([]byte(`{"since":"2026-12-20T00:00:00Z","next_since":"2026-12-21T00:00:00Z","has_more":false,"unchanged":true,"settings":{"sync":{"push_ratings":false}},"max_batch":900}`))
	})
	mux.HandleFunc("/integrations/emby/snapshot", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("section") != "tracks" {
			t.Errorf("section = %s", r.URL.Query().Get("section"))
		}
		_, _ = w.Write([]byte(`{"section":"tracks","titles":[{"type":"movie","ids":{"tmdb":42},"watched":{"is_watched":true,"play_count":2,"last_watched_at":"2026-12-01T10:00:00Z"},"favorite":true,"rating":8.5,"planning":true}],"next_cursor":"","cursor_since":"2026-12-21T00:00:00Z"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := newWTClient(srv.URL, "0.1.0")
	sctx := &syncContext{Token: "tok", UserID: "u1", UserName: "alice"}

	st, err := c.getStatus(context.Background(), sctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Username != "alice" || st.MaxBatch != 500 || st.Settings == nil || st.Settings.Sync == nil {
		t.Fatalf("status = %+v", st)
	}
	if st.Settings.Sync.PushWatched {
		t.Fatal("push_watched should be false")
	}
	if !st.Settings.Sync.ImportWatched || !st.Settings.Sync.PushPlanning {
		t.Fatal("defaults should be true")
	}

	since := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	ch, err := c.getChanges(context.Background(), sctx, since, true)
	if err != nil {
		t.Fatal(err)
	}
	if !ch.Unchanged || !ch.NextSince.Equal(time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("changes = %+v", ch)
	}
	if ch.Settings == nil || ch.Settings.Sync == nil || ch.Settings.Sync.PushRatings {
		t.Fatal("settings should carry push_ratings=false")
	}
	if ch.MaxBatch == nil || *ch.MaxBatch != 900 {
		t.Fatalf("max batch = %v", ch.MaxBatch)
	}

	page, err := c.getSnapshot(context.Background(), sctx, "tracks", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Titles) != 1 {
		t.Fatalf("titles = %+v", page.Titles)
	}
	row := page.Titles[0]
	if row.Type != "movie" || row.Ids.Tmdb == nil || *row.Ids.Tmdb != 42 {
		t.Fatalf("row = %+v", row)
	}
	if row.Watched == nil || !row.Watched.IsWatched || row.Watched.PlayCount != 2 {
		t.Fatalf("watched = %+v", row.Watched)
	}
	if row.Rating == nil || *row.Rating != 8.5 || !row.Favorite || !row.Planning {
		t.Fatalf("row = %+v", row)
	}
	if page.CursorSince == nil {
		t.Fatal("cursor_since missing")
	}
}

func TestImportBatchRoundTrip(t *testing.T) {
	var got importBatch
	mux := http.NewServeMux()
	mux.HandleFunc("/integrations/emby/import", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode: %v", err)
		}
		_, _ = w.Write([]byte(`{"job_id":"j1","batch":1,"accepted":1,"rejected":0,"status":"done","batches_done":1}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := newWTClient(srv.URL, "0.1.0")
	sctx := &syncContext{Token: "tok", UserID: "u1", UserName: "alice", ServerID: "srv", ServerName: "Nova"}
	b := &importBatch{
		SessionID: "sess", Mode: "initial", Final: true,
		Server: serverInfoPayload{ID: "srv", Name: "Nova"},
		Items:  []map[string]any{{"type": "movie", "title": "M"}},
	}
	acc, err := c.postImport(context.Background(), sctx, b)
	if err != nil {
		t.Fatal(err)
	}
	if err := waitImportBatch(context.Background(), c, sctx, acc); err != nil {
		t.Fatal(err)
	}
	if got.SessionID != "sess" || got.Mode != "initial" || !got.Final || len(got.Items) != 1 {
		t.Fatalf("batch = %+v", got)
	}
}

func TestScrobbleRequest(t *testing.T) {
	var path string
	var payload map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/webhooks/emby/", func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("decode: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	c := newWTClient(srv.URL, "0.1.0")
	p := &scrobblePayload{Event: "PlaybackStop", UserID: "u1", UserName: "alice", IsOwner: true,
		ItemID: "i1", ItemType: "Movie", Name: "M", ProviderIDs: providerIDs{Tmdb: "42"}, Played: true}
	if err := c.sendScrobble(context.Background(), "tok", p); err != nil {
		t.Fatal(err)
	}
	if path != "/webhooks/emby/tok" {
		t.Fatalf("path = %q", path)
	}
	if payload["event"] != "PlaybackStop" || payload["user_id"] != "u1" || payload["played"] != true {
		t.Fatalf("payload = %#v", payload)
	}
	if _, exists := payload["is_favorite"]; exists {
		t.Fatal("is_favorite should be omitted")
	}
}
