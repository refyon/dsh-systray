package syncv2

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"dsh-systray/internal/cloudsync"
)

func TestManagerOneDriveLifecycle(t *testing.T) {
	ctx := context.Background()
	cur := cloudsync.NewFakeProvider()
	path := filepath.Join(t.TempDir(), "sync-credentials.json")
	creds, err := cloudsync.NewFileCredentialStore(path)
	if err != nil {
		t.Fatalf("NewFileCredentialStore: %v", err)
	}
	mgr := &Manager{cfg: Config{Provider: cloudsync.ProviderOneDrive, DeviceID: "dev-a"}, provider: cur, creds: creds}

	status, err := mgr.CompleteOneDriveAuth(ctx, "", "fake-code", "state", "verifier")
	if err != nil {
		t.Fatalf("CompleteOneDriveAuth: %v", err)
	}
	if !status.LoggedIn || status.AccountID != "fake-user" || !status.QuotaKnown {
		t.Fatalf("status = %+v", status)
	}
	if mgr.Config().AccountID != "fake-user" {
		t.Fatalf("account id not recorded: %+v", mgr.Config())
	}

	settings, err := mgr.Settings(ctx)
	if err != nil {
		t.Fatalf("Settings: %v", err)
	}
	if _, err := settings.Put(ctx, "autostart", true); err != nil {
		t.Fatalf("Put: %v", err)
	}

	reloaded := &Manager{cfg: Config{Provider: cloudsync.ProviderOneDrive, DeviceID: "dev-a", AccountID: "fake-user"}, provider: cur, creds: creds}
	status, err = reloaded.Restore(ctx)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !status.LoggedIn || status.AccountName == "" {
		t.Fatalf("restored status = %+v", status)
	}
	settings2, err := reloaded.Settings(ctx)
	if err != nil {
		t.Fatalf("Settings reloaded: %v", err)
	}
	merged, err := settings2.ReadMerged(ctx)
	if err != nil {
		t.Fatalf("ReadMerged: %v", err)
	}
	if got := string(merged["autostart"].Value); got != "true" {
		t.Fatalf("autostart = %s", got)
	}

	if _, err := reloaded.Refresh(ctx); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	oldSpace, err := reloaded.Space(ctx)
	if err != nil {
		t.Fatalf("Space before refresh: %v", err)
	}
	reloaded.mu.Lock()
	reloaded.token.ExpiresAt = time.Now().Add(time.Minute)
	reloaded.token.RefreshToken = "fake-refresh"
	reloaded.mu.Unlock()
	if _, err := reloaded.Space(ctx); err != nil {
		t.Fatalf("Space after expired token: %v", err)
	}
	reloaded.mu.Lock()
	gotAccess := reloaded.token.AccessToken
	newSpace := reloaded.space
	reloaded.mu.Unlock()
	if oldSpace == newSpace {
		t.Fatal("Space cache was not invalidated after token refresh")
	}
	if gotAccess != "fake-access-refreshed" {
		t.Fatalf("token was not refreshed: %q", gotAccess)
	}
	if _, err := reloaded.Logout(ctx); err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if _, ok, err := creds.Load(ctx, cur.ID(), "fake-user"); err != nil || ok {
		t.Fatalf("credential after logout = %v, %v", ok, err)
	}
}
