package cloudsync

import (
	"context"
	"testing"
)

func TestSettingsLWWAndMerge(t *testing.T) {
	_, store := newTestProvider(t)
	a := newTestSpace(t, store, "dev-a", 1000)
	b := newTestSpace(t, store, "dev-b", 1000)
	sa, err := NewSettingsStore(a)
	if err != nil {
		t.Fatalf("NewSettingsStore A: %v", err)
	}
	sb, err := NewSettingsStore(b)
	if err != nil {
		t.Fatalf("NewSettingsStore B: %v", err)
	}
	ctx := context.Background()

	if _, err := sa.Put(ctx, "autostart", true); err != nil {
		t.Fatalf("Put A: %v", err)
	}
	merged, err := sb.ReadMerged(ctx)
	if err != nil {
		t.Fatalf("ReadMerged B: %v", err)
	}
	if got := string(merged["autostart"].Value); got != "true" {
		t.Fatalf("autostart = %s, want true", got)
	}

	if _, err := sb.Put(ctx, "autostart", false); err != nil {
		t.Fatalf("Put B: %v", err)
	}
	merged, err = sa.ReadMerged(ctx)
	if err != nil {
		t.Fatalf("ReadMerged A: %v", err)
	}
	if got := string(merged["autostart"].Value); got != "false" {
		t.Fatalf("autostart = %s, want false", got)
	}

	if _, err := sa.Put(ctx, "harness:prerelease", true); err != nil {
		t.Fatalf("Put prerelease: %v", err)
	}
	merged, err = sb.ReadMerged(ctx)
	if err != nil {
		t.Fatalf("ReadMerged B keys: %v", err)
	}
	if len(merged) != 2 {
		t.Fatalf("merged keys = %d, want 2", len(merged))
	}
	if _, ok := merged["harness:prerelease"]; !ok {
		t.Fatal("missing prerelease key")
	}
}

func TestSettingsObserveRemoteClockBeforeWrite(t *testing.T) {
	_, store := newTestProvider(t)
	a := newTestSpace(t, store, "dev-a", 2000)
	b := newTestSpace(t, store, "dev-b", 1000)
	sa, _ := NewSettingsStore(a)
	sb, _ := NewSettingsStore(b)
	ctx := context.Background()
	if _, err := sa.Put(ctx, "k", "remote"); err != nil {
		t.Fatalf("Put A: %v", err)
	}
	if _, err := sb.ReadMerged(ctx); err != nil {
		t.Fatalf("ReadMerged B: %v", err)
	}
	if _, err := sb.Put(ctx, "k", "local-after-observe"); err != nil {
		t.Fatalf("Put B: %v", err)
	}
	merged, err := sa.ReadMerged(ctx)
	if err != nil {
		t.Fatalf("ReadMerged A: %v", err)
	}
	if got := string(merged["k"].Value); got != `"local-after-observe"` {
		t.Fatalf("k = %s", got)
	}
}

func TestSettingsRejectsEmptyKey(t *testing.T) {
	_, store := newTestProvider(t)
	sp := newTestSpace(t, store, "dev-a", 1000)
	ss, err := NewSettingsStore(sp)
	if err != nil {
		t.Fatalf("NewSettingsStore: %v", err)
	}
	if _, err := ss.Put(context.Background(), "", true); err == nil {
		t.Fatal("expected empty-key error")
	}
}

func TestSettingsSurviveBackendSwitch(t *testing.T) {
	_, srcStore := newTestProvider(t)
	_, dstStore := newTestProvider(t)
	ctx := context.Background()
	a := newTestSpace(t, srcStore, "dev-a", 1000)
	sa, err := NewSettingsStore(a)
	if err != nil {
		t.Fatalf("NewSettingsStore: %v", err)
	}
	if _, err := sa.Put(ctx, "autostart", true); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := CopyObjects(ctx, srcStore, dstStore, SpaceRoot); err != nil {
		t.Fatalf("CopyObjects: %v", err)
	}
	c := newTestSpace(t, dstStore, "dev-c", 2000)
	sc, err := NewSettingsStore(c)
	if err != nil {
		t.Fatalf("NewSettingsStore C: %v", err)
	}
	merged, err := sc.ReadMerged(ctx)
	if err != nil {
		t.Fatalf("ReadMerged C: %v", err)
	}
	if got := string(merged["autostart"].Value); got != "true" {
		t.Fatalf("autostart after switch = %s, want true", got)
	}
}

func TestMergeSettingsDeterministic(t *testing.T) {
	records := []SettingRecord{
		{Key: "b", Value: []byte("1"), OpID: "b1", HLC: HLC{Wall: 2, Device: "a"}},
		{Key: "a", Value: []byte("2"), OpID: "a1", HLC: HLC{Wall: 1, Device: "a"}},
	}
	got := MergeSettings(records)
	if len(got) != 2 || got[0].Key != "a" || got[1].Key != "b" {
		t.Fatalf("MergeSettings = %+v", got)
	}
}
