package cloudsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
)

const settingsPrefix = "settings/keys/"

// SettingRecord 是设置项的一次 LWW 写入；同一 key 取 HLC 最大者。
type SettingRecord struct {
	Key      string          `json:"key"`
	Value    json.RawMessage `json:"value"`
	OpID     string          `json:"opId"`
	HLC      HLC             `json:"hlc"`
	DeviceID string          `json:"deviceId"`
}

func (r SettingRecord) Validate() error {
	if strings.TrimSpace(r.Key) == "" {
		return fmt.Errorf("%w: empty setting key", ErrInvalidInput)
	}
	if strings.TrimSpace(r.OpID) == "" || r.HLC.Device == "" {
		return fmt.Errorf("%w: invalid setting record", ErrInvalidInput)
	}
	if !json.Valid(r.Value) {
		return fmt.Errorf("%w: invalid setting value", ErrInvalidInput)
	}
	return nil
}

type SettingsStore struct {
	space *Space
}

func NewSettingsStore(space *Space) (*SettingsStore, error) {
	if space == nil {
		return nil, fmt.Errorf("%w: nil space", ErrInvalidInput)
	}
	return &SettingsStore{space: space}, nil
}

func (s *SettingsStore) Put(ctx context.Context, key string, value any) (SettingRecord, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return SettingRecord{}, err
	}
	h := s.space.clock.Now()
	rec := SettingRecord{
		Key:      key,
		Value:    data,
		OpID:     s.space.newOpID(h),
		HLC:      h,
		DeviceID: s.space.deviceID,
	}
	if err := rec.Validate(); err != nil {
		return SettingRecord{}, err
	}
	if err := s.putRecord(ctx, rec); err != nil {
		return SettingRecord{}, err
	}
	return rec, nil
}

func (s *SettingsStore) putRecord(ctx context.Context, rec SettingRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	path := s.space.path(settingsPrefix + settingKeyHash(rec.Key) + ".json")
	return s.space.store.Put(ctx, path, bytes.NewReader(data), int64(len(data)), time.Now())
}

func (s *SettingsStore) List(ctx context.Context) ([]SettingRecord, error) {
	prefix := s.space.path(strings.TrimSuffix(settingsPrefix, "/")) + "/"
	objects, err := s.space.store.List(ctx, prefix)
	if err != nil {
		if isNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []SettingRecord
	for _, obj := range objects {
		if !strings.HasSuffix(obj.Path, ".json") {
			continue
		}
		r, err := s.space.store.Get(ctx, obj.Path)
		if err != nil {
			return nil, err
		}
		data, err := readAllLimit(r, 1<<20)
		if err != nil {
			return nil, err
		}
		var rec SettingRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			return nil, fmt.Errorf("cloudsync: decode setting %s: %w", obj.Path, err)
		}
		if err := rec.Validate(); err != nil {
			return nil, fmt.Errorf("cloudsync: invalid setting %s: %w", obj.Path, err)
		}
		s.space.clock.Observe(rec.HLC)
		out = append(out, rec)
	}
	return out, nil
}

func (s *SettingsStore) ReadMerged(ctx context.Context) (map[string]SettingRecord, error) {
	records, err := s.List(ctx)
	if err != nil {
		return nil, err
	}
	merged := MergeSettings(records)
	out := make(map[string]SettingRecord, len(merged))
	for _, rec := range merged {
		out[rec.Key] = rec
	}
	return out, nil
}

func (s *SettingsStore) Get(ctx context.Context, key string) (SettingRecord, bool, error) {
	merged, err := s.ReadMerged(ctx)
	if err != nil {
		return SettingRecord{}, false, err
	}
	rec, ok := merged[key]
	return rec, ok, nil
}

// MergeSettings 返回每个 key 的最新记录，按 key 排序，结果确定。
func MergeSettings(records []SettingRecord) []SettingRecord {
	latest := make(map[string]SettingRecord)
	for _, rec := range records {
		if err := rec.Validate(); err != nil {
			continue
		}
		prev, ok := latest[rec.Key]
		if !ok || settingNewer(rec, prev) {
			latest[rec.Key] = rec
		}
	}
	out := make([]SettingRecord, 0, len(latest))
	for _, rec := range latest {
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func settingNewer(a, b SettingRecord) bool {
	if c := a.HLC.Compare(b.HLC); c != 0 {
		return c > 0
	}
	return a.OpID > b.OpID
}

func settingKeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}
