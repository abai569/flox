package handler

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"
)

// 幽灵 service 对账：定期拉取节点上实际运行的 service，清理 DB 中已无对应 forward 的残留。
//
// 背景：删除/强删规则、Agent 重装等场景下，节点上可能残留 DB 已无记录的 service。
// 这些幽灵 service 持续上报流量，processFlowItem 查不到 forward 会返回 record not found，
// 进而拖垮整批流量上报（已由 flowUpload 跳过坏 item 止血）。这里做根治，定期把它们清掉。
//
// 保护：幽灵 service 必须连续存在超过 staleServiceGrace 才删除，避免误删正在创建/尚未落库的 service。

const (
	staleServiceReconcileInterval = 10 * time.Minute
	staleServiceGrace             = 30 * time.Minute
	staleServiceCommandTimeout    = 5 * time.Second
)

type staleServiceKey struct {
	nodeID      int64
	instanceID  string
	serviceName string
}

// runStaleServiceReconcileLoop 定期执行幽灵 service 对账。
func (h *Handler) runStaleServiceReconcileLoop(ctx context.Context) {
	defer h.jobsWG.Done()
	if h == nil || h.repo == nil {
		return
	}
	ticker := time.NewTicker(staleServiceReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.reconcileStaleServices(time.Now())
		}
	}
}

// reconcileStaleServices 扫描所有在线节点的实例，识别并清理幽灵 service。
func (h *Handler) reconcileStaleServices(now time.Time) {
	if h == nil || h.repo == nil {
		return
	}

	nodes, err := h.repo.ListNodes(nil)
	if err != nil {
		log.Printf("[service-reconcile] list nodes failed: %v", err)
		return
	}
	nodeIDs := make([]int64, 0, len(nodes))
	for _, n := range nodes {
		nodeID := asInt64(n["id"], 0)
		if nodeID <= 0 || asInt(n["status"], 0) != 1 {
			continue
		}
		nodeIDs = append(nodeIDs, nodeID)
	}
	if len(nodeIDs) == 0 {
		return
	}

	instancesByNode, err := h.repo.ListOnlineNodeInstancesByNodeIDs(nodeIDs)
	if err != nil {
		log.Printf("[service-reconcile] list online instances failed: %v", err)
		return
	}

	// 收集本轮发现的幽灵 service（DB 已无对应 forward）。
	seen := make(map[staleServiceKey]struct{})
	for _, nodeID := range nodeIDs {
		instances := instancesByNode[nodeID]
		for _, inst := range instances {
			instanceID := strings.TrimSpace(inst.InstanceID)
			if instanceID == "" {
				continue
			}
			services, listErr := h.listNodeInstanceServiceNames(nodeID, instanceID)
			if listErr != nil {
				continue
			}
			for _, svcName := range services {
				forwardID, _, _, ok := parseFlowServiceIDs(svcName)
				if !ok || forwardID <= 0 {
					// 非 forward 服务（隧道 _tls、联邦、peer share 等），不处理。
					continue
				}
				exists, existsErr := h.repo.ForwardExists(forwardID)
				if existsErr != nil || exists {
					// 存在或查询失败：不当作幽灵，避免误删。
					h.forgetStaleService(nodeID, instanceID, svcName)
					continue
				}
				key := staleServiceKey{nodeID: nodeID, instanceID: instanceID, serviceName: svcName}
				seen[key] = struct{}{}
				h.trackStaleService(key, now)
				if now.UnixMilli()-h.staleServiceFirstSeen(key) >= staleServiceGrace.Milliseconds() {
					h.deleteStaleService(nodeID, instanceID, svcName)
				}
			}
		}
	}

	// 本轮不再出现的幽灵（服务等已恢复正常或 DB 已补记录），清除记录。
	h.pruneStaleServices(seen)
}

// listNodeInstanceServiceNames 拉取某实例上当前注册的 service 名称列表。
func (h *Handler) listNodeInstanceServiceNames(nodeID int64, instanceID string) ([]string, error) {
	res, err := h.sendNodeCommandToInstanceWithTimeout(nodeID, instanceID, "ListServices", map[string]interface{}{}, staleServiceCommandTimeout, false, false)
	if err != nil {
		return nil, err
	}
	if res.Data == nil {
		return nil, fmt.Errorf("node %d instance %s returned no service list", nodeID, instanceID)
	}
	servicesRaw, ok := res.Data["services"].([]interface{})
	if !ok {
		return nil, fmt.Errorf("node %d instance %s returned invalid service list", nodeID, instanceID)
	}
	names := make([]string, 0, len(servicesRaw))
	for _, s := range servicesRaw {
		svc, ok := s.(map[string]interface{})
		if !ok {
			continue
		}
		if name := strings.TrimSpace(asString(svc["name"])); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// deleteStaleService 删除实例上的幽灵 service，并清除跟踪记录。
func (h *Handler) deleteStaleService(nodeID int64, instanceID, serviceName string) {
	_, err := h.sendNodeCommandToInstanceWithTimeout(nodeID, instanceID, "DeleteService", map[string]interface{}{
		"services": []string{serviceName},
	}, staleServiceCommandTimeout, false, true)
	if err != nil {
		log.Printf("[service-reconcile] delete stale service node=%d instance=%s service=%s failed: %v",
			nodeID, instanceID, serviceName, err)
		return
	}
	log.Printf("[service-reconcile] deleted stale service node=%d instance=%s service=%s", nodeID, instanceID, serviceName)
	h.forgetStaleService(nodeID, instanceID, serviceName)
}

// --- 幽灵 service 跟踪状态（内存，按首次发现时间做宽限期） ---

var staleServiceMu sync.Mutex
var staleServiceFirstSeenAt = make(map[staleServiceKey]int64)

func (h *Handler) trackStaleService(key staleServiceKey, now time.Time) {
	staleServiceMu.Lock()
	defer staleServiceMu.Unlock()
	if _, ok := staleServiceFirstSeenAt[key]; !ok {
		staleServiceFirstSeenAt[key] = now.UnixMilli()
	}
}

func (h *Handler) staleServiceFirstSeen(key staleServiceKey) int64 {
	staleServiceMu.Lock()
	defer staleServiceMu.Unlock()
	return staleServiceFirstSeenAt[key]
}

func (h *Handler) forgetStaleService(nodeID int64, instanceID, serviceName string) {
	staleServiceMu.Lock()
	defer staleServiceMu.Unlock()
	delete(staleServiceFirstSeenAt, staleServiceKey{nodeID: nodeID, instanceID: instanceID, serviceName: serviceName})
}

func (h *Handler) pruneStaleServices(seen map[staleServiceKey]struct{}) {
	staleServiceMu.Lock()
	defer staleServiceMu.Unlock()
	for key := range staleServiceFirstSeenAt {
		if _, ok := seen[key]; !ok {
			delete(staleServiceFirstSeenAt, key)
		}
	}
}
