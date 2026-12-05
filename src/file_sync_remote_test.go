package main

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"dsh-systray/internal/cloudsync"
	"dsh-systray/internal/syncv2"
)

func TestV2FileRemoteUploadAndSync(t *testing.T) {
	ctx := context.Background()
	provider := cloudsync.NewFakeProvider()
	mgr, err := syncv2.NewWithProvider(syncv2.Config{
		Provider:       cloudsync.ProviderOneDrive,
		CredentialPath: filepath.Join(t.TempDir(), "sync-credentials.json"),
		DeviceID:       "dev-a",
	}, provider)
	if err != nil {
		t.Fatalf("NewWithProvider: %v", err)
	}
	if _, err := mgr.CompleteOneDriveAuth(ctx, "", "fake-code", "", ""); err != nil {
		t.Fatalf("CompleteOneDriveAuth: %v", err)
	}
	remote := &v2FileRemote{mgr: mgr}
	if _, err := remote.CreateEntry(ctx, fileSyncEntryBody{ID: "e1", Name: "docs", Kind: "dir"}); err != nil {
		t.Fatalf("CreateEntry: %v", err)
	}
	data := []byte("hello")
	sha := fileSyncHashBytes(data)
	if _, err := remote.Upload(ctx, "e1", "a.txt", data, sha, 100); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	got, err := remote.Download(ctx, "e1", "a.txt")
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("Download = %q, %v", got, err)
	}
	resp, err := remote.Sync(ctx, fileSyncRequest{})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if len(resp.Entries) != 1 || len(resp.Actions) != 2 {
		t.Fatalf("Sync response = %+v", resp)
	}
	kinds := map[string]bool{}
	for _, a := range resp.Actions {
		kinds[a.Kind] = true
	}
	if !kinds["create_entry"] || !kinds["download"] {
		t.Fatalf("actions = %+v", resp.Actions)
	}
	if _, err := remote.Quota(ctx); err != nil {
		t.Fatalf("Quota: %v", err)
	}
}

func TestV2FileRemoteDeleteObject(t *testing.T) {
	ctx := context.Background()
	provider := cloudsync.NewFakeProvider()
	mgr, err := syncv2.NewWithProvider(syncv2.Config{
		Provider:       cloudsync.ProviderOneDrive,
		CredentialPath: filepath.Join(t.TempDir(), "sync-credentials.json"),
		DeviceID:       "dev-a",
	}, provider)
	if err != nil {
		t.Fatalf("NewWithProvider: %v", err)
	}
	if _, err := mgr.CompleteOneDriveAuth(ctx, "", "fake-code", "", ""); err != nil {
		t.Fatalf("CompleteOneDriveAuth: %v", err)
	}
	remote := &v2FileRemote{mgr: mgr}
	if _, err := remote.CreateEntry(ctx, fileSyncEntryBody{ID: "e1", Name: "docs", Kind: "dir"}); err != nil {
		t.Fatalf("CreateEntry: %v", err)
	}
	if _, err := remote.Upload(ctx, "e1", "a.txt", []byte("hello"), fileSyncHashBytes([]byte("hello")), 100); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if _, err := remote.DeleteObject(ctx, "e1", "a.txt"); err != nil {
		t.Fatalf("DeleteObject: %v", err)
	}
	resp, err := remote.Sync(ctx, fileSyncRequest{
		Entries: []fileSyncEntryBody{{ID: "e1", Name: "docs", Kind: "dir"}},
		Files:   []fileSyncLocalMeta{{EntryID: "e1", RelPath: "a.txt", Size: 5, Sha256: fileSyncHashBytes([]byte("hello")), Mtime: 100}},
	})
	if err != nil {
		t.Fatalf("Sync: %v", err)
	}
	for _, a := range resp.Actions {
		if a.Kind == "remove_file" {
			return
		}
	}
	t.Fatalf("actions = %+v, want remove_file", resp.Actions)
}
