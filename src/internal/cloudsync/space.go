package cloudsync

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// SpaceRoot 是所有后端上的同步根目录名。
	SpaceRoot   = ".dsh-systray"
	SpaceSchema = 1
	// opCacheVersion 本地操作日志缓存格式版本（结构变化时递增，旧缓存自动作废）。
	opCacheVersion = 1
	// opCacheMaxBytes 本地缓存文件上限（超过就不写，避免异常空间把磁盘写满）。
	opCacheMaxBytes = 16 << 20
	// opFetchConcurrency 拉取新日志段的并发数（每个段是一个小对象，主要是 RTT 开销）。
	opFetchConcurrency = 12
	// opSegmentMaxBytes 压实后单个段的目标上限：LoadOps 读单段的上限是 16 MB，留足余量。
	opSegmentMaxBytes = 4 << 20
	// FileChunkSize / FileChunkThreshold 大文件分块的块大小与启用阈值。
	// 超过阈值的文件按块上传：失败只需重传单块、可并发、跨版本相同内容的块自动复用。
	FileChunkSize      = 8 << 20
	FileChunkThreshold = 16 << 20
	// chunkTransferConcurrency 分块上传/下载的并发数。
	chunkTransferConcurrency = 4
)

// diskOpCache 本地操作日志缓存：路径 → 段内容（段文件不可变，按 etag/size/mtime 校验复用）。
type diskOpCache struct {
	Version  int                      `json:"version"`
	Segments map[string]diskOpSegment `json:"segments"`
}

type diskOpSegment struct {
	ETag  string `json:"etag,omitempty"`
	Size  int64  `json:"size,omitempty"`
	MTime int64  `json:"mtime,omitempty"` // UnixNano
	Ops   []Op   `json:"ops"`
}

type SpaceInfo struct {
	Schema    int    `json:"schema"`
	SpaceID   string `json:"spaceId"`
	CreatedAt int64  `json:"createdAt"`
}

// Space 把 op-log、blob 与设置文件映射到任意 ObjectStore。
type Space struct {
	store    ObjectStore
	deviceID string
	clock    *Clock
	mu       sync.Mutex
	opMu     sync.Mutex
	opCache  map[string]cachedOps
	// cachePath 操作日志的本地持久缓存（空 = 只缓存到进程内存）。
	cachePath  string
	cacheTried bool
	// deviceLogs 最近一次列举得到的各设备日志目录规模（压实决策用）。
	deviceLogs map[string]DeviceLogStat
}

type cachedOps struct {
	etag  string
	size  int64
	mtime time.Time
	ops   []Op
}

func NewSpace(store ObjectStore, deviceID string, clock *Clock) (*Space, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: nil store", ErrInvalidInput)
	}
	if strings.TrimSpace(deviceID) == "" {
		return nil, fmt.Errorf("%w: empty device id", ErrInvalidInput)
	}
	if clock == nil {
		clock = NewClock(deviceID, time.Now)
	}
	return &Space{store: store, deviceID: deviceID, clock: clock}, nil
}

func (s *Space) DeviceID() string   { return s.deviceID }
func (s *Space) Clock() *Clock      { return s.clock }
func (s *Space) Store() ObjectStore { return s.store }

// SetCachePath 指定操作日志的本地持久缓存文件（空 = 只缓存到进程内存）。
//
// 为什么要落盘：日志段是「一个 op 一个对象」，几百个文件就是几百个对象；每次启动托盘、或刷新令牌
// 重建 Space 时都要把它们逐个 GET 回来，国内到 graph.microsoft.com 的 RTT 下要几分钟
// （2026-12-08 现场：665 段 → 启动后首轮同步约 7 分钟）。段文件不可变，本地缓存按 etag/size/mtime
// 校验后可直接复用，冷启动只剩一次目录列举。
func (s *Space) SetCachePath(path string) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.cachePath = strings.TrimSpace(path)
}

// loadDiskCacheLocked 首次读取本地缓存（调用方须持有 opMu）。
func (s *Space) loadDiskCacheLocked() {
	if s.cacheTried || s.cachePath == "" || len(s.opCache) > 0 {
		return
	}
	s.cacheTried = true
	data, err := os.ReadFile(s.cachePath)
	if err != nil || len(data) == 0 {
		return
	}
	var disk diskOpCache
	if json.Unmarshal(data, &disk) != nil || disk.Version != opCacheVersion {
		return
	}
	if s.opCache == nil {
		s.opCache = make(map[string]cachedOps, len(disk.Segments))
	}
	for path, seg := range disk.Segments {
		s.opCache[path] = cachedOps{
			etag:  seg.ETag,
			size:  seg.Size,
			mtime: time.Unix(0, seg.MTime),
			ops:   seg.Ops,
		}
	}
}

// saveDiskCacheLocked 把当前缓存写回磁盘（调用方须持有 opMu；失败只影响下次冷启动的快慢）。
func (s *Space) saveDiskCacheLocked() {
	if s.cachePath == "" {
		return
	}
	disk := diskOpCache{Version: opCacheVersion, Segments: make(map[string]diskOpSegment, len(s.opCache))}
	for path, entry := range s.opCache {
		disk.Segments[path] = diskOpSegment{
			ETag: entry.etag, Size: entry.size, MTime: entry.mtime.UnixNano(), Ops: entry.ops,
		}
	}
	data, err := json.Marshal(disk)
	if err != nil || len(data) > opCacheMaxBytes {
		return
	}
	tmp := s.cachePath + ".tmp"
	if err := os.MkdirAll(filepath.Dir(s.cachePath), 0o700); err != nil {
		return
	}
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.cachePath)
}

func (s *Space) Root() string { return SpaceRoot }

func (s *Space) path(parts ...string) string {
	out := SpaceRoot
	for _, part := range parts {
		part = strings.Trim(part, "/")
		if part == "" {
			continue
		}
		out += "/" + part
	}
	return out
}

func (s *Space) Ensure(ctx context.Context) error {
	infoPath := s.path("space.json")
	if _, err := s.store.Stat(ctx, infoPath); err == nil {
		return nil
	} else if !isNotFound(err) {
		return err
	}
	id, err := randomHex(16)
	if err != nil {
		return err
	}
	info := SpaceInfo{Schema: SpaceSchema, SpaceID: id, CreatedAt: time.Now().UnixMilli()}
	data, err := json.Marshal(info)
	if err != nil {
		return err
	}
	return s.store.Put(ctx, infoPath, bytes.NewReader(data), int64(len(data)), time.Now())
}

func (s *Space) ReadInfo(ctx context.Context) (SpaceInfo, error) {
	var info SpaceInfo
	r, err := s.store.Get(ctx, s.path("space.json"))
	if err != nil {
		return info, err
	}
	data, err := readAllLimit(r, 1<<20)
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return SpaceInfo{}, fmt.Errorf("cloudsync: decode space info: %w", err)
	}
	if info.Schema != SpaceSchema {
		return SpaceInfo{}, fmt.Errorf("%w: unsupported space schema %d", ErrInvalidInput, info.Schema)
	}
	return info, nil
}

func (s *Space) LoadOps(ctx context.Context) ([]Op, error) {
	prefix := s.path("logs") + "/"
	objects, err := s.store.List(ctx, prefix)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var cached []cachedSegment
	var pending []ObjectInfo
	nextCache := map[string]cachedOps{}
	if stats := logDeviceStats(objects); len(stats) > 0 {
		s.opMu.Lock()
		s.deviceLogs = stats
		s.opMu.Unlock()
	}
	s.opMu.Lock()
	s.loadDiskCacheLocked() // 冷启动时把上次的段内容读回来，只有新段需要联网
	cache := make(map[string]cachedOps, len(s.opCache))
	for path, entry := range s.opCache {
		cache[path] = entry
	}
	s.opMu.Unlock()
	for _, obj := range objects {
		if !strings.HasSuffix(obj.Path, ".json") {
			continue
		}
		if entry, ok := cache[obj.Path]; ok && cachedObjectMatches(obj, entry) {
			cached = append(cached, cachedSegment{entry: entry})
			nextCache[obj.Path] = entry
			continue
		}
		pending = append(pending, obj)
	}

	// OneDrive 等后端每个日志段都要一次 GET；有界并发拉取，避免几十段串行拖慢同步。
	type fetchResult struct {
		obj  ObjectInfo
		data []byte
		err  error
	}
	results := make([]fetchResult, len(pending))
	sem := make(chan struct{}, opFetchConcurrency)
	var wg sync.WaitGroup
	for i, obj := range pending {
		wg.Add(1)
		go func(i int, obj ObjectInfo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r, err := s.store.Get(ctx, obj.Path)
			if err != nil {
				results[i] = fetchResult{obj: obj, err: err}
				return
			}
			data, err := readAllLimit(r, 16<<20)
			results[i] = fetchResult{obj: obj, data: data, err: err}
		}(i, obj)
	}
	wg.Wait()

	ops := make([]Op, 0, len(cached)*4)
	for _, segment := range cached {
		for _, op := range segment.entry.ops {
			s.clock.Observe(op.HLC)
			ops = append(ops, op)
		}
	}
	for _, result := range results {
		if result.err != nil {
			return nil, result.err
		}
		var segment []Op
		if err := json.Unmarshal(result.data, &segment); err != nil {
			return nil, fmt.Errorf("cloudsync: decode op segment %s: %w", result.obj.Path, err)
		}
		for _, op := range segment {
			if err := op.Validate(); err != nil {
				return nil, fmt.Errorf("cloudsync: invalid op in %s: %w", result.obj.Path, err)
			}
			s.clock.Observe(op.HLC)
			ops = append(ops, op)
		}
		nextCache[result.obj.Path] = cachedOps{
			etag: result.obj.ETag, size: result.obj.Size, mtime: result.obj.ModTime, ops: segment,
		}
	}
	s.opMu.Lock()
	prev := len(s.opCache)
	s.opCache = nextCache
	if len(pending) > 0 || len(nextCache) != prev {
		s.saveDiskCacheLocked() // 有新段（或段被压实删除）时刷新本地缓存
	}
	s.opMu.Unlock()
	return SortOps(ops), nil
}

type cachedSegment struct {
	entry cachedOps
}

func cachedObjectMatches(obj ObjectInfo, entry cachedOps) bool {
	if obj.ETag != "" && entry.etag != "" {
		return obj.ETag == entry.etag
	}
	return obj.Size == entry.size && obj.ModTime.Equal(entry.mtime)
}

func (s *Space) AppendOps(ctx context.Context, ops []Op) error {
	if len(ops) == 0 {
		return nil
	}
	for _, op := range ops {
		if err := op.Validate(); err != nil {
			return err
		}
		if op.HLC.Device != s.deviceID {
			return fmt.Errorf("%w: op device %q does not match space device %q", ErrInvalidInput, op.HLC.Device, s.deviceID)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ops = SortOps(ops)
	data, err := json.Marshal(ops)
	if err != nil {
		return err
	}
	name, err := randomHex(8)
	if err != nil {
		return err
	}
	segment := fmt.Sprintf("%d-%s.json", time.Now().UnixNano(), name)
	objPath := s.path("logs", safeSegment(s.deviceID), segment)
	return s.store.Put(ctx, objPath, bytes.NewReader(data), int64(len(data)), time.Now())
}

// DeviceLogStat 某个设备日志目录的规模（段数 + 最新段写入时间）。
type DeviceLogStat struct {
	Count  int
	Newest time.Time
}

// logDeviceStats 从一次列举结果统计各设备目录的段数（key = logs/ 下的目录名）。
func logDeviceStats(objects []ObjectInfo) map[string]DeviceLogStat {
	out := map[string]DeviceLogStat{}
	const marker = "/logs/"
	for _, obj := range objects {
		if !strings.HasSuffix(obj.Path, ".json") {
			continue
		}
		i := strings.Index(obj.Path, marker)
		if i < 0 {
			continue
		}
		rest := obj.Path[i+len(marker):]
		dev, _, ok := strings.Cut(rest, "/")
		if !ok || dev == "" {
			continue
		}
		st := out[dev]
		st.Count++
		if obj.ModTime.After(st.Newest) {
			st.Newest = obj.ModTime
		}
		out[dev] = st
	}
	return out
}

// LogStats 各设备日志目录的规模（最近一次 LoadOps 的列举结果；未列过时为空）。
func (s *Space) LogStats() map[string]DeviceLogStat {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	out := make(map[string]DeviceLogStat, len(s.deviceLogs))
	for k, v := range s.deviceLogs {
		out[k] = v
	}
	return out
}

// CompactResult 一次日志压实的统计。
type CompactResult struct {
	Devices int   // 参与压实的设备目录数
	Before  int   // 压实前的段数
	After   int   // 压实后的段数
	Ops     int   // 合并的操作数
	Bytes   int64 // 写回的字节数
}

// compactDeviceLog 把一个设备目录里的日志段合并成少量段。
//
// 只动传入的目录：日志按设备追加，各自的目录只有自己会写。顺序是「先写合并段、再删旧段」，
// 中途失败最多留下重复 op（LoadOps 用 opId 去重），不会丢数据。
func (s *Space) compactDeviceLog(ctx context.Context, dev string, minSegments int) (CompactResult, error) {
	var res CompactResult
	prefix := s.path("logs", dev) + "/"
	objects, err := s.store.List(ctx, prefix)
	if err != nil {
		if isNotFound(err) {
			return res, nil
		}
		return res, err
	}
	var segs []ObjectInfo
	for _, obj := range objects {
		if strings.HasSuffix(obj.Path, ".json") {
			segs = append(segs, obj)
		}
	}
	res.Before = len(segs)
	if len(segs) < minSegments {
		res.After = len(segs)
		return res, nil
	}

	var ops []Op
	for _, obj := range segs {
		segment, err := s.segmentOps(ctx, obj)
		if err != nil {
			return res, err
		}
		for _, op := range segment {
			if err := op.Validate(); err != nil {
				return res, fmt.Errorf("cloudsync: invalid op in %s: %w", obj.Path, err)
			}
		}
		ops = append(ops, segment...)
	}
	ops = SortOps(ops)
	if len(ops) == 0 {
		return res, nil
	}

	now := time.Now()
	var written []ObjectInfo
	var chunks [][]Op
	for _, chunk := range splitOpsBySize(ops, opSegmentMaxBytes) {
		data, err := json.Marshal(chunk)
		if err != nil {
			return res, err
		}
		name, err := randomHex(8)
		if err != nil {
			return res, err
		}
		objPath := fmt.Sprintf("%s%d-%s.json", prefix, now.UnixNano(), name)
		if err := s.store.Put(ctx, objPath, bytes.NewReader(data), int64(len(data)), now); err != nil {
			return res, err
		}
		written = append(written, ObjectInfo{Path: objPath, Size: int64(len(data)), ModTime: now})
		chunks = append(chunks, chunk)
		res.Bytes += int64(len(data))
	}
	// 合并段已就位，才删旧段。逐个删在 RTT 主导的链路上太慢（每段 1 个请求），有界并发删。
	var delErr error
	var delOnce sync.Once
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for _, obj := range segs {
		wg.Add(1)
		go func(obj ObjectInfo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := s.store.Delete(ctx, obj.Path); err != nil && !isNotFound(err) {
				delOnce.Do(func() { delErr = err })
			}
		}(obj)
	}
	wg.Wait()
	if delErr != nil {
		return res, delErr
	}

	res.After = len(written)
	res.Ops = len(ops)
	s.opMu.Lock()
	for _, obj := range segs {
		delete(s.opCache, obj.Path)
	}
	for i, obj := range written {
		s.opCache[obj.Path] = cachedOps{size: obj.Size, mtime: obj.ModTime, ops: chunks[i]}
	}
	s.deviceLogs[dev] = DeviceLogStat{Count: len(written), Newest: now}
	s.saveDiskCacheLocked()
	s.opMu.Unlock()
	return res, nil
}

// CompactLogs 压实日志：自己的目录总是可压实；别的设备目录只有在「段数够多」且「最新段已过期」
// 时才动（设备长期不在线，留着几百个段只会拖慢每轮列举）。
//
// staleAge 取大一点（默认 7 天）：设备离线几天再回来时，它新写的段不在我们的列举结果里、
// 不会被删，最多让别人多读一次合并段。
func (s *Space) CompactLogs(ctx context.Context, minSegments int, staleAge time.Duration) (CompactResult, error) {
	var total CompactResult
	stats := s.LogStats()
	own := safeSegment(s.deviceID)
	for dev, st := range stats {
		if st.Count < minSegments {
			continue
		}
		if dev != own && (staleAge > 0 && st.Newest.After(time.Now().Add(-staleAge))) {
			continue // 对方还活跃：不碰它的目录
		}
		res, err := s.compactDeviceLog(ctx, dev, minSegments)
		if err != nil {
			return total, err
		}
		if res.After >= res.Before {
			continue
		}
		total.Devices++
		total.Before += res.Before
		total.After += res.After
		total.Ops += res.Ops
		total.Bytes += res.Bytes
	}
	return total, nil
}

// segmentOps 读一个日志段的 op（先查内存缓存，未命中再联网）。
func (s *Space) segmentOps(ctx context.Context, obj ObjectInfo) ([]Op, error) {
	s.opMu.Lock()
	entry, ok := s.opCache[obj.Path]
	s.opMu.Unlock()
	if ok && cachedObjectMatches(obj, entry) {
		return entry.ops, nil
	}
	r, err := s.store.Get(ctx, obj.Path)
	if err != nil {
		return nil, err
	}
	data, err := readAllLimit(r, 16<<20)
	if err != nil {
		return nil, err
	}
	var segment []Op
	if err := json.Unmarshal(data, &segment); err != nil {
		return nil, fmt.Errorf("cloudsync: decode op segment %s: %w", obj.Path, err)
	}
	return segment, nil
}

func (s *Space) NewOp(typ OpType, entryID string) Op {
	h := s.clock.Now()
	return Op{OpID: s.newOpID(h), HLC: h, Type: typ, EntryID: entryID}
}

func (s *Space) newOpID(h HLC) string {
	suffix, _ := randomHex(8)
	return fmt.Sprintf("%s-%d-%d-%s", safeSegment(s.deviceID), h.Wall, h.Counter, suffix)
}

func (s *Space) PutBlob(ctx context.Context, data []byte) (string, error) {
	return s.putBlob(ctx, data, true)
}

// PutBlobFresh 与 PutBlob 相同，但跳过「先 Stat 判断对象已存在」。
//
// 用于「本地内容与已同步摘要不同」的上传：远端几乎不可能已有这份内容，Stat 通常注定 404，
// 却要花掉一个完整 RTT——在国内到 graph.microsoft.com 约 2s/请求的链路上，这是每文件 1/3 的
// 请求开销。极端情况下内容其实已存在（文件被改回旧版本），盲写也只是用同样的字节覆盖同一路径。
func (s *Space) PutBlobFresh(ctx context.Context, data []byte) (string, error) {
	return s.putBlob(ctx, data, false)
}

func (s *Space) putBlob(ctx context.Context, data []byte, checkExisting bool) (string, error) {
	sum := sha256.Sum256(data)
	hash := hex.EncodeToString(sum[:])
	objPath := s.path("blobs", hash)
	if checkExisting {
		if _, err := s.store.Stat(ctx, objPath); err == nil {
			return hash, nil
		} else if !isNotFound(err) {
			return "", err
		}
	}
	// 落盘前压缩（见 blobcodec.go）：摘要按明文算，内容不变时对象仍复用。
	encoded := encodeBlob(data)
	if err := s.store.Put(ctx, objPath, bytes.NewReader(encoded), int64(len(encoded)), time.Now()); err != nil {
		return "", err
	}
	return hash, nil
}

func (s *Space) GetBlob(ctx context.Context, hash string) ([]byte, error) {
	if !validBlobHash(hash) {
		return nil, fmt.Errorf("%w: invalid blob hash", ErrInvalidInput)
	}
	r, err := s.store.Get(ctx, s.path("blobs", hash))
	if err != nil {
		return nil, err
	}
	stored, err := readAllLimit(r, blobMaxStoredSize)
	if err != nil {
		return nil, err
	}
	data, err := decodeBlob(stored)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != hash {
		return nil, fmt.Errorf("%w: blob %s hash mismatch (got %s)", ErrInvalidInput, hash, got)
	}
	return data, nil
}

// SpaceUsage 同步空间占用统计（PruneBlobs 顺带算出，供界面区分「整盘配额」与「同步数据」）。
type SpaceUsage struct {
	Objects    int   `json:"objects"`    // 现存对象数（回收后）
	LiveBytes  int64 `json:"liveBytes"`  // 仍被引用的 blob 字节数
	Removed    int   `json:"removed"`    // 本轮删除的旧版本数量
	FreedBytes int64 `json:"freedBytes"` // 本轮删除的字节数
	Skipped    int   `json:"skipped"`    // 处于保护期、本轮未回收的对象数
}

// PruneBlobs 回收不再被引用的 blob（内容寻址对象）。
//
// blob 路径是内容哈希，改内容/删文件都只会新增对象，旧对象没人删——持续编辑大文件会把空间撑到
// 几十倍（2026-12-08 现场：1.8 MB 的 MEMORY.md 攒了 36 个版本、63 MB）。live 由调用方按快照给出。
//
// minAge 内的对象一律保留：上传是「先 PutBlob 再 AppendOps」（见 file_sync_remote.go），两者之间
// 存在「对象已写、还没有 op 指向它」的窗口，别台设备此时回收会删掉正在上传的内容。
func (s *Space) PruneBlobs(ctx context.Context, live map[string]bool, minAge time.Duration) (SpaceUsage, error) {
	var usage SpaceUsage
	prefix := s.path("blobs") + "/"
	objects, err := s.store.List(ctx, prefix)
	if err != nil {
		if isNotFound(err) {
			return usage, nil
		}
		return usage, err
	}
	now := time.Now()
	for _, obj := range objects {
		hash := strings.TrimPrefix(obj.Path, prefix)
		if hash == "" || strings.Contains(hash, "/") {
			continue // 只处理 blobs/<hash> 这一层
		}
		if live[hash] {
			usage.Objects++
			usage.LiveBytes += obj.Size
			continue
		}
		if !obj.ModTime.IsZero() && now.Sub(obj.ModTime) < minAge {
			usage.Objects++
			usage.Skipped++
			continue
		}
		if err := s.store.Delete(ctx, obj.Path); err != nil && !isNotFound(err) {
			return usage, err
		}
		usage.Removed++
		usage.FreedBytes += obj.Size
	}
	return usage, nil
}

// CopyObjects 把 src 前缀下的对象复制到 dst，用于换后端时迁移 SyncSpace。
func CopyObjects(ctx context.Context, src, dst ObjectStore, prefix string) (int, error) {
	objects, err := src.List(ctx, prefix)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, obj := range objects {
		r, err := src.Get(ctx, obj.Path)
		if err != nil {
			return count, err
		}
		data, err := readAllLimit(r, 64<<20)
		if err != nil {
			return count, err
		}
		if err := dst.Put(ctx, obj.Path, bytes.NewReader(data), int64(len(data)), obj.ModTime); err != nil {
			return count, err
		}
		count++
	}
	return count, nil
}

func isNotFound(err error) bool {
	return errors.Is(err, ErrNotFound)
}

func readAllLimit(r io.ReadCloser, limit int64) ([]byte, error) {
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: object exceeds %d bytes", ErrInvalidInput, limit)
	}
	return data, nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func safeSegment(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "device"
	}
	return strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return '_'
		}
		return r
	}, s)
}

// splitOpsBySize 把 op 按序列化后的大小切成若干块（单段过大时 LoadOps 会读不出来）。
func splitOpsBySize(ops []Op, maxBytes int) [][]Op {
	if len(ops) == 0 {
		return nil
	}
	if maxBytes <= 0 {
		return [][]Op{ops}
	}
	var out [][]Op
	var cur []Op
	size := 2 // "[]"
	for _, op := range ops {
		// 每条 op 的 JSON 大致长度：用一次 marshal 估重（量小，几百字节）
		data, err := json.Marshal(op)
		if err != nil {
			continue
		}
		need := len(data) + 1
		if len(cur) > 0 && size+need > maxBytes {
			out = append(out, cur)
			cur = nil
			size = 2
		}
		cur = append(cur, op)
		size += need
	}
	if len(cur) > 0 {
		out = append(out, cur)
	}
	return out
}

// PutBlobChunked 把大文件切成固定大小的块并发上传，返回块摘要（按顺序）。
//
// 为什么分块：整文件上传在弱网下失败一次就要重传全部，且单请求要等一整段传输；分块后每块
// 独立可重试、可并发，相同内容的块（未改动的部分/多台设备的同一文件）只存一份。
func (s *Space) PutBlobChunked(ctx context.Context, data []byte, chunkSize int) ([]string, error) {
	if chunkSize <= 0 {
		chunkSize = FileChunkSize
	}
	total := (len(data) + chunkSize - 1) / chunkSize
	if total <= 1 {
		hash, err := s.PutBlobFresh(ctx, data)
		if err != nil {
			return nil, err
		}
		return []string{hash}, nil
	}
	chunks := make([]string, total)
	var mu sync.Mutex
	var firstErr error
	sem := make(chan struct{}, chunkTransferConcurrency)
	var wg sync.WaitGroup
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			start := i * chunkSize
			end := start + chunkSize
			if end > len(data) {
				end = len(data)
			}
			hash, err := s.PutBlobFresh(ctx, data[start:end])
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			chunks[i] = hash
		}(i)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	return chunks, nil
}

// GetBlobChunked 按块摘要并发取回并拼接，最后按整文件摘要校验。
func (s *Space) GetBlobChunked(ctx context.Context, sha string, chunks []string) ([]byte, error) {
	if len(chunks) == 0 {
		return nil, fmt.Errorf("%w: empty chunk list", ErrInvalidInput)
	}
	parts := make([][]byte, len(chunks))
	var mu sync.Mutex
	var firstErr error
	sem := make(chan struct{}, chunkTransferConcurrency)
	var wg sync.WaitGroup
	for i, chunk := range chunks {
		wg.Add(1)
		go func(i int, chunk string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			data, err := s.GetBlob(ctx, chunk) // 每块按自己的摘要校验
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			parts[i] = data
		}(i, chunk)
	}
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	out := bytes.Join(parts, nil)
	sum := sha256.Sum256(out)
	if got := hex.EncodeToString(sum[:]); got != sha {
		return nil, fmt.Errorf("%w: assembled file hash mismatch (got %s)", ErrInvalidInput, got)
	}
	return out, nil
}
