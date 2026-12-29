package repo

import (
	"testing"
	"time"

	"go-backend/internal/store/model"
)

func TestMigrateForwardFlowResetDefaultOff(t *testing.T) {
	r, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	defer r.Close()

	now := int64(1798387201000)
	if err := r.db.Create(&model.Forward{
		UserID: 1, UserName: "u1", Name: "legacy", TunnelID: 1,
		RemoteAddr: "1.2.3.4:443", CreatedTime: now, UpdatedTime: now,
		Status: 1, FlowResetTime: 27,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := r.db.Create(&model.Forward{
		UserID: 1, UserName: "u1", Name: "unset", TunnelID: 1,
		RemoteAddr: "1.2.3.4:443", CreatedTime: now, UpdatedTime: now,
		Status: 1, FlowResetTime: 0,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// 模拟升级前状态：清掉 Open() 已写入的迁移标记，保留历史补填值。
	if err := r.db.Where("name = ?", "forward_flow_reset_default_off").Delete(&floxSchemaMigration{}).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateForwardFlowResetDefaultOff(r.db); err != nil {
		t.Fatal(err)
	}
	var nonZero int64
	if err := r.db.Model(&model.Forward{}).Where("flow_reset_time <> 0").Count(&nonZero).Error; err != nil {
		t.Fatal(err)
	}
	if nonZero != 0 {
		t.Fatalf("expected all legacy flow_reset_time cleared to 0, got %d", nonZero)
	}

	// 用户后续手动设置归零日后，重复迁移不得覆盖。
	if err := r.db.Model(&model.Forward{}).Where("name = ?", "legacy").Update("flow_reset_time", 15).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrateForwardFlowResetDefaultOff(r.db); err != nil {
		t.Fatal(err)
	}
	var day int
	if err := r.db.Model(&model.Forward{}).Where("name = ?", "legacy").Pluck("flow_reset_time", &day).Error; err != nil {
		t.Fatal(err)
	}
	if day != 15 {
		t.Fatalf("user-configured flow_reset_time overwritten: got %d, want 15", day)
	}
}

func TestCreateForwardTxFlowResetTime(t *testing.T) {
	r, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	defer r.Close()

	now := int64(1798387201000) // 2026-12-27 08:00:00 UTC+8
	wantDay := time.UnixMilli(now).Day()

	cases := []struct {
		name  string
		input int
		want  int
	}{
		{"auto_by_created_day", -1, wantDay},
		{"explicit_off", 0, 0},
		{"explicit_day", 15, 15},
	}
	for _, tc := range cases {
		id, err := r.CreateForwardTx(1, "u1", tc.name, 1, "1.2.3.4:443", "fifo",
			now, 0, nil, 0, "", nil, 0, 0, nil, false, 0, "gost", 0, tc.input)
		if err != nil {
			t.Fatalf("%s: create forward: %v", tc.name, err)
		}
		var f model.Forward
		if err := r.db.Where("id = ?", id).First(&f).Error; err != nil {
			t.Fatalf("%s: load forward: %v", tc.name, err)
		}
		if f.FlowResetTime != tc.want {
			t.Fatalf("%s: flow_reset_time = %d, want %d", tc.name, f.FlowResetTime, tc.want)
		}
	}
}
