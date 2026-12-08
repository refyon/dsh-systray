package syncv2

import (
	"testing"

	"dsh-systray/internal/cloudsync"
)

func fileOps() []cloudsync.Op {
	return []cloudsync.Op{
		{OpID: "1", HLC: cloudsync.HLC{Wall: 1000, Device: "dev-a"}, Type: cloudsync.OpAddEntry, EntryID: "e1", Name: "docs", Kind: cloudsync.EntryKindDir},
		{OpID: "2", HLC: cloudsync.HLC{Wall: 1100, Device: "dev-a"}, Type: cloudsync.OpPutFile, EntryID: "e1", RelPath: "a.txt", Blob: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Size: 5, MTime: 100},
	}
}

func TestSnapshotFromOps(t *testing.T) {
	snap := SnapshotFromOps(fileOps())
	if len(snap.Entries) != 1 || snap.Entries["e1"].Name != "docs" {
		t.Fatalf("entries = %+v", snap.Entries)
	}
	f, ok := snap.Files[fileKey("e1", "a.txt")]
	if !ok || f.Size != 5 || f.MTime != 100 {
		t.Fatalf("file = %+v", f)
	}
}

func TestSnapshotFromOpsRepairsMissingEntry(t *testing.T) {
	blob := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	ops := []cloudsync.Op{
		{OpID: "1", HLC: cloudsync.HLC{Wall: 1000, Device: "dev-a"}, Type: cloudsync.OpPutFile, EntryID: "e1", RelPath: "note.txt", Blob: blob, Size: 5, MTime: 100},
		{OpID: "2", HLC: cloudsync.HLC{Wall: 1100, Device: "dev-a"}, Type: cloudsync.OpRemoveEntry, EntryID: "e2"},
		{OpID: "3", HLC: cloudsync.HLC{Wall: 1200, Device: "dev-a"}, Type: cloudsync.OpPutFile, EntryID: "e2", RelPath: "x.txt", Blob: blob, Size: 1},
		{OpID: "4", HLC: cloudsync.HLC{Wall: 1300, Device: "dev-a"}, Type: cloudsync.OpPutFile, EntryID: "e3", RelPath: "sub/a.txt", Blob: blob, Size: 1},
	}
	snap := SnapshotFromOps(ops)
	e, ok := snap.Entries["e1"]
	if !ok || e.Name != "note.txt" || e.Kind != cloudsync.EntryKindFile {
		t.Fatalf("缺条目登记的根级文件应补最小条目：%+v", snap.Entries)
	}
	if _, ok := snap.Files[fileKey("e1", "note.txt")]; !ok {
		t.Fatalf("files = %+v", snap.Files)
	}
	if _, ok := snap.Entries["e2"]; ok {
		t.Fatalf("已删除条目不应被 put_file 复活：%+v", snap.Entries)
	}
	if _, ok := snap.Entries["e3"]; ok {
		t.Fatalf("非根级路径不应猜条目：%+v", snap.Entries)
	}
}

func TestLiveBlobsIgnoresDeletedAndEmpty(t *testing.T) {
	blobA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	blobB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	ops := []cloudsync.Op{
		{OpID: "1", HLC: cloudsync.HLC{Wall: 1000, Device: "dev-a"}, Type: cloudsync.OpAddEntry, EntryID: "e1", Name: "a.txt", Kind: cloudsync.EntryKindFile},
		{OpID: "2", HLC: cloudsync.HLC{Wall: 1100, Device: "dev-a"}, Type: cloudsync.OpPutFile, EntryID: "e1", RelPath: "a.txt", Blob: blobA, Size: 5},
		{OpID: "3", HLC: cloudsync.HLC{Wall: 1200, Device: "dev-a"}, Type: cloudsync.OpPutFile, EntryID: "e1", RelPath: "a.txt", Blob: blobB, Size: 6},
	}
	live := LiveBlobs(ops)
	if !live[blobB] || live[blobA] {
		t.Fatalf("只应保留最新 blob：%v", live)
	}

	ops = append(ops, cloudsync.Op{OpID: "4", HLC: cloudsync.HLC{Wall: 1300, Device: "dev-a"}, Type: cloudsync.OpRemoveFile, EntryID: "e1", RelPath: "a.txt"})
	if live := LiveBlobs(ops); len(live) != 0 {
		t.Fatalf("删除后不应残留存活 blob：%v", live)
	}
}

func TestPlanFileActionsDownloadAndCreate(t *testing.T) {
	snap := SnapshotFromOps(fileOps())
	actions := PlanFileActions(nil, nil, snap)
	var create, download int
	for _, a := range actions {
		switch a.Kind {
		case "create_entry":
			create++
		case "download":
			download++
		}
	}
	if create != 1 || download != 1 {
		t.Fatalf("actions = %+v", actions)
	}
}

func TestPlanFileActionsLocalNewerUploads(t *testing.T) {
	snap := SnapshotFromOps(fileOps())
	actions := PlanFileActions(
		[]FileLocalEntry{{ID: "e1", Name: "docs", Kind: cloudsync.EntryKindDir}},
		[]FileLocalFile{{EntryID: "e1", RelPath: "a.txt", SHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Size: 6, MTime: 200}},
		snap,
	)
	if len(actions) != 1 || actions[0].Kind != "upload" {
		t.Fatalf("actions = %+v", actions)
	}
}

func TestPlanFileActionsRemoteNewerDownloads(t *testing.T) {
	snap := SnapshotFromOps(fileOps())
	actions := PlanFileActions(
		[]FileLocalEntry{{ID: "e1", Name: "docs", Kind: cloudsync.EntryKindDir}},
		[]FileLocalFile{{EntryID: "e1", RelPath: "a.txt", SHA256: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Size: 6, MTime: 50}},
		snap,
	)
	if len(actions) != 1 || actions[0].Kind != "download" {
		t.Fatalf("actions = %+v", actions)
	}
}
