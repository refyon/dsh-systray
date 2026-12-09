package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"sort"
	"time"

	"dsh-systray/internal/cloudsync"
	"dsh-systray/internal/syncv2"
)

// fileSyncRemote 是文件同步引擎依赖的远端接口；旧 Cloudflare 客户端与同步 v2 都实现它。
type fileSyncRemote interface {
	Quota(ctx context.Context) (fileQuota, error)
	CreateEntry(ctx context.Context, e fileSyncEntryBody) (fileSyncRemoteEntry, error)
	SetSourcePath(ctx context.Context, entryID, sourcePath string) (fileSyncRemoteEntry, error)
	DeleteEntry(ctx context.Context, entryID string) error
	Sync(ctx context.Context, req fileSyncRequest) (fileSyncResponse, error)
	Upload(ctx context.Context, entryID, relPath string, data []byte, sha string, mtime int64) (fileUploadResponse, error)
	Download(ctx context.Context, entryID, relPath string) ([]byte, error)
	DeleteObject(ctx context.Context, entryID, relPath string) (fileQuota, error)
}

type legacyFileRemote struct {
	client *accountClient
	token  string
}

func (r *legacyFileRemote) Quota(ctx context.Context) (fileQuota, error) {
	return r.client.FilesQuota(ctx, r.token)
}
func (r *legacyFileRemote) CreateEntry(ctx context.Context, e fileSyncEntryBody) (fileSyncRemoteEntry, error) {
	return r.client.FilesCreateEntry(ctx, r.token, e)
}
func (r *legacyFileRemote) SetSourcePath(ctx context.Context, entryID, sourcePath string) (fileSyncRemoteEntry, error) {
	return r.client.FilesSetSourcePath(ctx, r.token, entryID, sourcePath)
}
func (r *legacyFileRemote) DeleteEntry(ctx context.Context, entryID string) error {
	return r.client.FilesDeleteEntry(ctx, r.token, entryID)
}
func (r *legacyFileRemote) Sync(ctx context.Context, req fileSyncRequest) (fileSyncResponse, error) {
	return r.client.FilesSync(ctx, r.token, req)
}
func (r *legacyFileRemote) Upload(ctx context.Context, entryID, relPath string, data []byte, sha string, mtime int64) (fileUploadResponse, error) {
	return r.client.FilesUpload(ctx, r.token, entryID, relPath, data, sha, mtime)
}
func (r *legacyFileRemote) Download(ctx context.Context, entryID, relPath string) ([]byte, error) {
	return r.client.FilesDownload(ctx, r.token, entryID, relPath)
}
func (r *legacyFileRemote) DeleteObject(ctx context.Context, entryID, relPath string) (fileQuota, error) {
	return r.client.FilesDeleteObject(ctx, r.token, entryID, relPath)
}

type v2FileRemote struct {
	mgr *syncv2.Manager
}

func (r *v2FileRemote) Quota(ctx context.Context) (fileQuota, error) {
	q, err := r.mgr.RefreshQuota(ctx)
	if err != nil {
		return fileSyncQuotaFromStatus(r.mgr.Status()), err
	}
	return fileQuota{Used: q.Used, Limit: q.Total, Tier: r.mgr.Status().Provider}, nil
}

// QuotaNow 强制刷新容量（删除条目/文件后界面要立刻反映；平时 5 分钟节流）。
func (r *v2FileRemote) QuotaNow(ctx context.Context) (fileQuota, error) {
	q, err := r.mgr.RefreshQuotaNow(ctx)
	if err != nil {
		return fileSyncQuotaFromStatus(r.mgr.Status()), err
	}
	return fileQuota{Used: q.Used, Limit: q.Total, Tier: r.mgr.Status().Provider}, nil
}

func (r *v2FileRemote) CreateEntry(ctx context.Context, e fileSyncEntryBody) (fileSyncRemoteEntry, error) {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return fileSyncRemoteEntry{}, fileSyncV2Error(err)
	}
	op := space.NewOp(cloudsync.OpAddEntry, e.ID)
	op.Name = e.Name
	op.Kind = e.Kind
	op.SourcePath = e.SourcePath
	if err := space.AppendOps(ctx, []cloudsync.Op{op}); err != nil {
		return fileSyncRemoteEntry{}, fileSyncV2Error(err)
	}
	return fileSyncRemoteEntry{
		ID: e.ID, Name: e.Name, Kind: e.Kind, SourcePath: e.SourcePath,
		OriginDevice: op.HLC.Device, CreatedAt: op.HLC.Wall / 1000, UpdatedAt: op.HLC.Wall / 1000,
	}, nil
}

func (r *v2FileRemote) SetSourcePath(ctx context.Context, entryID, sourcePath string) (fileSyncRemoteEntry, error) {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return fileSyncRemoteEntry{}, fileSyncV2Error(err)
	}
	op := space.NewOp(cloudsync.OpSetSourcePath, entryID)
	op.SourcePath = sourcePath
	if err := space.AppendOps(ctx, []cloudsync.Op{op}); err != nil {
		return fileSyncRemoteEntry{}, fileSyncV2Error(err)
	}
	return fileSyncRemoteEntry{ID: entryID, SourcePath: sourcePath, UpdatedAt: op.HLC.Wall / 1000}, nil
}

func (r *v2FileRemote) DeleteEntry(ctx context.Context, entryID string) error {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return fileSyncV2Error(err)
	}
	op := space.NewOp(cloudsync.OpRemoveEntry, entryID)
	return fileSyncV2Error(space.AppendOps(ctx, []cloudsync.Op{op}))
}

func (r *v2FileRemote) Sync(ctx context.Context, req fileSyncRequest) (fileSyncResponse, error) {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return fileSyncResponse{}, fileSyncV2Error(err)
	}
	ops, err := space.LoadOps(ctx)
	if err != nil {
		return fileSyncResponse{}, fileSyncV2Error(err)
	}
	snap := syncv2.SnapshotFromOps(ops)
	if len(req.Entries) > 0 && len(snap.Entries) == 0 {
		log.Printf("[files] 远端空间缺少条目元数据（本地 %d 条）：本轮不会产生同步动作", len(req.Entries))
	}
	localEntries := make([]syncv2.FileLocalEntry, 0, len(req.Entries))
	for _, e := range req.Entries {
		localEntries = append(localEntries, syncv2.FileLocalEntry{ID: e.ID, Name: e.Name, Kind: e.Kind, SourcePath: e.SourcePath})
	}
	localFiles := make([]syncv2.FileLocalFile, 0, len(req.Files))
	for _, f := range req.Files {
		localFiles = append(localFiles, syncv2.FileLocalFile{EntryID: f.EntryID, RelPath: f.RelPath, SHA256: f.Sha256, Size: f.Size, MTime: f.Mtime})
	}
	actions := syncv2.PlanFileActions(localEntries, localFiles, snap)

	resp := fileSyncResponse{Quota: fileSyncQuotaFromStatus(r.mgr.Status())}
	ids := make([]string, 0, len(snap.Entries))
	for id := range snap.Entries {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		e := snap.Entries[id]
		resp.Entries = append(resp.Entries, fileSyncRemoteEntry{
			ID: e.ID, Name: e.Name, Kind: e.Kind, OriginDevice: e.OriginDevice, SourcePath: e.SourcePath,
			CreatedAt: e.CreatedAt / 1000, UpdatedAt: e.UpdatedAt / 1000,
		})
	}
	for _, a := range actions {
		resp.Actions = append(resp.Actions, fileSyncAction{
			Kind: a.Kind, EntryID: a.EntryID, Name: a.Name, EntryKind: a.EntryKind,
			OriginDevice: a.OriginDevice, SourcePath: a.SourcePath, RelPath: a.RelPath,
			Size: a.Size, Sha256: a.SHA256, Mtime: a.MTime, Rev: a.Rev, Chunks: a.Chunks,
		})
	}
	for _, f := range snap.Files {
		if f.Deleted || f.SHA256 == "" {
			continue
		}
		resp.Files = append(resp.Files, fileSyncRemoteFile{
			EntryID: f.EntryID, RelPath: f.RelPath, Sha256: f.SHA256,
			Size: f.Size, Mtime: f.MTime, Rev: f.UpdatedAt,
		})
	}
	return resp, nil
}

func (r *v2FileRemote) Upload(ctx context.Context, entryID, relPath string, data []byte, sha string, mtime int64) (fileUploadResponse, error) {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return fileUploadResponse{}, fileSyncV2Error(err)
	}
	// 大文件分块上传：每块独立（可重试、可并发），相同内容的块跨版本/跨设备只存一份。
	var chunks []string
	contentHash := sha
	if len(data) > cloudsync.FileChunkThreshold {
		chunks, err = space.PutBlobChunked(ctx, data, cloudsync.FileChunkSize)
		if err != nil {
			return fileUploadResponse{}, fileSyncV2Error(err)
		}
		if contentHash == "" {
			sum := sha256.Sum256(data)
			contentHash = hex.EncodeToString(sum[:])
		}
	} else {
		hash, err := space.PutBlobFresh(ctx, data)
		if err != nil {
			return fileUploadResponse{}, fileSyncV2Error(err)
		}
		if sha != "" && hash != sha {
			return fileUploadResponse{}, errors.New("文件摘要不一致")
		}
		contentHash = hash
	}
	op := space.NewOp(cloudsync.OpPutFile, entryID)
	op.RelPath = relPath
	op.Blob = contentHash
	op.Size = int64(len(data))
	op.MTime = mtime
	op.Chunks = chunks
	if err := space.AppendOps(ctx, []cloudsync.Op{op}); err != nil {
		return fileUploadResponse{}, fileSyncV2Error(err)
	}
	q := fileSyncQuotaFromStatus(r.mgr.Status())
	return fileUploadResponse{Rev: op.HLC.Wall, Used: q.Used, Limit: q.Limit, Tier: q.Tier}, nil
}

func (r *v2FileRemote) Download(ctx context.Context, entryID, relPath string) ([]byte, error) {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return nil, fileSyncV2Error(err)
	}
	ops, err := space.LoadOps(ctx)
	if err != nil {
		return nil, fileSyncV2Error(err)
	}
	snap := syncv2.SnapshotFromOps(ops)
	f, ok := snap.Files[entryID+"\x00"+relPath]
	if !ok || f.Deleted || f.SHA256 == "" {
		return nil, fileSyncV2Error(cloudsync.ErrNotFound)
	}
	var data []byte
	if len(f.Chunks) > 0 {
		data, err = space.GetBlobChunked(ctx, f.SHA256, f.Chunks)
	} else {
		data, err = space.GetBlob(ctx, f.SHA256)
	}
	if err != nil {
		return nil, fileSyncV2Error(err)
	}
	return data, nil
}

// DownloadChunks 按块摘要取回并拼接（大文件快路径：对账动作里带着块列表，不必再读 op-log）。
func (r *v2FileRemote) DownloadChunks(ctx context.Context, sha string, chunks []string) ([]byte, error) {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return nil, fileSyncV2Error(err)
	}
	data, err := space.GetBlobChunked(ctx, sha, chunks)
	if err != nil {
		return nil, fileSyncV2Error(err)
	}
	return data, nil
}

// DownloadBlob 按内容哈希直接取文件内容：对账动作里已经带着 sha，不必为了反查哈希再读一遍 op-log。
//
// 为什么必须走这条路：v2 的 Download 每次都要 LoadOps（列出并读取所有设备的日志段）。一个条目有
// 几百个文件时，一次「应用远端改动」就是几百次全量日志列举，几分钟内就耗尽预算，表现为
// 「远端改动有 N 项未能应用：… context deadline exceeded」并且每轮重复（2026-12-08 现场：
// 658 个日志段 × 295 个文件）。
func (r *v2FileRemote) DownloadBlob(ctx context.Context, sha string) ([]byte, error) {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return nil, fileSyncV2Error(err)
	}
	data, err := space.GetBlob(ctx, sha)
	if err != nil {
		return nil, fileSyncV2Error(err)
	}
	return data, nil
}

func (r *v2FileRemote) DeleteObject(ctx context.Context, entryID, relPath string) (fileQuota, error) {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return fileQuota{}, fileSyncV2Error(err)
	}
	op := space.NewOp(cloudsync.OpRemoveFile, entryID)
	op.RelPath = relPath
	if err := space.AppendOps(ctx, []cloudsync.Op{op}); err != nil {
		return fileQuota{}, fileSyncV2Error(err)
	}
	return fileSyncQuotaFromStatus(r.mgr.Status()), nil
}

// PruneBlobs 回收远端不再被引用的历史 blob：v2 空间按内容寻址存文件，改内容/删条目都只追加 op，
// 旧对象没人删——持续编辑大文件会把空间撑到实际内容的几十倍（见 Space.PruneBlobs）。
func (r *v2FileRemote) PruneBlobs(ctx context.Context, minAge time.Duration) (cloudsync.SpaceUsage, error) {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return cloudsync.SpaceUsage{}, fileSyncV2Error(err)
	}
	ops, err := space.LoadOps(ctx)
	if err != nil {
		return cloudsync.SpaceUsage{}, fileSyncV2Error(err)
	}
	usage, err := space.PruneBlobs(ctx, syncv2.LiveBlobs(ops), minAge)
	if err != nil {
		return usage, fileSyncV2Error(err)
	}
	return usage, nil
}

// LogStats 最近一次对账列举到的各设备日志段规模（压实决策用）。
func (r *v2FileRemote) LogStats(ctx context.Context) map[string]cloudsync.DeviceLogStat {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return nil
	}
	return space.LogStats()
}

// CompactLogs 压实日志段：本设备目录总是可压实，别的设备目录只在段数多且最新段过期时动。
func (r *v2FileRemote) CompactLogs(ctx context.Context, minSegments int, staleAge time.Duration) (cloudsync.CompactResult, error) {
	space, err := r.mgr.Space(ctx)
	if err != nil {
		return cloudsync.CompactResult{}, fileSyncV2Error(err)
	}
	res, err := space.CompactLogs(ctx, minSegments, staleAge)
	if err != nil {
		return res, fileSyncV2Error(err)
	}
	return res, nil
}

func fileSyncQuotaFromStatus(st syncv2.Status) fileQuota {
	return fileQuota{Used: st.QuotaUsed, Limit: st.QuotaTotal, Tier: st.Provider}
}

func fileSyncV2Error(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, cloudsync.ErrUnauthorized) {
		return &accountError{Code: accErrUnauthorized, Message: err.Error()}
	}
	if errors.Is(err, cloudsync.ErrNotFound) {
		return &accountError{Code: accErrNotFound, Message: err.Error()}
	}
	return err
}

func currentFileSyncRemote() (fileSyncRemote, error) {
	syncV2Mu.Lock()
	mgr := syncV2Mgr
	active := syncV2ActiveFlag.Load()
	syncV2Mu.Unlock()
	if active && mgr != nil && mgr.Status().LoggedIn {
		return &v2FileRemote{mgr: mgr}, nil
	}
	token := accountToken()
	if token == "" {
		return nil, &accountError{Code: accErrUnauthorized, Message: "未登录"}
	}
	return &legacyFileRemote{client: newAccountClient(""), token: token}, nil
}

func fileSyncActive() bool {
	if syncV2ActiveFlag.Load() {
		return true
	}
	if fileSyncV2LoggedOut.Load() {
		return false
	}
	return accountLoggedIn()
}

func fileSyncDeviceID() string {
	if syncV2ActiveFlag.Load() {
		if v, ok := syncV2DeviceIDValue.Load().(string); ok && v != "" {
			return v
		}
	}
	return accountDeviceID()
}

func fileSyncInvalidateAuth() {
	if syncV2ActiveFlag.Load() {
		return
	}
	accountInvalidateSession()
}
