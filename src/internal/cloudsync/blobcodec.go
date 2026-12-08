package cloudsync

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
)

// blob 内容的可选压缩编码。
//
// 背景：文件按内容寻址整份上传，1.8 MB 的 markdown 每改一次就是一份新对象；对象存储没有 delta
// 引擎，客户端能做的最低成本优化就是「上传前压缩」——文本类通常 2–4:1，二进制类基本无效。
//
// 编码规则（同一条路径上自描述，兼容老数据）：
//   - 无 magic 前缀 = 明文（v1.5.2 及以前上传的对象都是这种）；
//   - blobGzipMagic + gzip 流 = 压缩内容；
//   - 压缩后没有明显变小就不加前缀、原样存（二进制文件因此与旧版完全一致）。
//
// 摘要始终按**明文**计算：GetBlob 解压后再校验，保证寻址语义不变。
const (
	blobGzipMagic = "DSHZ1"
	// blobMinCompressSize 太小的对象压缩收益抵不上解压开销。
	blobMinCompressSize = 512
	// blobMaxCompressSize 超过这个大小不再压缩：大文件多是媒体（压不动），文本也要吃几百 MB 内存与
	// 秒级 CPU，而同步链路的主要成本在请求数/带宽，不在这一层。
	blobMaxCompressSize = 64 << 20
	// blobMaxDecodedSize 解压上限（防御压缩炸弹）。
	blobMaxDecodedSize = 300 << 20
	// blobMaxStoredSize 单个对象读取上限：与 provider 的上传上限（250 MB）对齐，留出编码余量。
	blobMaxStoredSize = 300 << 20
)

// blobMediaMagics 已压缩/媒体格式的文件头：这些内容 gzip 基本无效，直接明文落盘（也顺带保住
// 「旧客户端可读」的性质）。
var blobMediaMagics = [][]byte{
	{0x89, 'P', 'N', 'G'},      // PNG
	{0xFF, 0xD8, 0xFF},         // JPEG
	{'G', 'I', 'F', '8'},       // GIF
	{'P', 'K', 0x03, 0x04},     // ZIP / docx / xlsx / jar
	{0x1F, 0x8B},               // gzip
	{'7', 'z', 0xBC, 0xAF},     // 7z
	{'R', 'a', 'r', '!'},       // RAR
	{'%', 'P', 'D', 'F'},       // PDF
	{'w', 'O', 'F', 'F'},       // WOFF
	{'w', 'O', 'F', '2'},       // WOFF2
	{'I', 'D', '3'},            // MP3（带 ID3 头）
	{0xFF, 0xFB}, {0xFF, 0xF3}, // MP3 帧头
	{'O', 'g', 'g', 'S'},               // OGG
	{'f', 'L', 'a', 'C'},               // FLAC
	{'R', 'I', 'F', 'F'},               // WAV / AVI / WEBP
	{'M', 'Z'},                         // Windows PE
	{0x7F, 'E', 'L', 'F'},              // ELF
	{'S', 'Q', 'L', 'i', 't', 'e'},     // SQLite
	{0x00, 0x00, 0x00, 0x18, 'f', 't'}, // MP4（box 前缀，兼容少数变体）
	{0x00, 0x00, 0x00, 0x20, 'f', 't'},
}

// blobLooksCompressed 内容是否已经是压缩/媒体格式（按文件头判断，够用且不引入依赖）。
func blobLooksCompressed(data []byte) bool {
	if len(data) < 8 {
		return false
	}
	for _, magic := range blobMediaMagics {
		if bytes.HasPrefix(data, magic) {
			return true
		}
	}
	// MP4/MOV: 4 字节长度 + "ftyp"
	if bytes.Equal(data[4:8], []byte("ftyp")) {
		return true
	}
	return false
}

// encodeBlob 返回落盘形态：能明显变小时加 magic 前缀并压缩，否则原样返回。
func encodeBlob(data []byte) []byte {
	if len(data) < blobMinCompressSize || len(data) > blobMaxCompressSize || blobLooksCompressed(data) {
		return data
	}
	var buf bytes.Buffer
	buf.Grow(len(blobGzipMagic) + len(data)/3)
	buf.WriteString(blobGzipMagic)
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(data); err != nil {
		return data
	}
	if err := zw.Close(); err != nil {
		return data
	}
	if buf.Len() >= len(data)*98/100 {
		return data // 压不动：保持明文，旧客户端仍可读
	}
	return buf.Bytes()
}

// decodeBlob 把落盘形态还原成明文；无 magic 的一律按明文处理（老对象）。
//
// magic 命中但解压失败时按明文返回：明文文件恰好以 magic 开头（例如用户同步了一份本仓库源码）
// 不会被误当压缩数据；万一真是损坏的压缩对象，调用方随后会按明文摘要校验失败并报错，不会写坏文件。
func decodeBlob(stored []byte) ([]byte, error) {
	if !bytes.HasPrefix(stored, []byte(blobGzipMagic)) {
		return stored, nil
	}
	zr, err := gzip.NewReader(bytes.NewReader(stored[len(blobGzipMagic):]))
	if err != nil {
		return stored, nil
	}
	defer zr.Close()
	data, err := io.ReadAll(io.LimitReader(zr, blobMaxDecodedSize+1))
	if err != nil {
		return stored, nil
	}
	if int64(len(data)) > blobMaxDecodedSize {
		return nil, fmt.Errorf("%w: decoded blob exceeds %d bytes", ErrInvalidInput, blobMaxDecodedSize)
	}
	return data, nil
}
