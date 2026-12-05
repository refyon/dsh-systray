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
