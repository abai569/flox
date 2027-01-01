package contract_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go-backend/internal/auth"
	"go-backend/internal/store/model"
)

func TestForwardTrafficRatioChangeRescalesUsedTraffic(t *testing.T) {
	secret := "contract-jwt-secret"
	router, repo := setupContractRouter(t, secret)
	now := time.Now().UnixMilli()

	adminToken, err := auth.GenerateToken(1, "admin_user", 0, secret)
	if err != nil {
		t.Fatalf("generate admin token: %v", err)
	}

	if err := repo.DB().Exec(`
		INSERT INTO user(id, user, pwd, role_id, exp_time, flow, in_flow, out_flow, flow_reset_time, num, created_time, updated_time, status)
		VALUES(2, 'ratio_user', '3c85cdebade1c51cf64ca9f3c09d182d', 1, 2727251700000, 99999, 900, 1800, 1, 99999, ?, ?, 1)
	`, now, now).Error; err != nil {
		t.Fatalf("insert user: %v", err)
	}
	if err := repo.DB().Exec(`
		INSERT INTO tunnel(name, traffic_ratio, type, protocol, flow, created_time, updated_time, status, in_ip, inx)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, "ratio-tunnel", 9.0, 1, "tls", 99999, now, now, 1, nil, 0).Error; err != nil {
		t.Fatalf("insert tunnel: %v", err)
	}
	tunnelID := mustLastInsertID(t, repo, "ratio-tunnel")
	if err := repo.DB().Exec(`
		INSERT INTO node(name, secret, server_ip, server_ip_v4, server_ip_v6, port, interface_name, version, http, tls, socks, created_time, updated_time, status, tcp_listen_addr, udp_listen_addr, inx)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, "ratio-node", "ratio-node-secret", "10.40.0.1", "10.40.0.1", "", "32000-32010", "", "v1", 1, 1, 1, now, now, 1, "[::]", "[::]", 0).Error; err != nil {
		t.Fatalf("insert node: %v", err)
	}
	nodeID := mustLastInsertID(t, repo, "ratio-node")
	if err := repo.DB().Exec(`
		INSERT INTO chain_tunnel(tunnel_id, chain_type, node_id, port, strategy, inx, protocol)
		VALUES(?, 1, ?, 32001, 'round', 1, 'tls')
	`, tunnelID, nodeID).Error; err != nil {
		t.Fatalf("insert chain_tunnel: %v", err)
	}
	if err := repo.DB().Exec(`
		INSERT INTO user_tunnel(user_id, tunnel_id, num, flow, in_flow, out_flow, flow_reset_time, exp_time, status)
		VALUES(2, ?, 999, 99999, 900, 1800, 1, 2727251700000, 1)
	`, tunnelID).Error; err != nil {
		t.Fatalf("insert user_tunnel: %v", err)
	}
	if err := repo.DB().Exec(`
		INSERT INTO forward(user_id, user_name, name, tunnel_id, remote_addr, strategy, in_flow, out_flow, traffic_ratio, created_time, updated_time, status, inx)
		VALUES(2, 'ratio_user', 'ratio-forward', ?, '8.8.8.8:53', 'fifo', 900, 1800, 9, ?, ?, 1, 0)
	`, tunnelID, now, now).Error; err != nil {
		t.Fatalf("insert forward: %v", err)
	}
	forwardID := mustLastInsertID(t, repo, "ratio-forward")
	if err := repo.DB().Exec(`INSERT INTO forward_port(forward_id, node_id, port) VALUES(?, ?, ?)`, forwardID, nodeID, 32002).Error; err != nil {
		t.Fatalf("insert forward_port: %v", err)
	}

	server := httptest.NewServer(router)
	defer server.Close()
	stopNode := startMockNodeSession(t, server.URL, "ratio-node-secret")
	defer stopNode()

	postUpdate := func(payload map[string]interface{}) {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/forward/update", bytes.NewReader(body))
		req.Header.Set("Authorization", adminToken)
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		assertCode(t, res, 0)
	}
	checkAll := func(label string, wantIn, wantOut int64) {
		t.Helper()
		var f model.Forward
		if err := repo.DB().First(&f, forwardID).Error; err != nil {
			t.Fatalf("%s query forward: %v", label, err)
		}
		if f.InFlow != wantIn || f.OutFlow != wantOut {
			t.Fatalf("%s forward: got in=%d out=%d, want in=%d out=%d", label, f.InFlow, f.OutFlow, wantIn, wantOut)
		}
		var u model.User
		if err := repo.DB().First(&u, 2).Error; err != nil {
			t.Fatalf("%s query user: %v", label, err)
		}
		if u.InFlow != wantIn || u.OutFlow != wantOut {
			t.Fatalf("%s user: got in=%d out=%d, want in=%d out=%d", label, u.InFlow, u.OutFlow, wantIn, wantOut)
		}
		var ut model.UserTunnel
		if err := repo.DB().Where("user_id = ? AND tunnel_id = ?", 2, tunnelID).First(&ut).Error; err != nil {
			t.Fatalf("%s query user_tunnel: %v", label, err)
		}
		if ut.InFlow != wantIn || ut.OutFlow != wantOut {
			t.Fatalf("%s user_tunnel: got in=%d out=%d, want in=%d out=%d", label, ut.InFlow, ut.OutFlow, wantIn, wantOut)
		}
	}

	// 倍率 9 → 1：已用流量自动按 1/9 折算。
	postUpdate(map[string]interface{}{"id": forwardID, "tunnelId": tunnelID, "trafficRatio": 1})
	checkAll("9to1", 100, 200)

	// 倍率 1 → 2 且手动指定目标总量 3000：先折算为 200/400，再覆盖为 1000/2000。
	postUpdate(map[string]interface{}{"id": forwardID, "tunnelId": tunnelID, "trafficRatio": 2, "usedTrafficBytes": 3000})
	checkAll("ratio2+target", 1000, 2000)

	// 倍率 2 → 4 不再手填：按 2 倍继续折算为 2000/4000。
	postUpdate(map[string]interface{}{"id": forwardID, "tunnelId": tunnelID, "trafficRatio": 4})
	checkAll("2to4", 2000, 4000)
}
