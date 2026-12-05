package syncv2

import (
	"encoding/json"
	"testing"

	"dsh-systray/internal/cloudsync"
)

func raw(v string) json.RawMessage { return json.RawMessage(v) }

func TestPlanSettingsFirstJoin(t *testing.T) {
	local := map[string]json.RawMessage{"a": raw("1"), "b": raw("2")}
	remote := map[string]cloudsync.SettingRecord{
		"a": {Key: "a", Value: raw("9"), OpID: "r1"},
	}
	plan := PlanSettings(local, nil, remote, nil, false)
	if len(plan.Uploads) != 1 || plan.Uploads[0].Key != "b" {
		t.Fatalf("uploads = %+v", plan.Uploads)
	}
	if len(plan.Pending) != 1 || plan.Pending[0].Key != "a" || string(plan.Pending[0].Value) != "9" {
		t.Fatalf("pending = %+v", plan.Pending)
	}
	if plan.Seen["a"] != "r1" {
		t.Fatalf("seen = %+v", plan.Seen)
	}
}

func TestPlanSettingsUploadsLocalChanges(t *testing.T) {
	local := map[string]json.RawMessage{"a": raw("2")}
	baseline := map[string]json.RawMessage{"a": raw("1")}
	remote := map[string]cloudsync.SettingRecord{
		"a": {Key: "a", Value: raw("9"), OpID: "r2"},
	}
	plan := PlanSettings(local, baseline, remote, map[string]string{"a": "r1"}, true)
	if len(plan.Uploads) != 1 || plan.Uploads[0].Key != "a" {
		t.Fatalf("uploads = %+v", plan.Uploads)
	}
	if len(plan.Pending) != 0 {
		t.Fatalf("pending = %+v", plan.Pending)
	}
}

func TestPlanSettingsPullsRemoteChange(t *testing.T) {
	local := map[string]json.RawMessage{"a": raw("1")}
	baseline := map[string]json.RawMessage{"a": raw("1")}
	remote := map[string]cloudsync.SettingRecord{
		"a": {Key: "a", Value: raw("9"), OpID: "r2"},
	}
	plan := PlanSettings(local, baseline, remote, map[string]string{"a": "r1"}, true)
	if len(plan.Pending) != 1 || plan.Pending[0].Key != "a" {
		t.Fatalf("pending = %+v", plan.Pending)
	}
	if plan.Seen["a"] != "r2" {
		t.Fatalf("seen = %+v", plan.Seen)
	}
}

func TestPlanSettingsSeenDoesNotRepeat(t *testing.T) {
	local := map[string]json.RawMessage{"a": raw("1")}
	remote := map[string]cloudsync.SettingRecord{
		"a": {Key: "a", Value: raw("9"), OpID: "r2"},
	}
	plan := PlanSettings(local, nil, remote, map[string]string{"a": "r2"}, false)
	if len(plan.Pending) != 0 {
		t.Fatalf("pending = %+v", plan.Pending)
	}
}
