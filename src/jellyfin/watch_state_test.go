package jellyfin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetUserWatchStateAndUpdateUserData(t *testing.T) {
	var sawPlaying bool
	var updatedPayload UserDataUpdate
	var updatedPath string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Sessions/Playing" {
			sawPlaying = true
			t.Fatal("watch state sync must never call /Sessions/Playing")
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/Users/jf-u1/Items" && r.URL.Query().Get("IncludeItemTypes") == "Series":
			_ = json.NewEncoder(w).Encode(ItemsResponse{
				Items: []Item{{
					ID:          "series-1",
					Type:        "Series",
					ProviderIDs: map[string]string{"Imdb": "tt0903747"},
				}},
				TotalRecordCount: 1,
			})
		case r.URL.Path == "/Users/jf-u1/Items" && r.URL.Query().Get("IncludeItemTypes") == "Movie,Episode":
			s1, e2 := 1, 2
			_ = json.NewEncoder(w).Encode(ItemsResponse{
				Items: []Item{
					{
						ID:           "movie-1",
						Type:         "Movie",
						ProviderIDs:  map[string]string{"Imdb": "tt0133093"},
						RunTimeTicks: 7200 * 10_000_000,
						UserData:     &UserData{Played: true, LastPlayedDate: "2026-01-01T10:00:00Z"},
					},
					{
						ID:                "ep-1",
						Type:              "Episode",
						SeriesID:          "series-1",
						ParentIndexNumber: &s1,
						IndexNumber:       &e2,
						RunTimeTicks:      3000 * 10_000_000,
						UserData:          &UserData{PlaybackPositionTicks: 600 * 10_000_000},
					},
				},
				TotalRecordCount: 2,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/Users/jf-u1/Items/movie-1/UserData":
			updatedPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&updatedPayload)
			w.WriteHeader(http.StatusOK)
		default:
			t.Fatalf("unexpected request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		}
	}))
	defer srv.Close()

	c := NewClient("0.1.0", srv.Client())
	creds := Creds{UserID: "jf-u1", AccessToken: "tok-1", DeviceID: "finrelay-u1"}

	items, seriesProviders, err := c.GetUserWatchState(context.Background(), srv.URL, creds)
	if err != nil {
		t.Fatalf("GetUserWatchState: %v", err)
	}
	if len(items) != 2 || seriesProviders["series-1"]["Imdb"] != "tt0903747" {
		t.Fatalf("unexpected watch state: items=%d series=%+v", len(items), seriesProviders)
	}

	played := true
	pos := int64(0)
	if err := c.UpdateItemUserData(context.Background(), srv.URL, creds, "movie-1", UserDataUpdate{
		Played:                &played,
		PlaybackPositionTicks: &pos,
	}); err != nil {
		t.Fatalf("UpdateItemUserData: %v", err)
	}
	if sawPlaying || updatedPath != "/Users/jf-u1/Items/movie-1/UserData" || updatedPayload.Played == nil || !*updatedPayload.Played {
		t.Fatalf("unexpected UpdateItemUserData result: path=%s payload=%+v", updatedPath, updatedPayload)
	}
}
