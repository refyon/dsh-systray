package cloudsync

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestFileCredentialStoreRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sync-credentials.json")
	store, err := NewFileCredentialStore(path)
	if err != nil {
		t.Fatalf("NewFileCredentialStore: %v", err)
	}
	ctx := context.Background()
	if _, ok, err := store.Load(ctx, "onedrive", "user-1"); err != nil || ok {
		t.Fatalf("Load empty = %v, %v", ok, err)
	}
	want := TokenSet{
		AccessToken:  "access-token-value",
		RefreshToken: "refresh-token-value",
		TokenType:    "Bearer",
		Scope:        "Files.ReadWrite.AppFolder",
		ExpiresAt:    time.Unix(1765000000, 0),
	}
	if err := store.Save(ctx, "onedrive", "user-1", want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, ok, err := store.Load(ctx, "onedrive", "user-1")
	if err != nil || !ok {
		t.Fatalf("Load = %v, %v", ok, err)
	}
	if got.AccessToken != want.AccessToken || got.RefreshToken != want.RefreshToken || !got.ExpiresAt.Equal(want.ExpiresAt) {
		t.Fatalf("token roundtrip = %+v", got)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("credentials mode = %o, want 600", info.Mode().Perm())
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(raw), "user-1") {
		t.Fatal("credential file must not contain account id in clear")
	}
	if err := store.Delete(ctx, "onedrive", "user-1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok, err := store.Load(ctx, "onedrive", "user-1"); err != nil || ok {
		t.Fatalf("Load after delete = %v, %v", ok, err)
	}
}

func TestFileCredentialStoreRejectsEmpty(t *testing.T) {
	if _, err := NewFileCredentialStore(""); err == nil {
		t.Fatal("expected empty path error")
	}
}
