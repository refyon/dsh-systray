package syncv2

import (
	"sort"
	"strings"

	"dsh-systray/internal/cloudsync"
)

type FileEntryMeta struct {
	ID           string
	Name         string
	Kind         string
	SourcePath   string
	OriginDevice string
	CreatedAt    int64
	UpdatedAt    int64
}

type FileBlobMeta struct {
	EntryID   string
	RelPath   string
	SHA256    string
	Size      int64
	MTime     int64
	UpdatedAt int64
	Deleted   bool
}

type FileSnapshot struct {
	Entries map[string]FileEntryMeta
	Files   map[string]FileBlobMeta
}

type FileLocalEntry struct {
	ID         string
	Name       string
	Kind       string
	SourcePath string
}

type FileLocalFile struct {
	EntryID string
	RelPath string
	SHA256  string
	Size    int64
	MTime   int64
}

type FileAction struct {
	Kind         string
	EntryID      string
	Name         string
	EntryKind    string
	OriginDevice string
	SourcePath   string
	RelPath      string
	SHA256       string
	Size         int64
	MTime        int64
	Rev          int64
}

func fileKey(entryID, rel string) string { return entryID + "\x00" + rel }

// SnapshotFromOps 把文件 op-log 折叠成当前远端状态。
func SnapshotFromOps(ops []cloudsync.Op) FileSnapshot {
	snap := FileSnapshot{Entries: map[string]FileEntryMeta{}, Files: map[string]FileBlobMeta{}}
	removed := map[string]bool{}
	for _, op := range ops {
		switch op.Type {
		case cloudsync.OpAddEntry:
			snap.Entries[op.EntryID] = FileEntryMeta{
				ID: op.EntryID, Name: op.Name, Kind: op.Kind, OriginDevice: op.HLC.Device,
				CreatedAt: op.HLC.Wall, UpdatedAt: op.HLC.Wall,
			}
		case cloudsync.OpRenameEntry:
			if e, ok := snap.Entries[op.EntryID]; ok {
				e.Name = op.Name
				e.UpdatedAt = op.HLC.Wall
				snap.Entries[op.EntryID] = e
			}
		case cloudsync.OpRemoveEntry:
			removed[op.EntryID] = true
			delete(snap.Entries, op.EntryID)
			for key, f := range snap.Files {
				if f.EntryID == op.EntryID {
					delete(snap.Files, key)
				}
			}
		case cloudsync.OpSetSourcePath:
			if e, ok := snap.Entries[op.EntryID]; ok {
				e.SourcePath = op.SourcePath
				e.UpdatedAt = op.HLC.Wall
				snap.Entries[op.EntryID] = e
			}
		case cloudsync.OpPutFile:
			if _, ok := snap.Entries[op.EntryID]; !ok {
				if removed[op.EntryID] || strings.Contains(op.RelPath, "/") {
					continue
				}
				// 兼容旧数据：文件已上传但条目登记缺失（迁移/重传曾丢弃 create_entry），
				// 根级文件按相对路径补最小条目，否则接收端看不到这些文件。
				snap.Entries[op.EntryID] = FileEntryMeta{
					ID: op.EntryID, Name: op.RelPath, Kind: cloudsync.EntryKindFile,
					OriginDevice: op.HLC.Device, CreatedAt: op.HLC.Wall, UpdatedAt: op.HLC.Wall,
				}
			}
			snap.Files[fileKey(op.EntryID, op.RelPath)] = FileBlobMeta{
				EntryID: op.EntryID, RelPath: op.RelPath, SHA256: op.Blob,
				Size: op.Size, MTime: op.MTime, UpdatedAt: op.HLC.Wall,
			}
		case cloudsync.OpRemoveFile:
			if _, ok := snap.Entries[op.EntryID]; !ok {
				continue
			}
			key := fileKey(op.EntryID, op.RelPath)
			f, ok := snap.Files[key]
			if !ok {
				f = FileBlobMeta{EntryID: op.EntryID, RelPath: op.RelPath}
			}
			f.Deleted = true
			f.SHA256 = ""
			f.UpdatedAt = op.HLC.Wall
			snap.Files[key] = f
		}
	}
	return snap
}

// LiveBlobs 当前快照仍在引用的 blob 集合（供 Space.PruneBlobs 判断哪些旧版本可以回收）。
func LiveBlobs(ops []cloudsync.Op) map[string]bool {
	snap := SnapshotFromOps(ops)
	live := make(map[string]bool, len(snap.Files))
	for _, f := range snap.Files {
		if f.Deleted || f.SHA256 == "" {
			continue
		}
		live[f.SHA256] = true
	}
	return live
}

// PlanFileActions 计算远端与本地之间的创建/上传/下载/删除动作。
func PlanFileActions(localEntries []FileLocalEntry, localFiles []FileLocalFile, snap FileSnapshot) []FileAction {
	remoteIDs := make(map[string]bool, len(snap.Entries))
	for id := range snap.Entries {
		remoteIDs[id] = true
	}
	localByID := make(map[string]FileLocalEntry, len(localEntries))
	for _, e := range localEntries {
		localByID[e.ID] = e
	}
	localFilesByKey := make(map[string]FileLocalFile, len(localFiles))
	for _, f := range localFiles {
		localFilesByKey[fileKey(f.EntryID, f.RelPath)] = f
	}

	var actions []FileAction
	for id, e := range snap.Entries {
		if _, ok := localByID[id]; ok {
			continue
		}
		actions = append(actions, FileAction{
			Kind: "create_entry", EntryID: id, Name: e.Name, EntryKind: e.Kind,
			OriginDevice: e.OriginDevice, SourcePath: e.SourcePath,
		})
	}
	for _, e := range localEntries {
		if remoteIDs[e.ID] {
			continue
		}
		actions = append(actions, FileAction{
			Kind: "create_entry", EntryID: e.ID, Name: e.Name, EntryKind: e.Kind, SourcePath: e.SourcePath,
		})
	}

	for key, remote := range snap.Files {
		localFile, localOK := localFilesByKey[key]
		if remote.Deleted {
			if localOK && localFile.MTime <= remote.UpdatedAt/1000 {
				actions = append(actions, FileAction{Kind: "remove_file", EntryID: remote.EntryID, RelPath: remote.RelPath, Rev: remote.UpdatedAt})
			}
			continue
		}
		if !localOK {
			actions = append(actions, downloadAction(remote))
			continue
		}
		if localFile.SHA256 == remote.SHA256 {
			continue
		}
		if remote.MTime > localFile.MTime {
			actions = append(actions, downloadAction(remote))
			continue
		}
		actions = append(actions, uploadAction(localFile))
	}

	for key, localFile := range localFilesByKey {
		if _, ok := snap.Files[key]; ok {
			continue
		}
		if _, entryOK := snap.Entries[localFile.EntryID]; !entryOK {
			continue
		}
		actions = append(actions, uploadAction(localFile))
	}
	sort.SliceStable(actions, func(i, j int) bool {
		if actions[i].Kind != actions[j].Kind {
			return actions[i].Kind < actions[j].Kind
		}
		if actions[i].EntryID != actions[j].EntryID {
			return actions[i].EntryID < actions[j].EntryID
		}
		return actions[i].RelPath < actions[j].RelPath
	})
	return actions
}

func downloadAction(remote FileBlobMeta) FileAction {
	return FileAction{
		Kind: "download", EntryID: remote.EntryID, RelPath: remote.RelPath,
		SHA256: remote.SHA256, Size: remote.Size, MTime: remote.MTime, Rev: remote.UpdatedAt,
	}
}

func uploadAction(local FileLocalFile) FileAction {
	return FileAction{
		Kind: "upload", EntryID: local.EntryID, RelPath: local.RelPath,
		SHA256: local.SHA256, Size: local.Size, MTime: local.MTime,
	}
}
