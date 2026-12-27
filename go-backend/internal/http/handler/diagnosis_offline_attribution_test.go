package handler

import (
	"strings"
	"testing"

	"go-backend/internal/store/model"
	"go-backend/internal/store/repo"
)

func TestDiagnosisOfflineAttributionOnlyBlamesOfflineNode(t *testing.T) {
	rawRepo, err := repo.Open(":memory:")
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	defer rawRepo.Close()
	for _, node := range []model.Node{
		{ID: 1, Name: "gzrk", Status: 1},
		{ID: 2, Name: "hkixyt", Status: 1},
		{ID: 3, Name: "jpaws", Status: 0},
	} {
		if err := rawRepo.DB().Create(&node).Error; err != nil {
			t.Fatalf("create node %s: %v", node.Name, err)
		}
	}
	h := &Handler{repo: rawRepo}

	inNodes := []chainNodeRecord{{ChainType: 1, NodeID: 1, NodeName: "gzrk"}}
	chainHops := [][]chainNodeRecord{{{ChainType: 2, Inx: 1, NodeID: 2, NodeName: "hkixyt"}}}
	outNodes := []chainNodeRecord{{ChainType: 3, NodeID: 3, NodeName: "jpaws"}}
	workItems := []diagnosisWorkItem{
		{fromNodeID: 1, toNode: chainHops[0][0], hasChainHop: true, description: "入口[gzrk]->第1跳[hkixyt]", metadata: map[string]interface{}{"fromChainType": 1, "toChainType": 2}},
		{fromNodeID: 2, toNode: outNodes[0], hasChainHop: true, description: "第1跳[hkixyt]->出口[jpaws]", metadata: map[string]interface{}{"fromChainType": 2, "fromInx": int64(1), "toChainType": 3}},
		{fromNodeID: 3, description: "出口[jpaws]->外网", metadata: map[string]interface{}{"fromChainType": 3, "exitTest": true}},
	}
	prepared := h.prepareDiagnosisWorkItems(workItems, orderedDiagnosisChainNodes(inNodes, chainHops, outNodes))
	if len(prepared) != 3 {
		t.Fatalf("expected 3 work items, got %d", len(prepared))
	}
	results := make([]map[string]interface{}, 0, 3)
	for _, item := range prepared {
		results = append(results, h.finalizeDiagnosisResult(item, map[string]interface{}{"success": false, "message": "TCP连接失败"}))
	}

	if !asBool(results[0]["skipped"], false) || asString(results[0]["attributedNodeName"]) != "jpaws" {
		t.Fatalf("upstream hop should be skipped due to jpaws offline, got %+v", results[0])
	}
	if asBool(results[1]["offlineAttributed"], false) != true || asString(results[1]["attributedNodeName"]) != "jpaws" {
		t.Fatalf("hop->exit should be attributed to jpaws, got %+v", results[1])
	}
	if !strings.Contains(asString(results[1]["message"]), "jpaws 离线") {
		t.Fatalf("expected jpaws offline message, got %v", results[1]["message"])
	}
	if asBool(results[2]["offlineAttributed"], false) != true || asString(results[2]["attributedNodeName"]) != "jpaws" {
		t.Fatalf("exit test should be attributed to jpaws, got %+v", results[2])
	}
	progress := summarizeDiagnosisProgress(results)
	if progress.Failed != 2 || progress.Skipped != 1 {
		t.Fatalf("expected failed=2 skipped=1, got %+v", progress)
	}
}

func TestDiagnosisOfflineAttributionMiddleHopOfflineStillBlamesThatHop(t *testing.T) {
	rawRepo, err := repo.Open(":memory:")
	if err != nil {
		t.Fatalf("open repo: %v", err)
	}
	defer rawRepo.Close()
	for _, node := range []model.Node{
		{ID: 1, Name: "gzrk", Status: 1},
		{ID: 2, Name: "hkixyt", Status: 0},
		{ID: 3, Name: "jpaws", Status: 1},
	} {
		if err := rawRepo.DB().Create(&node).Error; err != nil {
			t.Fatalf("create node %s: %v", node.Name, err)
		}
	}
	h := &Handler{repo: rawRepo}

	inNodes := []chainNodeRecord{{ChainType: 1, NodeID: 1, NodeName: "gzrk"}}
	chainHops := [][]chainNodeRecord{{{ChainType: 2, Inx: 1, NodeID: 2, NodeName: "hkixyt"}}}
	outNodes := []chainNodeRecord{{ChainType: 3, NodeID: 3, NodeName: "jpaws"}}
	workItems := []diagnosisWorkItem{
		{fromNodeID: 1, toNode: chainHops[0][0], hasChainHop: true, description: "入口[gzrk]->第1跳[hkixyt]", metadata: map[string]interface{}{"fromChainType": 1}},
		{fromNodeID: 2, toNode: outNodes[0], hasChainHop: true, description: "第1跳[hkixyt]->出口[jpaws]", metadata: map[string]interface{}{"fromChainType": 2, "fromInx": int64(1)}},
		{fromNodeID: 3, description: "出口[jpaws]->外网", metadata: map[string]interface{}{"fromChainType": 3, "exitTest": true}},
	}
	prepared := h.prepareDiagnosisWorkItems(workItems, orderedDiagnosisChainNodes(inNodes, chainHops, outNodes))
	results := make([]map[string]interface{}, 0, 3)
	for _, item := range prepared {
		results = append(results, h.finalizeDiagnosisResult(item, map[string]interface{}{"success": false, "message": "TCP连接失败"}))
	}

	if asString(results[0]["attributedNodeName"]) != "hkixyt" || asBool(results[0]["offlineAttributed"], false) != true {
		t.Fatalf("entry->hop should be attributed to hkixyt, got %+v", results[0])
	}
	if asString(results[1]["attributedNodeName"]) != "hkixyt" || asBool(results[1]["offlineAttributed"], false) != true {
		t.Fatalf("hop->exit should be attributed to hkixyt, got %+v", results[1])
	}
	if asBool(results[2]["skipped"], false) || results[2]["offlineAttributed"] != nil {
		t.Fatalf("exit test should stay an independent probe, got %+v", results[2])
	}
}
