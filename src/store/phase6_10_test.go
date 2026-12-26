package store

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pradumnk-mahanta/finrelay/src/crypto"
)

func openPhaseTestStore(t *testing.T) (*Store, *crypto.Cipher) {
	t.Helper()
	cipher, err := crypto.LoadOrCreateMasterKey("", filepath.Join(t.TempDir(), "master.key"))
	if err != nil {
		t.Fatalf("LoadOrCreateMasterKey: %v", err)
	}
	st, err := Open(context.Background(), filepath.Join(t.TempDir(), "finrelay.db"), cipher)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, cipher
}

func TestSyncConfigAndSeerrStoreRoundTripAndRedaction(t *testing.T) {
	ctx := context.Background()
	st, _ := openPhaseTestStore(t)

	srv, err := st.CreateServer(ctx, ServerInput{Name: "Home", URL: "http://jf:8096", IsDefault: true})
	if err != nil {
		t.Fatalf("CreateServer: %v", err)
	}
	user, err := st.CreateUser(ctx, CreateUserInput{
		ServerID:            srv.ID,
		DisplayName:         "Alice",
		JellyfinUsername:    "alice",
		JellyfinUserID:      "jf-alice",
		JellyfinAccessToken: "jf-secret-token",
		Enabled:             true,
	})
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	exp := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	syncCfg, err := st.UpsertUserSyncConfig(ctx, UserSyncConfigInput{
		UserID:              user.ID,
		Provider:            SyncProviderNuvio,
		Enabled:             true,
		Direction:           SyncDirectionBidirectional,
		APIBaseURL:          "https://api.nuvio.tv/",
		AnonKey:             "super-secret-anon",
		AccountEmail:        "alice@example.com",
		ProfileIndex:        2,
		ProfileName:         "Alice Main",
		AccessToken:         "nv-access-secret",
		RefreshToken:        "nv-refresh-secret",
		TokenExpiresAt:      &exp,
		PollIntervalSeconds: 60,
	})
	if err != nil {
		t.Fatalf("UpsertUserSyncConfig: %v", err)
	}
	if syncCfg.APIBaseURL != "https://api.nuvio.tv" || syncCfg.AccessToken != "nv-access-secret" || !syncCfg.HasAnonKey {
		t.Fatalf("unexpected sync config: %+v", syncCfg)
	}

	rawJSON, _ := json.Marshal(syncCfg)
	logStr := slog.AnyValue(*syncCfg).Resolve().String()
	for _, secret := range []string{"nv-access-secret", "nv-refresh-secret", "super-secret-anon"} {
		if strings.Contains(string(rawJSON), secret) || strings.Contains(logStr, secret) {
			t.Fatalf("secret %q leaked in JSON or logs", secret)
		}
	}

	// Upsert sync state
	if err := st.UpsertUserSyncStates(ctx, user.ID, []UserSyncState{{
		ItemKey:          "movie:tt0133093",
		JellyfinItemID:   "m1",
		Played:           true,
		LastSource:       SyncSourceNuvio,
		LastUpdatedMs:    1700000000000,
		NuvioProgressKey: "tt0133093",
	}}); err != nil {
		t.Fatalf("UpsertUserSyncStates: %v", err)
	}
	states, err := st.ListUserSyncStates(ctx, user.ID)
	if err != nil || len(states) != 1 || !states["movie:tt0133093"].Played {
		t.Fatalf("ListUserSyncStates: %+v err=%v", states, err)
	}

	// Seerr server round-trip & redaction
	seerrSrv, err := st.UpsertSeerrServer(ctx, SeerrServerInput{
		JellyfinServerID:   srv.ID,
		Name:               "Jellyseerr",
		URL:                "http://seerr:5055/",
		APIKey:             "seerr-api-secret",
		TMDBAPIKey:         "tmdb-api-secret",
		Enabled:            true,
		ActionMode:         SeerrActionModeMP4,
		TVRequestScope:     SeerrTVScopeSeason,
		ShowExistingStatus: true,
		RateLimitPerHour:   15,
	})
	if err != nil {
		t.Fatalf("UpsertSeerrServer: %v", err)
	}
	seerrJSON, _ := json.Marshal(seerrSrv)
	seerrLogStr := slog.AnyValue(*seerrSrv).Resolve().String()
	for _, secret := range []string{"seerr-api-secret", "tmdb-api-secret"} {
		if strings.Contains(string(seerrJSON), secret) || strings.Contains(seerrLogStr, secret) {
			t.Fatalf("seerr secret %q leaked in JSON or logs", secret)
		}
	}

	// Updating without keys preserves encrypted keys.
	seerrUpdated, err := st.UpsertSeerrServer(ctx, SeerrServerInput{
		JellyfinServerID:   srv.ID,
		Name:               "Seerr 2",
		URL:                "http://seerr:5055",
		Enabled:            true,
		ActionMode:         SeerrActionModeExternal,
		TVRequestScope:     SeerrTVScopeAll,
		ShowExistingStatus: false,
		RateLimitPerHour:   20,
	})
	if err != nil || seerrUpdated.APIKey != "seerr-api-secret" || seerrUpdated.TMDBAPIKey != "tmdb-api-secret" {
		t.Fatalf("expected keys preserved on update, got err=%v", err)
	}

	seerrUID := 7
	if err := st.UpdateUserSeerrSettings(ctx, user.ID, true, &seerrUID); err != nil {
		t.Fatalf("UpdateUserSeerrSettings: %v", err)
	}
	reloadedUser, err := st.GetUser(ctx, user.ID)
	if err != nil || !reloadedUser.SeerrEnabled || reloadedUser.SeerrUserID == nil || *reloadedUser.SeerrUserID != 7 {
		t.Fatalf("unexpected user seerr fields: %+v err=%v", reloadedUser, err)
	}

	// Deleting user cascades sync config and state.
	if err := st.DeleteUser(ctx, user.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if _, err := st.GetUserSyncConfig(ctx, user.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected sync config cascade deleted, got %v", err)
	}
	// Deleting server cascades seerr server.
	if err := st.DeleteServer(ctx, srv.ID); err != nil {
		t.Fatalf("DeleteServer: %v", err)
	}
	if _, err := st.GetSeerrServerByJellyfinServerID(ctx, srv.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected seerr server cascade deleted, got %v", err)
	}
}
