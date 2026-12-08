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
// 引擎，客户端能做的最低成本优化就是「上传前压缩」——文本类通常 4:1，二进制类基本无效。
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
	// blobMaxDecodedSize 解压上限（防御压缩炸弹）。
	blobMaxDecodedSize = 256 << 20
)

// encodeBlob 返回落盘形态：能明显变小时加 magic 前缀并压缩，否则原样返回。
func encodeBlob(data []byte) []byte {
	if len(data) < blobMinCompressSize {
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
		return data // 压不动（图片/压缩包等）：保持明文，旧客户端仍可读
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
