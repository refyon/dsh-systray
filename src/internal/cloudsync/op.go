package cloudsync

import (
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

type OpType string

const (
	OpAddEntry      OpType = "add_entry"
	OpRenameEntry   OpType = "rename_entry"
	OpRemoveEntry   OpType = "remove_entry"
	OpSetSourcePath OpType = "set_source_path"
	OpPutFile       OpType = "put_file"
	OpRemoveFile    OpType = "remove_file"
)

const (
	EntryKindFile = "file"
	EntryKindDir  = "dir"
)

// Op 是一条不可变的文件同步操作；按 HLC 排序后由各端重放。
type Op struct {
	OpID       string `json:"opId"`
	HLC        HLC    `json:"hlc"`
	Type       OpType `json:"type"`
	EntryID    string `json:"entryId"`
	Name       string `json:"name,omitempty"`
	Kind       string `json:"kind,omitempty"`
	SourcePath string `json:"sourcePath,omitempty"`
	RelPath    string `json:"relPath,omitempty"`
	Blob       string `json:"blob,omitempty"`
	Size       int64  `json:"size,omitempty"`
	MTime      int64  `json:"mtime,omitempty"`
	// Chunks 大文件的分块摘要（按顺序）。非空时文件内容不在 blobs/<Blob>，而是由这些块拼成；
	// Blob 仍是整文件摘要，比较/寻址语义不变。
	Chunks []string `json:"chunks,omitempty"`
}

func (o Op) Validate() error {
	if strings.TrimSpace(o.OpID) == "" {
		return fmt.Errorf("%w: empty opId", ErrInvalidInput)
	}
	if o.HLC.Device == "" || o.HLC.Wall < 0 {
		return fmt.Errorf("%w: invalid hlc", ErrInvalidInput)
	}
	if strings.TrimSpace(o.EntryID) == "" {
		return fmt.Errorf("%w: empty entryId", ErrInvalidInput)
	}
	switch o.Type {
	case OpAddEntry:
		if strings.TrimSpace(o.Name) == "" {
			return fmt.Errorf("%w: add_entry without name", ErrInvalidInput)
		}
		if o.Kind != EntryKindFile && o.Kind != EntryKindDir {
			return fmt.Errorf("%w: invalid entry kind", ErrInvalidInput)
		}
	case OpRenameEntry:
		if strings.TrimSpace(o.Name) == "" {
			return fmt.Errorf("%w: rename_entry without name", ErrInvalidInput)
		}
	case OpRemoveEntry:
	case OpSetSourcePath:
		if strings.TrimSpace(o.SourcePath) == "" {
			return fmt.Errorf("%w: set_source_path without path", ErrInvalidInput)
		}
	case OpPutFile:
		if err := validateRelPath(o.RelPath); err != nil {
			return err
		}
		if o.Size < 0 {
			return fmt.Errorf("%w: negative size", ErrInvalidInput)
		}
		if !validBlobHash(o.Blob) {
			return fmt.Errorf("%w: invalid blob hash", ErrInvalidInput)
		}
		for _, chunk := range o.Chunks {
			if !validBlobHash(chunk) {
				return fmt.Errorf("%w: invalid chunk hash", ErrInvalidInput)
			}
		}
	case OpRemoveFile:
		if err := validateRelPath(o.RelPath); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: unknown op type %q", ErrInvalidInput, o.Type)
	}
	return nil
}

func validateRelPath(rel string) error {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") {
		return fmt.Errorf("%w: invalid relative path %q", ErrInvalidInput, rel)
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("%w: invalid relative path %q", ErrInvalidInput, rel)
		}
	}
	return nil
}

func validBlobHash(hash string) bool {
	if len(hash) != 64 {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

// SortOps 返回按 HLC 排序、按 opId 去重后的新切片。
func SortOps(ops []Op) []Op {
	out := append([]Op(nil), ops...)
	sort.SliceStable(out, func(i, j int) bool {
		if c := out[i].HLC.Compare(out[j].HLC); c != 0 {
			return c < 0
		}
		return out[i].OpID < out[j].OpID
	})
	seen := make(map[string]bool, len(out))
	dst := out[:0]
	for _, op := range out {
		if seen[op.OpID] {
			continue
		}
		seen[op.OpID] = true
		dst = append(dst, op)
	}
	return dst
}
