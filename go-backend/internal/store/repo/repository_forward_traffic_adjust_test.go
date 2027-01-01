package repo

import (
	"testing"

	"go-backend/internal/store/model"
)

func TestReconcileForwardTrafficUsageSyncsUserAndUserTunnel(t *testing.T) {
	r, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	defer r.Close()

	now := int64(1798387201000)
	user := model.User{
		User: "u1", Pwd: "x", RoleID: 1, ExpTime: now,
		Flow: 100, InFlow: 900, OutFlow: 1800,
		Num: 1, CreatedTime: now, Status: 1,
	}
	if err := r.db.Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	userTunnel := model.UserTunnel{
		UserID: user.ID, TunnelID: 9, Num: 1, Flow: 100,
		InFlow: 900, OutFlow: 1800, ExpTime: now, Status: 1,
	}
	if err := r.db.Create(&userTunnel).Error; err != nil {
		t.Fatal(err)
	}
	forward := model.Forward{
		UserID: user.ID, UserName: "u1", Name: "f1", TunnelID: 9,
		RemoteAddr: "1.2.3.4:443", InFlow: 900, OutFlow: 1800,
		CreatedTime: now, UpdatedTime: now, Status: 1,
	}
	if err := r.db.Create(&forward).Error; err != nil {
		t.Fatal(err)
	}

	check := func(label string, gotIn, gotOut, wantIn, wantOut int64) {
		t.Helper()
		if gotIn != wantIn || gotOut != wantOut {
			t.Fatalf("%s: got in=%d out=%d, want in=%d out=%d", label, gotIn, gotOut, wantIn, wantOut)
		}
	}
	reload := func() (model.Forward, model.User, model.UserTunnel) {
		t.Helper()
		var f model.Forward
		if err := r.db.First(&f, forward.ID).Error; err != nil {
			t.Fatal(err)
		}
		var u model.User
		if err := r.db.First(&u, user.ID).Error; err != nil {
			t.Fatal(err)
		}
		var ut model.UserTunnel
		if err := r.db.First(&ut, userTunnel.ID).Error; err != nil {
			t.Fatal(err)
		}
		return f, u, ut
	}

	// 倍率 9 → 1：已用流量按 1/9 折算，并同步用户与用户-隧道累计。
	if err := r.ReconcileForwardTrafficUsage(forward.ID, 1.0/9.0, nil); err != nil {
		t.Fatalf("rescale: %v", err)
	}
	f, u, ut := reload()
	check("forward rescale", f.InFlow, f.OutFlow, 100, 200)
	check("user rescale", u.InFlow, u.OutFlow, 100, 200)
	check("user_tunnel rescale", ut.InFlow, ut.OutFlow, 100, 200)

	// 手动目标覆盖：按当前上下行比例(1:2)分配总量 3000。
	target := int64(3000)
	if err := r.ReconcileForwardTrafficUsage(forward.ID, 1, &target); err != nil {
		t.Fatalf("target: %v", err)
	}
	f, u, ut = reload()
	check("forward target", f.InFlow, f.OutFlow, 1000, 2000)
	check("user target", u.InFlow, u.OutFlow, 1000, 2000)
	check("user_tunnel target", ut.InFlow, ut.OutFlow, 1000, 2000)

	// 目标调低时差值同步回退，不出现负数。
	small := int64(0)
	if err := r.ReconcileForwardTrafficUsage(forward.ID, 1, &small); err != nil {
		t.Fatalf("target zero: %v", err)
	}
	f, u, ut = reload()
	check("forward zero", f.InFlow, f.OutFlow, 0, 0)
	check("user zero", u.InFlow, u.OutFlow, 0, 0)
	check("user_tunnel zero", ut.InFlow, ut.OutFlow, 0, 0)

	// 无变化直接返回。
	if err := r.ReconcileForwardTrafficUsage(forward.ID, 1, nil); err != nil {
		t.Fatalf("noop: %v", err)
	}
}
