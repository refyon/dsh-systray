package cloudsync

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"
)

// TestBlobCodecRoundTrip 压缩编码必须能原样还原，且压不动的数据保持明文（老客户端仍可读）。
func TestBlobCodecRoundTrip(t *testing.T) {
	text := []byte(strings.Repeat("会话摘要：同步空间的旧版本回收与压缩编码。\n", 200))
	encoded := encodeBlob(text)
	if !bytes.HasPrefix(encoded, []byte(blobGzipMagic)) {
		t.Fatalf("可压缩文本应加 magic 前缀")
	}
	if len(encoded) >= len(text)/2 {
		t.Fatalf("压缩后应明显变小：%d → %d", len(text), len(encoded))
	}
	got, err := decodeBlob(encoded)
	if err != nil {
		t.Fatalf("decodeBlob: %v", err)
	}
	if !bytes.Equal(got, text) {
		t.Fatalf("解压内容与原文不一致")
	}

	// 随机字节（不可压缩）：原样落盘，不加前缀——旧客户端照常能读。
	noise := make([]byte, 4096)
	if _, err := rand.Read(noise); err != nil {
		t.Fatalf("rand: %v", err)
	}
	if enc := encodeBlob(noise); bytes.HasPrefix(enc, []byte(blobGzipMagic)) {
		t.Fatalf("压不动的数据不应加前缀（压缩后 %d / 原始 %d）", len(enc), len(noise))
	}
	plain := []byte("short")
	if enc := encodeBlob(plain); !bytes.Equal(enc, plain) {
		t.Fatalf("小于阈值的数据应原样返回")
	}
	// 没有 magic 的老对象按明文读出。
	if got, err := decodeBlob(plain); err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("老对象应按明文读取：%v", err)
	}
	// 明文内容恰好以 magic 开头（且不可压缩）：不能被误解压吞掉。
	collide := append([]byte(blobGzipMagic), noise...)
	if got, err := decodeBlob(collide); err != nil || !bytes.Equal(got, collide) {
		t.Fatalf("magic 命中的明文应原样返回：%v", err)
	}
}

// TestSpaceBlobCompressedStoredAndVerified 空间层：压缩后对象变小、摘要仍按明文算、GetBlob 还原。
func TestSpaceBlobCompressedStoredAndVerified(t *testing.T) {
	_, store := newTestProvider(t)
	sp := newTestSpace(t, store, "dev-a", 1000)
	ctx := context.Background()

	data := []byte(strings.Repeat("重复的会话摘要内容，用于验证压缩落盘。\n", 500))
	hash, err := sp.PutBlob(ctx, data)
	if err != nil {
		t.Fatalf("PutBlob: %v", err)
	}
	sum := sha256.Sum256(data)
	if hash != hex.EncodeToString(sum[:]) {
		t.Fatalf("摘要必须按明文计算：%s", hash)
	}
	objects, err := store.List(ctx, SpaceRoot+"/blobs/")
	if err != nil || len(objects) != 1 {
		t.Fatalf("List: %v %d", err, len(objects))
	}
	if objects[0].Size >= int64(len(data)) {
		t.Fatalf("落盘对象应比明文小：%d >= %d", objects[0].Size, len(data))
	}

	// 同样内容再次上传：命中同一对象（不重复写）。
	if h2, err := sp.PutBlob(ctx, data); err != nil || h2 != hash {
		t.Fatalf("重复内容应复用对象：%v %s", err, h2)
	}
	got, err := sp.GetBlob(ctx, hash)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("GetBlob 应还原明文：%v", err)
	}

	// 老格式（明文落盘）仍可读：模拟 v1.5.2 写入的对象。
	legacy := []byte("legacy plain blob")
	legacySum := sha256.Sum256(legacy)
	legacyHash := hex.EncodeToString(legacySum[:])
	if err := store.Put(ctx, SpaceRoot+"/blobs/"+legacyHash, bytes.NewReader(legacy), int64(len(legacy)), time.Now()); err != nil {
		t.Fatalf("写老对象失败: %v", err)
	}
	if got, err := sp.GetBlob(ctx, legacyHash); err != nil || !bytes.Equal(got, legacy) {
		t.Fatalf("老对象应能读回：%v", err)
	}
}

// TestBlobCodecSkipsMediaHeaders 已是压缩/媒体格式的内容不再 gzip：压不动，还白吃 CPU 与内存。
func TestBlobCodecSkipsMediaHeaders(t *testing.T) {
	// PNG 头 + 高重复内容（若仍走压缩会明显变小，借此确认是按文件头跳过的）
	data := append([]byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}, bytes.Repeat([]byte("pngpayload"), 500)...)
	if enc := encodeBlob(data); bytes.HasPrefix(enc, []byte(blobGzipMagic)) {
		t.Fatalf("PNG 内容不应压缩（%d → %d）", len(data), len(enc))
	}
	// 同样的内容换成文本头则应该压缩
	text := append([]byte("plain text payload "), bytes.Repeat([]byte("pngpayload"), 500)...)
	if enc := encodeBlob(text); !bytes.HasPrefix(enc, []byte(blobGzipMagic)) {
		t.Fatalf("文本内容应压缩")
	}
}
