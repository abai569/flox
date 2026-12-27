package repo

import (
	"testing"

	"go-backend/internal/store/model"
)

func TestForwardDeleteAuditRecordAndList(t *testing.T) {
	r, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	defer r.Close()

	entries := []model.ForwardDeleteAudit{
		{
			ForwardID:         254,
			ForwardName:       "翻墙",
			UserID:            17,
			UserName:          "luoni",
			TunnelID:          1,
			Status:            1,
			Reason:            "cleanup_forwards_for_user_tunnel",
			Detail:            "user_id=17 tunnel_id=1",
			NodeServiceResult: "DeleteService_failed: node offline",
			ActorUserID:       1,
			ActorRoleID:       0,
			ActorName:         "admin",
			ActorIP:           "127.0.0.1",
			CreatedTime:       1000,
		},
		{
			ForwardID:         257,
			ForwardName:       "new",
			UserID:            17,
			Reason:            "forward_delete",
			NodeServiceResult: "DeleteService_ok",
			CreatedTime:       2000,
		},
	}
	for _, entry := range entries {
		if err := r.RecordForwardDeleteAudit(entry); err != nil {
			t.Fatalf("record audit: %v", err)
		}
	}

	all, err := r.ListForwardDeleteAudits(0, 10)
	if err != nil {
		t.Fatalf("list audits: %v", err)
	}
	if len(all) != 2 || all[0].ForwardID != 257 || all[1].ForwardID != 254 {
		t.Fatalf("unexpected audit order/count: %+v", all)
	}
	if all[1].NodeServiceResult != "DeleteService_failed: node offline" {
		t.Fatalf("node service result lost: %q", all[1].NodeServiceResult)
	}

	filtered, err := r.ListForwardDeleteAudits(254, 10)
	if err != nil {
		t.Fatalf("list filtered audits: %v", err)
	}
	if len(filtered) != 1 || filtered[0].Reason != "cleanup_forwards_for_user_tunnel" {
		t.Fatalf("unexpected filtered audits: %+v", filtered)
	}
}
