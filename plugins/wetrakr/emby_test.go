package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestEmbyItemsPagingAndParse(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/emby/Users/u1/Items", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != "key" {
			t.Errorf("token header = %q", r.Header.Get("X-Emby-Token"))
		}
		if r.URL.Query().Get("IncludeItemTypes") != "Movie" {
			t.Errorf("types = %q", r.URL.Query().Get("IncludeItemTypes"))
		}
		start := r.URL.Query().Get("StartIndex")
		if start == "0" {
			_, _ = w.Write([]byte(`{"Items":[{"Id":"m1","Name":"One","Type":"Movie","ProviderIds":{"Tmdb":"11"},"UserData":{"Played":true,"PlaybackPositionTicks":5,"IsFavorite":true,"LastPlayedDate":"2026-12-01T00:00:00.0000000Z","Rating":7.5}},{"Id":"m2","Name":"Two","Type":"Movie","ProviderIds":{"Imdb":"tt22"},"UserData":{"Played":false}}],"TotalRecordCount":3}`))
			return
		}
		_, _ = w.Write([]byte(`{"Items":[{"Id":"m3","Name":"Three","Type":"Movie","ProviderIds":{},"UserData":{"Played":true}}],"TotalRecordCount":3}`))
	})
	mux.HandleFunc("/emby/Shows/s1/Episodes", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"Items":[{"Id":"e1","Name":"E1","Type":"Episode","SeriesId":"s1","ParentIndexNumber":1,"IndexNumber":2,"UserData":{"Played":true}}]}`))
	})
	mux.HandleFunc("/emby/Users/u1/Items/i1/UserData", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s", r.Method)
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode: %v", err)
		}
		if body["Played"] != true || body["IsFavorite"] != true || body["PlaybackPositionTicks"] != float64(7) {
			t.Errorf("body = %#v", body)
		}
		if _, ok := body["Rating"]; !ok {
			t.Errorf("rating missing in %#v", body)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/emby/Users", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"Id":"u1","Name":"alice","Policy":{"IsAdministrator":false}},{"Id":"u2","Name":"bob","Policy":{"IsAdministrator":true}}]`))
	})
	mux.HandleFunc("/emby/Library/VirtualFolders", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"Name":"电影","ItemId":"lib1","Locations":["/media/movies"],"CollectionType":"movies"}]`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	c := &embyClient{base: srv.URL, key: "key", hc: &http.Client{Timeout: 5 * time.Second}}

	q := map[string][]string{"IncludeItemTypes": {"Movie"}, "Limit": {"2"}}
	items, err := c.allItems(context.Background(), "u1", q)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("items = %d %+v", len(items), items)
	}
	if items[0].ID != "m1" || !items[0].UserData.Played || items[0].UserData.PlaybackPositionTicks != 5 || !items[0].UserData.IsFavorite {
		t.Fatalf("item0 = %+v", items[0])
	}
	if items[0].ProviderIDs["Tmdb"] != "11" || items[0].UserData.Rating == nil || *items[0].UserData.Rating != 7.5 {
		t.Fatalf("item0 ids/rating = %+v", items[0])
	}

	eps, err := c.episodesOf(context.Background(), "u1", "s1")
	if err != nil || len(eps) != 1 || eps[0].ParentIndexNumber == nil || *eps[0].ParentIndexNumber != 1 {
		t.Fatalf("episodes = %+v err=%v", eps, err)
	}

	if err := c.saveUserData(context.Background(), "u1", "i1", embyUserData{
		Played: true, PlayCount: 2, IsFavorite: true, PlaybackPositionTicks: 7,
		LastPlayedDate: func() *time.Time { x := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC); return &x }(),
		Rating:         func() *float64 { x := 8.0; return &x }(),
	}); err != nil {
		t.Fatal(err)
	}

	users, err := c.listUsers(context.Background())
	if err != nil || len(users) != 2 {
		t.Fatalf("users = %+v err=%v", users, err)
	}
	u, err := pickUser(users, "none", "ALICE")
	if err != nil || u.ID != "u1" {
		t.Fatalf("pickUser = %+v err=%v", u, err)
	}
	libs, err := c.listLibraries(context.Background())
	if err != nil || len(libs) != 1 || libs[0].ItemID != "lib1" || len(libs[0].Locations) != 1 {
		t.Fatalf("libs = %+v err=%v", libs, err)
	}
}

func TestEmbyErrorResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("Access denied"))
	}))
	defer srv.Close()
	c := &embyClient{base: srv.URL, key: "bad", hc: &http.Client{Timeout: 5 * time.Second}}
	if _, err := c.listUsers(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}
