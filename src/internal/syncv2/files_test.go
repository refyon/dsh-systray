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

// TestPlanFileActionsRemoveEntryTombstone 远端移除过、本机还留着的条目要下发 remove_entry；
// 重新登记之后墓碑作废（不能把本机又删一遍）；本机没有该条目时不下发动作。
func TestPlanFileActionsRemoveEntryTombstone(t *testing.T) {
	local := []FileLocalEntry{{ID: "e1", Name: "scripts", Kind: cloudsync.EntryKindDir}}
	ops := []cloudsync.Op{
		{OpID: "1", HLC: cloudsync.HLC{Wall: 1000, Device: "dev-a"}, Type: cloudsync.OpAddEntry, EntryID: "e1", Name: "scripts", Kind: cloudsync.EntryKindDir},
		{OpID: "2", HLC: cloudsync.HLC{Wall: 2000, Device: "dev-b"}, Type: cloudsync.OpRemoveEntry, EntryID: "e1"},
	}
	actions := PlanFileActions(local, nil, SnapshotFromOps(ops))
	if len(actions) != 1 || actions[0].Kind != "remove_entry" || actions[0].EntryID != "e1" {
		t.Fatalf("远端移除过的条目应下发 remove_entry：%+v", actions)
	}
	if actions[0].Rev != 2000 {
		t.Fatalf("remove_entry 应带墓碑时间：%+v", actions[0])
	}

	// 本机没有该条目：墓碑不产生任何动作。
	if actions := PlanFileActions(nil, nil, SnapshotFromOps(ops)); len(actions) != 0 {
		t.Fatalf("本机无该条目时不应产生动作：%+v", actions)
	}

	// 重新登记（add_entry 晚于 remove_entry）：墓碑作废，本机也有该条目 → 无动作。
	ops = append(ops, cloudsync.Op{OpID: "3", HLC: cloudsync.HLC{Wall: 3000, Device: "dev-b"},
		Type: cloudsync.OpAddEntry, EntryID: "e1", Name: "scripts", Kind: cloudsync.EntryKindDir})
	if actions := PlanFileActions(local, nil, SnapshotFromOps(ops)); len(actions) != 0 {
		t.Fatalf("重建后不应再有动作：%+v", actions)
	}

	// 没有墓碑、本机有而远端没有 → 仍按「补登记」处理（清单丢失自愈）。
	actions = PlanFileActions([]FileLocalEntry{{ID: "e9", Name: "mine", Kind: cloudsync.EntryKindDir}}, nil, SnapshotFromOps(nil))
	if len(actions) != 1 || actions[0].Kind != "create_entry" {
		t.Fatalf("无墓碑时应补登记：%+v", actions)
	}
}
