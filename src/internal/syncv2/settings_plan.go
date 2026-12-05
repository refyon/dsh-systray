package syncv2

import (
	"bytes"
	"encoding/json"
	"sort"

	"dsh-systray/internal/cloudsync"
)

type KeyValue struct {
	Key   string
	Value json.RawMessage
}

type SettingsPlan struct {
	Uploads []KeyValue
	Pending []KeyValue
	Seen    map[string]string
}

// PlanSettings 根据本地值、上次基线、远端记录计算本轮上传/待生效。
// baselineKnown=false 表示首次连接已有远端空间：已有 key 以远端为准，缺的 key 上传本地。
func PlanSettings(local, baseline map[string]json.RawMessage, remote map[string]cloudsync.SettingRecord, seen map[string]string, baselineKnown bool) SettingsPlan {
	out := SettingsPlan{Seen: map[string]string{}}
	for k, v := range seen {
		out.Seen[k] = v
	}
	localKeys := sortedRawKeys(local)
	for _, key := range localKeys {
		lv := local[key]
		if !baselineKnown {
			if _, ok := remote[key]; !ok {
				out.Uploads = append(out.Uploads, KeyValue{Key: key, Value: lv})
			}
			continue
		}
		if bv, ok := baseline[key]; !ok || !jsonEqual(bv, lv) {
			out.Uploads = append(out.Uploads, KeyValue{Key: key, Value: lv})
			continue
		}
	}
	remoteKeys := make([]string, 0, len(remote))
	for key := range remote {
		remoteKeys = append(remoteKeys, key)
	}
	sort.Strings(remoteKeys)
	for _, key := range remoteKeys {
		rec := remote[key]
		if rec.OpID == seen[key] {
			continue
		}
		out.Seen[key] = rec.OpID
		lv, localOK := local[key]
		if localOK && jsonEqual(lv, rec.Value) {
			continue
		}
		if localOK && baselineKnown {
			if bv, ok := baseline[key]; ok && !jsonEqual(bv, lv) {
				continue // 本地已改动：本轮上传本地，不让远端覆盖
			}
		}
		out.Pending = append(out.Pending, KeyValue{Key: key, Value: rec.Value})
	}
	return out
}

func sortedRawKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func jsonEqual(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	var av, bv bytes.Buffer
	if json.Compact(&av, a) != nil || json.Compact(&bv, b) != nil {
		return bytes.Equal(a, b)
	}
	return bytes.Equal(av.Bytes(), bv.Bytes())
}
