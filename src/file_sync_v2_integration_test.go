package main

import (
	"context"
	"path/filepath"
	"testing"

	"dsh-systray/internal/cloudsync"
	"dsh-systray/internal/syncv2"
)

func TestFileSyncForceReuploadKeepsEntries(t *testing.T) {
	dir := setupFileSyncTest(t)
	fsWriteFile(t, filepath.Join(dir, "src", "a.txt"), "hello")
	fsSetEntry(t, fileSyncEntry{ID: "e1", Name: "notes", Kind: "dir", SourcePath: filepath.Join(dir, "src")})
	fileSyncMu.Lock()
	fileSyncScanAllLocked()
	fileSyncCur.UserID, fileSyncCur.Backend = "legacy", "cloudflare-legacy"
	m := fileSyncCur.Entries[0].Files["a.txt"]
	m.SyncedSha, m.Rev = m.Sha256, 7
	fileSyncCur.Entries[0].Files["a.txt"] = m
	fileSyncMu.Unlock()

	fileSyncForceReupload()

	fileSyncMu.Lock()
	defer fileSyncMu.Unlock()
	if len(fileSyncCur.Entries) != 1 {
		t.Fatalf("entries = %+v", fileSyncCur.Entries)
	}
	if m := fileSyncCur.Entries[0].Files["a.txt"]; m.SyncedSha != "" || m.Rev != 0 {
		t.Fatalf("migration should clear synced hash: %+v", m)
	}
}

func TestFileSyncAccountSwitchKeepsEntries(t *testing.T) {
	dir := setupFileSyncTest(t)
	fsWriteFile(t, filepath.Join(dir, "src", "a.txt"), "hello")
	fsSetEntry(t, fileSyncEntry{ID: "e1", Name: "notes", Kind: "dir", SourcePath: filepath.Join(dir, "src")})
	fileSyncMu.Lock()
	fileSyncScanAllLocked()
	fileSyncCur.UserID = "u1"
	fileSyncCur.Backend = "onedrive"
	e := &fileSyncCur.Entries[0]
	m := e.Files["a.txt"]
	m.SyncedSha = m.Sha256
	e.Files["a.txt"] = m
	fileSyncMu.Unlock()

	fileSyncOnV2AccountLogin("u2", "cloudflare")
	fileSyncMu.Lock()
	if len(fileSyncCur.Entries) != 1 || fileSyncCur.UserID != "u2" || fileSyncCur.Backend != "cloudflare" {
		t.Fatalf("state after switch = %+v", fileSyncCur)
	}
	if m := fileSyncCur.Entries[0].Files["a.txt"]; m.SyncedSha != "" {
		t.Fatalf("SyncedSha should be cleared after backend switch: %+v", m)
	}
	m = fileSyncCur.Entries[0].Files["a.txt"]
	m.SyncedSha = m.Sha256
	fileSyncCur.Entries[0].Files["a.txt"] = m
	fileSyncMu.Unlock()

	fileSyncOnV2AccountLogin("u2", "cloudflare")
	fileSyncMu.Lock()
	defer fileSyncMu.Unlock()
	if m := fileSyncCur.Entries[0].Files["a.txt"]; m.SyncedSha == "" {
		t.Fatalf("same account/backend must keep SyncedSha: %+v", m)
	}
}

func TestFileSyncCheckWithV2Remote(t *testing.T) {
	dir := setupFileSyncTest(t)
	src := filepath.Join(dir, "src")
	fsWriteFile(t, filepath.Join(src, "a.txt"), "hello")
	fsSetEntry(t, fileSyncEntry{ID: "e1", Name: "notes", Kind: "dir", SourcePath: src})

	provider := cloudsync.NewFakeProvider()
	mgr, err := syncv2.NewWithProvider(syncv2.Config{
		Provider:       cloudsync.ProviderOneDrive,
		CredentialPath: filepath.Join(t.TempDir(), "sync-credentials.json"),
		DeviceID:       "dev-a",
	}, provider)
	if err != nil {
		t.Fatalf("NewWithProvider: %v", err)
	}
	if _, err := mgr.CompleteOneDriveAuth(context.Background(), "", "fake-code", "", ""); err != nil {
		t.Fatalf("CompleteOneDriveAuth: %v", err)
	}
	remote := &v2FileRemote{mgr: mgr}
	if _, err := remote.CreateEntry(context.Background(), fileSyncEntryBody{ID: "e1", Name: "notes", Kind: "dir", SourcePath: src}); err != nil {
		t.Fatalf("CreateEntry: %v", err)
	}
	syncV2ActiveFlag.Store(true)
	syncV2DeviceIDValue.Store("dev-a")
	t.Cleanup(func() { syncV2ActiveFlag.Store(false) })

	res, err := fileSyncCheck(context.Background(), remote)
	if err != nil {
		t.Fatalf("fileSyncCheck: %v", err)
	}
	if res.Uploaded != 1 {
		t.Fatalf("uploaded = %d, want 1", res.Uploaded)
	}
	if got, err := remote.Download(context.Background(), "e1", "a.txt"); err != nil || string(got) != "hello" {
		t.Fatalf("remote download = %q, %v", got, err)
	}
	if m := fsEntry(t, 0).Files["a.txt"]; m.SyncedSha == "" || m.Sha256 != m.SyncedSha {
		t.Fatalf("local file state = %+v", m)
	}
}
