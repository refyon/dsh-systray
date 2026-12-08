package cloudsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestProvider(t *testing.T) (*FakeProvider, ObjectStore) {
	t.Helper()
	p := NewFakeProvider()
	store, err := p.Store(context.Background(), TokenSet{AccessToken: "test-access"})
	if err != nil {
		t.Fatalf("Store: %v", err)
	}
	return p, store
}

func newTestSpace(t *testing.T, store ObjectStore, device string, ms int64) *Space {
	t.Helper()
	sp, err := NewSpace(store, device, fixedClock(device, ms))
	if err != nil {
		t.Fatalf("NewSpace: %v", err)
	}
	if err := sp.Ensure(context.Background()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	return sp
}

func mustAppend(t *testing.T, sp *Space, ops ...Op) {
	t.Helper()
	if err := sp.AppendOps(context.Background(), ops); err != nil {
		t.Fatalf("AppendOps: %v", err)
	}
}

func TestSpaceBlobDedupAndVerify(t *testing.T) {
	_, store := newTestProvider(t)
	sp := newTestSpace(t, store, "dev-a", 1000)
	ctx := context.Background()

	h1, err := sp.PutBlob(ctx, []byte("hello"))
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	h2, err := sp.PutBlob(ctx, []byte("hello"))
	if err != nil {
		t.Fatalf("PutBlob second: %v", err)
	}
	if h1 != h2 {
		t.Fatalf("hash changed: %s != %s", h1, h2)
	}
	objects, err := store.List(ctx, SpaceRoot+"/blobs/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(objects) != 1 {
		t.Fatalf("blob count = %d, want 1", len(objects))
	}
	data, err := sp.GetBlob(ctx, h1)
	if err != nil || !bytes.Equal(data, []byte("hello")) {
		t.Fatalf("GetBlob = %q, %v", data, err)
	}
	if _, err := sp.GetBlob(ctx, strings.Repeat("0", 64)); !isNotFound(err) {
		t.Fatalf("missing blob error = %v, want not found", err)
	}
}

func TestSpaceOpLogConverges(t *testing.T) {
	_, store := newTestProvider(t)
	a := newTestSpace(t, store, "dev-a", 1000)
	b := newTestSpace(t, store, "dev-b", 1000)
	ctx := context.Background()

	opA := a.NewOp(OpAddEntry, "entry-a")
	opA.Name = "a.txt"
	opA.Kind = EntryKindFile
	mustAppend(t, a, opA)

	opB := b.NewOp(OpAddEntry, "entry-b")
	opB.Name = "b.txt"
	opB.Kind = EntryKindFile
	mustAppend(t, b, opB)

	fromA, err := a.LoadOps(ctx)
	if err != nil {
		t.Fatalf("LoadOps A: %v", err)
	}
	fromB, err := b.LoadOps(ctx)
	if err != nil {
		t.Fatalf("LoadOps B: %v", err)
	}
	if len(fromA) != 2 || len(fromB) != 2 {
		t.Fatalf("op counts = %d/%d, want 2/2", len(fromA), len(fromB))
	}
	if fromA[0].OpID != fromB[0].OpID || fromA[1].OpID != fromB[1].OpID {
		t.Fatalf("op order differs: %+v vs %+v", fromA, fromB)
	}

	blob, err := a.PutBlob(ctx, []byte("payload"))
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	put := a.NewOp(OpPutFile, "entry-a")
	put.RelPath = "a.txt"
	put.Blob = blob
	put.Size = int64(len("payload"))
	put.MTime = 123
	mustAppend(t, a, put)

	merged, err := b.LoadOps(ctx)
	if err != nil {
		t.Fatalf("LoadOps B after put: %v", err)
	}
	if len(merged) != 3 {
		t.Fatalf("merged ops = %d, want 3", len(merged))
	}
	got, err := b.GetBlob(ctx, blob)
	if err != nil || string(got) != "payload" {
		t.Fatalf("blob = %q, %v", got, err)
	}
}

func TestSpaceEmptyLogsAndSettings(t *testing.T) {
	_, store := newTestProvider(t)
	sp := newTestSpace(t, store, "dev-a", 1000)
	ops, err := sp.LoadOps(context.Background())
	if err != nil || len(ops) != 0 {
		t.Fatalf("LoadOps empty = %+v, %v", ops, err)
	}
	ss, err := NewSettingsStore(sp)
	if err != nil {
		t.Fatalf("NewSettingsStore: %v", err)
	}
	merged, err := ss.ReadMerged(context.Background())
	if err != nil || len(merged) != 0 {
		t.Fatalf("ReadMerged empty = %+v, %v", merged, err)
	}
}

func TestSpaceRejectsForeignDevice(t *testing.T) {
	_, store := newTestProvider(t)
	a := newTestSpace(t, store, "dev-a", 1000)
	op := Op{OpID: "x", HLC: HLC{Wall: 1, Device: "dev-b"}, Type: OpRemoveEntry, EntryID: "e"}
	if err := a.AppendOps(context.Background(), []Op{op}); err == nil {
		t.Fatal("expected foreign-device error")
	}
}

func TestCopySpaceToNewBackend(t *testing.T) {
	_, srcStore := newTestProvider(t)
	_, dstStore := newTestProvider(t)
	ctx := context.Background()

	a := newTestSpace(t, srcStore, "dev-a", 1000)
	op := a.NewOp(OpAddEntry, "entry-a")
	op.Name = "a.txt"
	op.Kind = EntryKindFile
	mustAppend(t, a, op)
	blob, err := a.PutBlob(ctx, []byte("payload"))
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	put := a.NewOp(OpPutFile, "entry-a")
	put.RelPath = "a.txt"
	put.Blob = blob
	put.Size = int64(len("payload"))
	mustAppend(t, a, put)

	if _, err := CopyObjects(ctx, srcStore, dstStore, SpaceRoot); err != nil {
		t.Fatalf("CopyObjects: %v", err)
	}
	c := newTestSpace(t, dstStore, "dev-c", 2000)
	ops, err := c.LoadOps(ctx)
	if err != nil {
		t.Fatalf("LoadOps copied: %v", err)
	}
	if len(ops) != 2 {
		t.Fatalf("copied ops = %d, want 2", len(ops))
	}
	got, err := c.GetBlob(ctx, blob)
	if err != nil || string(got) != "payload" {
		t.Fatalf("copied blob = %q, %v", got, err)
	}

	next := c.NewOp(OpRemoveFile, "entry-a")
	next.RelPath = "a.txt"
	mustAppend(t, c, next)
	all, err := c.LoadOps(ctx)
	if err != nil {
		t.Fatalf("LoadOps destination: %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("destination ops = %d, want 3", len(all))
	}
	old, err := a.LoadOps(ctx)
	if err != nil {
		t.Fatalf("LoadOps old backend: %v", err)
	}
	if len(old) != 2 {
		t.Fatalf("old backend ops = %d, want 2 (no automatic cross-backend replication)", len(old))
	}
}

func TestSortOpsDedupesAndOrders(t *testing.T) {
	ops := []Op{
		{OpID: "b", HLC: HLC{Wall: 2, Device: "a"}, Type: OpRemoveEntry, EntryID: "e"},
		{OpID: "a", HLC: HLC{Wall: 1, Device: "a"}, Type: OpRemoveEntry, EntryID: "e"},
		{OpID: "a", HLC: HLC{Wall: 1, Device: "a"}, Type: OpRemoveEntry, EntryID: "e"},
	}
	got := SortOps(ops)
	if len(got) != 2 || got[0].OpID != "a" || got[1].OpID != "b" {
		t.Fatalf("SortOps = %+v", got)
	}
}

func TestTokenSetStringRedacts(t *testing.T) {
	token := TokenSet{AccessToken: "secret-access-token", RefreshToken: "secret-refresh-token"}
	if got := token.String(); strings.Contains(got, "secret") || strings.Contains(got, "token") {
		t.Fatalf("TokenSet.String leaked: %q", got)
	}
	if _, err := json.Marshal(token); err == nil {
		t.Fatal("TokenSet must refuse JSON serialization")
	}
}

// TestSpacePruneBlobs 回收不被快照引用的旧 blob：存活集保留、孤儿删除、保护期内跳过。
func TestSpacePruneBlobs(t *testing.T) {
	_, store := newTestProvider(t)
	sp := newTestSpace(t, store, "dev-a", 1000)
	ctx := context.Background()

	keep1, err := sp.PutBlob(ctx, []byte("live-1"))
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	keep2, err := sp.PutBlob(ctx, []byte("live-2"))
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	drop1, err := sp.PutBlob(ctx, []byte("old-1"))
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	if _, err := sp.PutBlob(ctx, []byte("old-2")); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}

	live := map[string]bool{keep1: true, keep2: true}
	usage, err := sp.PruneBlobs(ctx, live, 0)
	if err != nil {
		t.Fatalf("PruneBlobs: %v", err)
	}
	if usage.Removed != 2 || usage.Objects != 2 || usage.Skipped != 0 {
		t.Fatalf("usage = %+v，期望删除 2、留存 2", usage)
	}
	if usage.FreedBytes != int64(len("old-1")+len("old-2")) {
		t.Fatalf("FreedBytes = %d", usage.FreedBytes)
	}
	if usage.LiveBytes != int64(len("live-1")+len("live-2")) {
		t.Fatalf("LiveBytes = %d", usage.LiveBytes)
	}
	if _, err := sp.GetBlob(ctx, keep1); err != nil {
		t.Fatalf("存活 blob 必须保留: %v", err)
	}
	if _, err := sp.GetBlob(ctx, drop1); !errors.Is(err, ErrNotFound) {
		t.Fatalf("孤儿 blob 应已删除，err = %v", err)
	}

	// 保护期：刚写入（还没被 op 引用）的对象不回收——上传是「先 PutBlob 再 AppendOps」。
	if _, err := sp.PutBlob(ctx, []byte("fresh")); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	usage, err = sp.PruneBlobs(ctx, live, time.Hour)
	if err != nil {
		t.Fatalf("PruneBlobs: %v", err)
	}
	if usage.Removed != 0 || usage.Skipped != 1 {
		t.Fatalf("保护期内不应删除：%+v", usage)
	}
}

// countingStore 统计对象 GET 次数：验证冷启动命中本地缓存后不再逐个联网取日志段。
type countingStore struct {
	ObjectStore
	gets int
}

func (c *countingStore) Get(ctx context.Context, path string) (io.ReadCloser, error) {
	c.gets++
	return c.ObjectStore.Get(ctx, path)
}

// TestSpaceLoadOpsUsesDiskCache 日志段缓存要落盘：新建 Space（模拟重启托盘/刷新令牌）后直接复用，
// 只做一次目录列举。没有这份缓存时，几百个段要逐个 GET，国内网络下首轮同步要几分钟
// （2026-12-08 现场：665 段 → 启动到同步完成 7 分钟）。
func TestSpaceLoadOpsUsesDiskCache(t *testing.T) {
	_, store := newTestProvider(t)
	sp := newTestSpace(t, store, "dev-a", 1000)
	ctx := context.Background()
	add := sp.NewOp(OpAddEntry, "e1")
	add.Name, add.Kind = "docs", EntryKindDir
	mustAppend(t, sp, add)

	cachePath := filepath.Join(t.TempDir(), "opcache.json")
	sp.SetCachePath(cachePath)
	ops, err := sp.LoadOps(ctx)
	if err != nil || len(ops) != 1 {
		t.Fatalf("LoadOps: %v %d", err, len(ops))
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("应写出本地缓存：%v", err)
	}

	// 模拟重启：同一后端、同一缓存文件的新 Space。
	cs := &countingStore{ObjectStore: store}
	sp2 := newTestSpace(t, cs, "dev-a", 2000)
	sp2.SetCachePath(cachePath)
	ops2, err := sp2.LoadOps(ctx)
	if err != nil || len(ops2) != 1 {
		t.Fatalf("第二次 LoadOps: %v %d", err, len(ops2))
	}
	if cs.gets != 0 {
		t.Fatalf("命中本地缓存后不应联网取段，实际 GET %d 次", cs.gets)
	}

	// 新增段后缓存要刷新：再一次 LoadOps 只取新增的那一段。
	put := sp2.NewOp(OpPutFile, "e1")
	put.RelPath, put.Blob, put.Size = "a.txt", strings.Repeat("a", 64), 5
	mustAppend(t, sp2, put)
	cs.gets = 0
	if _, err := sp2.LoadOps(ctx); err != nil {
		t.Fatalf("第三次 LoadOps: %v", err)
	}
	if cs.gets != 1 {
		t.Fatalf("只应拉取新增段，实际 GET %d 次", cs.gets)
	}
}

// statCountingStore 记录 Stat 调用的路径（验证 PutBlobFresh 不再做去重探测）。
type statCountingStore struct {
	ObjectStore
	paths []string
}

func (s *statCountingStore) Stat(ctx context.Context, path string) (ObjectInfo, error) {
	s.paths = append(s.paths, path)
	return s.ObjectStore.Stat(ctx, path)
}

func countBlobStats(paths []string) int {
	n := 0
	for _, p := range paths {
		if strings.Contains(p, "/blobs/") {
			n++
		}
	}
	return n
}

// TestSpacePutBlobFreshSkipsStat 内容确定是新的时不该再花一个 RTT 去 Stat：
// 国内到 graph.microsoft.com 约 2s/请求，这是每文件 1/3 的请求开销。
func TestSpacePutBlobFreshSkipsStat(t *testing.T) {
	_, store := newTestProvider(t)
	cs := &statCountingStore{ObjectStore: store}
	sp, err := NewSpace(cs, "dev-a", fixedClock("dev-a", 1000))
	if err != nil {
		t.Fatalf("NewSpace: %v", err)
	}
	ctx := context.Background()
	if err := sp.Ensure(ctx); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	cs.paths = nil
	data := []byte(strings.Repeat("fresh payload ", 100))
	if _, err := sp.PutBlob(ctx, data); err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	if got := countBlobStats(cs.paths); got != 1 {
		t.Fatalf("PutBlob 应探测一次对象是否存在，实际 %d 次", got)
	}

	cs.paths = nil
	fresh := append(append([]byte(nil), data...), 'x')
	hash, err := sp.PutBlobFresh(ctx, fresh)
	if err != nil {
		t.Fatalf("PutBlobFresh: %v", err)
	}
	if got := countBlobStats(cs.paths); got != 0 {
		t.Fatalf("PutBlobFresh 不应做 Stat，实际 %d 次", got)
	}
	got, err := sp.GetBlob(ctx, hash)
	if err != nil || !bytes.Equal(got, fresh) {
		t.Fatalf("按摘要应能读回：%v", err)
	}
}

// TestSpaceCompactLogsMergesSegments 本设备日志段攒多了要合并成一个：每文件改动一个段，
// 几百个文件就是几百个对象，每轮列举与冷启动都会被拖慢。
func TestSpaceCompactLogsMergesSegments(t *testing.T) {
	_, store := newTestProvider(t)
	sp := newTestSpace(t, store, "dev-a", 1000)
	ctx := context.Background()
	for i := 0; i < 4; i++ {
		add := sp.NewOp(OpAddEntry, fmt.Sprintf("e%d", i))
		add.Name, add.Kind = fmt.Sprintf("n%d", i), EntryKindDir
		mustAppend(t, sp, add)
	}
	if ops, err := sp.LoadOps(ctx); err != nil || len(ops) != 4 {
		t.Fatalf("LoadOps: %v %d", err, len(ops))
	}

	res, err := sp.CompactLogs(ctx, 3, 7*24*time.Hour)
	if err != nil {
		t.Fatalf("CompactLogs: %v", err)
	}
	if res.Devices != 1 || res.Before != 4 || res.After != 1 || res.Ops != 4 {
		t.Fatalf("压实结果 = %+v", res)
	}
	ops, err := sp.LoadOps(ctx)
	if err != nil || len(ops) != 4 {
		t.Fatalf("压实后 op 不能丢：%v %d", err, len(ops))
	}
	objects, err := store.List(ctx, SpaceRoot+"/logs/dev-a/")
	if err != nil || len(objects) != 1 {
		t.Fatalf("压实后应只剩 1 段：%v %d", err, len(objects))
	}
	// 段数已低于阈值：再压实什么都不做
	if res2, err := sp.CompactLogs(ctx, 3, 7*24*time.Hour); err != nil || res2.Devices != 0 {
		t.Fatalf("重复压实应无动作：%+v %v", res2, err)
	}
}

// TestSpaceCompactLogsSkipsFreshForeignDevice 别的设备的目录只在「段数多且最新段已过期」时才压实；
// 活跃设备正在写的段不能被合并（会与它的写入冲突）。
func TestSpaceCompactLogsSkipsFreshForeignDevice(t *testing.T) {
	_, store := newTestProvider(t)
	sp := newTestSpace(t, store, "dev-a", 1000)
	ctx := context.Background()
	writeForeign := func(modTime time.Time) {
		for i := 0; i < 3; i++ {
			op := Op{OpID: fmt.Sprintf("b-%d", i), HLC: HLC{Wall: int64(1000 + i), Device: "dev-b"},
				Type: OpAddEntry, EntryID: fmt.Sprintf("be%d", i), Name: "n", Kind: EntryKindDir}
			data, _ := json.Marshal([]Op{op})
			path := fmt.Sprintf("%s/logs/dev-b/%d-x.json", SpaceRoot, 1000+i)
			if err := store.Put(ctx, path, bytes.NewReader(data), int64(len(data)), modTime); err != nil {
				t.Fatalf("写外部段失败: %v", err)
			}
		}
	}
	writeForeign(time.Now())
	if _, err := sp.LoadOps(ctx); err != nil {
		t.Fatalf("LoadOps: %v", err)
	}
	if res, err := sp.CompactLogs(ctx, 2, 7*24*time.Hour); err != nil || res.Devices != 0 {
		t.Fatalf("活跃的外部设备不应被压实：%+v %v", res, err)
	}

	writeForeign(time.Now().Add(-8 * 24 * time.Hour))
	if _, err := sp.LoadOps(ctx); err != nil {
		t.Fatalf("LoadOps: %v", err)
	}
	res, err := sp.CompactLogs(ctx, 2, 7*24*time.Hour)
	if err != nil || res.Devices != 1 || res.Before != 3 || res.After != 1 {
		t.Fatalf("过期设备的目录应被压实：%+v %v", res, err)
	}
	if ops, err := sp.LoadOps(ctx); err != nil || len(ops) != 3 {
		t.Fatalf("外部设备的 op 不能丢：%v %d", err, len(ops))
	}
}

// TestSpaceChunkedBlobRoundTrip 大文件分块上传/下载：块内容按块摘要寻址（同内容可复用），
// 拼装后按整文件摘要校验；块丢失/被篡改必须报错。
func TestSpaceChunkedBlobRoundTrip(t *testing.T) {
	_, store := newTestProvider(t)
	sp := newTestSpace(t, store, "dev-a", 1000)
	ctx := context.Background()

	data := make([]byte, 3*1024*1024+123) // 3 MB + 尾巴：切成 1 MB 的 4 块
	for i := range data {
		data[i] = byte('a' + i%26)
	}
	chunkSize := 1 << 20
	chunks, err := sp.PutBlobChunked(ctx, data, chunkSize)
	if err != nil {
		t.Fatalf("PutBlobChunked: %v", err)
	}
	if len(chunks) != 4 {
		t.Fatalf("应切成 4 块，实际 %d", len(chunks))
	}
	sum := sha256.Sum256(data)
	full := hex.EncodeToString(sum[:])
	got, err := sp.GetBlobChunked(ctx, full, chunks)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("拼装内容不一致：%v", err)
	}

	// 原样再传一次：块内容不变 → 复用同一批对象（对象数不增加）
	before, _ := store.List(ctx, SpaceRoot+"/blobs/")
	if _, err := sp.PutBlobChunked(ctx, data, chunkSize); err != nil {
		t.Fatalf("PutBlobChunked second: %v", err)
	}
	after, _ := store.List(ctx, SpaceRoot+"/blobs/")
	if len(after) != len(before) {
		t.Fatalf("相同内容不应新增对象：%d → %d", len(before), len(after))
	}

	// 整文件摘要不符 → 报错（块本身校验通过也不会静默接受）
	if _, err := sp.GetBlobChunked(ctx, strings.Repeat("0", 64), chunks); err == nil {
		t.Fatal("整文件摘要不符时必须报错")
	}
	// 缺块 → 报错
	if _, err := sp.GetBlobChunked(ctx, full, chunks[:2]); err == nil {
		t.Fatal("块列表被截断时必须报错")
	}
}
