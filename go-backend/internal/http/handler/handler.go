package handler

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go-backend/internal/auth"
	"go-backend/internal/health"
	"go-backend/internal/http/client"
	"go-backend/internal/http/middleware"
	"go-backend/internal/http/response"
	"go-backend/internal/metrics"
	"go-backend/internal/security"
	"go-backend/internal/store/repo"
	"go-backend/internal/telegram"
	"go-backend/internal/ws"

	"gorm.io/gorm"
)

type Handler struct {
	repo        *repo.Repository
	jwtSecret   string
	wsServer    *ws.Server
	metrics     *metrics.IngestionService
	healthCheck *health.Checker
	bestExit    *bestExitManager
	floxVersion string

	captchaMu     sync.Mutex
	captchaTokens map[string]int64

	jobsMu      sync.Mutex
	jobsCancel  context.CancelFunc
	jobsStarted bool
	jobsWG      sync.WaitGroup

	crossBorderMu       sync.Mutex
	crossBorderTimers   map[string]*time.Timer
	crossBorderInFlight map[string]struct{}
	crossBorderNotificationMu sync.Mutex
	crossBorderNotifications  map[string]crossBorderNotificationState
	crossBorderRateLimitedUntil int64
	crossBorderClosed   bool

	systemUpgradeMu sync.Mutex

	qualityProber       *tunnelQualityProber
	nodeGroupHandler    *NodeGroupHandler
	nodeTagHandler      *NodeTagHandler
	packageGroupHandler *PackageGroupHandler

	nftablesDomainMu    sync.Mutex
	nftablesDomainCache map[int64]string

	telegramBot      *telegram.Bot
	nodeTrafficCache sync.Map // map[int64]*nodeTrafficCacheEntry
	// 上线补跑归零的幂等记录：map[string]int64，key 为 "nodeID:instanceID"，value 为上次尝试时间戳(ms)。
	flowResetReconnectAttempts sync.Map
	// 节点重连后运行时重部署的防抖：map[int64]int64，key 为 nodeID，value 为上次调度时间戳(ms)。
	// 多实例节点上线会触发多次 onNodeOnline，短时间内合并为一次延迟重部署，等实例全部就绪。
	nodeRuntimeRedeployMu      sync.Mutex
	nodeRuntimeRedeployPending map[int64]int64

	peerShareEventMu          sync.Mutex
	peerShareEventSubscribers map[int64]map[chan peerShareEvent]struct{}
	peerShareEventRevisions   map[int64]int64
	remoteEventMu             sync.Mutex
	remoteEventWorkers        map[int64]remoteEventWorker
	remoteRuntimeMu           sync.Mutex
	remoteRuntimeApplied      map[int64]string
	remoteRuntimeRedeploying  map[int64]bool
	remoteForwardMetricsMu    sync.RWMutex
	remoteForwardMetrics      map[int64]map[int64]remoteForwardMetric
	flowEffects               *[]func()
	flowRelayReportID         string
}

type crossBorderNotificationState struct {
	Status         string
	LastNotifiedAt int64
	NotifyCount    int
}

type remoteEventWorker struct {
	cancel      context.CancelFunc
	fingerprint string
}

type remoteForwardMetric struct {
	InSpeed     uint64
	OutSpeed    uint64
	Connections int
	UpdatedAt   time.Time
}

func (h *Handler) replaceRemoteForwardMetrics(nodeID int64, metrics []client.RemoteForwardMetric) {
	if h == nil || nodeID <= 0 {
		return
	}
	now := time.Now()
	h.remoteForwardMetricsMu.Lock()
	defer h.remoteForwardMetricsMu.Unlock()
	if h.remoteForwardMetrics[nodeID] == nil {
		h.remoteForwardMetrics[nodeID] = make(map[int64]remoteForwardMetric)
	}
	for forwardID, metric := range h.remoteForwardMetrics[nodeID] {
		if now.Sub(metric.UpdatedAt) > 30*time.Second {
			delete(h.remoteForwardMetrics[nodeID], forwardID)
		}
	}
	for _, metric := range metrics {
		if metric.ForwardID <= 0 {
			continue
		}
		h.remoteForwardMetrics[nodeID][metric.ForwardID] = remoteForwardMetric{
			InSpeed: metric.InSpeed, OutSpeed: metric.OutSpeed,
			Connections: metric.Connections, UpdatedAt: now,
		}
	}
}

func (h *Handler) getRemoteForwardMetric(nodeID, forwardID int64) (remoteForwardMetric, bool) {
	if h == nil || nodeID <= 0 || forwardID <= 0 {
		return remoteForwardMetric{}, false
	}
	h.remoteForwardMetricsMu.RLock()
	metric, ok := h.remoteForwardMetrics[nodeID][forwardID]
	h.remoteForwardMetricsMu.RUnlock()
	if !ok || time.Since(metric.UpdatedAt) > 30*time.Second {
		return remoteForwardMetric{}, false
	}
	return metric, true
}

func (h *Handler) refreshRemoteForwardMetrics(nodeID int64) {
	if h == nil || h.repo == nil || nodeID <= 0 {
		return
	}
	node, err := h.getNodeRecord(nodeID)
	if err != nil || node == nil || node.IsRemote != 1 {
		return
	}
	remoteURL := strings.TrimSpace(node.RemoteURL)
	remoteToken := strings.TrimSpace(node.RemoteToken)
	if remoteURL == "" || remoteToken == "" {
		return
	}
	info, err := client.NewFederationClientWithTimeout(defaultNodeCommandTimeout).Connect(
		remoteURL,
		remoteToken,
		h.federationLocalDomain(),
	)
	if err == nil && info != nil {
		h.replaceRemoteForwardMetrics(nodeID, info.ForwardMetrics)
	}
}

func (h *Handler) broadcastRemoteUsageChanged(nodeID, revision int64) {
	if h == nil || h.wsServer == nil || nodeID <= 0 {
		return
	}
	payload, _ := json.Marshal(map[string]interface{}{
		"id": nodeID, "type": "remote_usage_changed",
		"data": map[string]interface{}{"nodeId": nodeID, "revision": revision},
	})
	h.wsServer.BroadcastToAdmins(string(payload))
}

func (h *Handler) TelegramBot() *telegram.Bot {
	if h == nil {
		return nil
	}
	return h.telegramBot
}

// telegramNotifyConfigKeys 是 Telegram 通知分组/事件的配置键清单。
var telegramNotifyConfigKeys = []string{
	telegram.NotifyGroupKey(telegram.GroupNode),
	telegram.NotifyEventKey(telegram.GroupNode, telegram.EventNodeStatus),
	telegram.NotifyEventKey(telegram.GroupNode, telegram.EventNodeExpiry),
	telegram.NotifyEventKey(telegram.GroupNode, telegram.EventNodeTrafficAlert),
	telegram.NotifyEventKey(telegram.GroupNode, telegram.EventNodeTrafficReset),
	telegram.NotifyEventKey(telegram.GroupNode, telegram.EventNodeShare),
	telegram.NotifyEventKey(telegram.GroupNode, telegram.EventNodeCrossBorder),

	telegram.NotifyGroupKey(telegram.GroupUser),
	telegram.NotifyEventKey(telegram.GroupUser, telegram.EventUserRegister),
	telegram.NotifyEventKey(telegram.GroupUser, telegram.EventUserExpiry),
	telegram.NotifyEventKey(telegram.GroupUser, telegram.EventUserTrafficAlert),
	telegram.NotifyEventKey(telegram.GroupUser, telegram.EventUserFlowReset),

	telegram.NotifyGroupKey(telegram.GroupForward),
	telegram.NotifyEventKey(telegram.GroupForward, telegram.EventForwardTrafficReset),

	telegram.NotifyGroupKey(telegram.GroupOrder),
	telegram.NotifyEventKey(telegram.GroupOrder, telegram.EventOrderEvent),

	telegram.NotifyGroupKey(telegram.GroupMonitor),
	telegram.NotifyEventKey(telegram.GroupMonitor, telegram.EventMonitorEvent),

	telegram.NotifyGroupKey(telegram.GroupSystem),
	telegram.NotifyEventKey(telegram.GroupSystem, telegram.EventSystemStartup),
	telegram.NotifyEventKey(telegram.GroupSystem, telegram.EventSystemBackup),
}

// loadTelegramNotifySwitches 读取通知开关；缺省（未配置）视为开启。
func (h *Handler) loadTelegramNotifySwitches() map[string]bool {
	out := make(map[string]bool, len(telegramNotifyConfigKeys))
	if h == nil || h.repo == nil {
		return out
	}
	cfg, err := h.repo.GetConfigsByNames(telegramNotifyConfigKeys)
	if err != nil {
		return out
	}
	for key, value := range cfg {
		out[key] = strings.EqualFold(strings.TrimSpace(value), "true")
	}
	return out
}

// notifyUserTrafficThreshold 在用户总流量跨过 80/90/100% 阈值时发送一次告警。
func (h *Handler) notifyUserTrafficThreshold(userID int64) {
	if h == nil || h.repo == nil || userID <= 0 {
		return
	}
	crossed, userName, err := h.repo.BumpUserTrafficNotifyThresholds(userID)
	if err != nil {
		return
	}
	for _, pct := range crossed {
		percent := pct
		h.sendBotNotification(func(bot *telegram.Bot) {
			bot.SendTrafficAlert(userName, percent)
		})
	}
}

func (h *Handler) deleteNodeTrafficCacheEntries(nodeID int64) {
	if h == nil {
		return
	}
	prefix := fmt.Sprintf("%d:", nodeID)
	h.nodeTrafficCache.Range(func(key, value any) bool {
		if k, ok := key.(string); ok && strings.HasPrefix(k, prefix) {
			h.nodeTrafficCache.Delete(k)
		}
		return true
	})
}

func (h *Handler) deleteNodeInstanceTrafficCacheEntry(nodeID int64, instanceID string) {
	if h == nil {
		return
	}
	instanceID = strings.TrimSpace(instanceID)
	if nodeID <= 0 || instanceID == "" {
		return
	}
	h.nodeTrafficCache.Delete(fmt.Sprintf("%d:%s", nodeID, instanceID))
}

type nodeTrafficCacheEntry struct {
	limitGB int64
	name    string
	mask    int32
}

func (h *Handler) maybeCheckNodeTraffic(nodeID int64, instanceID string, periodRx, periodTx uint64) {
	if h == nil || h.repo == nil {
		return
	}
	instanceID = strings.TrimSpace(instanceID)
	if instanceID == "" || strings.EqualFold(instanceID, "default") {
		return
	}
	cacheKey := fmt.Sprintf("%d:%s", nodeID, instanceID)
	raw, ok := h.nodeTrafficCache.Load(cacheKey)
	var entry *nodeTrafficCacheEntry
	if !ok {
		info, err := h.repo.GetNodeInstanceTrafficLimitInfo(nodeID, instanceID)
		if err != nil || info == nil || info.LimitGB <= 0 {
			h.nodeTrafficCache.Store(cacheKey, &nodeTrafficCacheEntry{limitGB: -1})
			return
		}
		entry = &nodeTrafficCacheEntry{limitGB: info.LimitGB, name: info.Name, mask: int32(info.Mask)}
		h.nodeTrafficCache.Store(cacheKey, entry)
	} else {
		entry = raw.(*nodeTrafficCacheEntry)
	}
	if entry == nil || entry.limitGB <= 0 {
		return
	}

	info, err := h.repo.GetNodeInstanceTrafficLimitInfo(nodeID, instanceID)
	if err != nil || info == nil {
		return
	}
	used := info.PeriodNetInBytes + info.PeriodNetOutBytes + info.ManualInBytes + info.ManualOutBytes
	if used < 0 {
		used = 0
	}
	remainingGB := entry.limitGB - used/(1024*1024*1024)
	if remainingGB < 0 {
		remainingGB = 0
	}
	nodeName := entry.name

	mask := entry.mask
	changed := false

	// 从高到低检查：100G → 50G → 20G
	if remainingGB < 100 && (mask&1) == 0 {
		h.sendBotNotification(func(bot *telegram.Bot) {
			bot.SendNodeTrafficAlert(nodeName, remainingGB, 100)
		})
		mask |= 1
		changed = true
	}
	if remainingGB < 50 && (mask&2) == 0 {
		h.sendBotNotification(func(bot *telegram.Bot) {
			bot.SendNodeTrafficAlert(nodeName, remainingGB, 50)
		})
		mask |= 2
		changed = true
	}
	if remainingGB < 20 && (mask&4) == 0 {
		h.sendBotNotification(func(bot *telegram.Bot) {
			bot.SendNodeTrafficAlert(nodeName, remainingGB, 20)
		})
		mask |= 4
		changed = true
	}

	if changed {
		entry.mask = mask
		_ = h.repo.UpdateNodeInstanceTrafficNotifiedMask(nodeID, instanceID, int(mask))
	}
}

func (h *Handler) enforceNodeTrafficLimit(nodeID int64, instanceID string, periodNetIn, periodNetOut int64) {
	if h == nil || h.repo == nil || nodeID <= 0 {
		return
	}
	instanceID = strings.TrimSpace(instanceID)
	if instanceID == "" || strings.EqualFold(instanceID, "default") {
		return
	}

	info, err := h.repo.GetNodeInstanceTrafficLimitInfo(nodeID, instanceID)
	if err != nil || info == nil || info.LimitGB <= 0 {
		return
	}
	if info.Weight <= 0 {
		return
	}

	if periodNetIn < 0 || periodNetOut < 0 {
		return
	}
	periodNet := info.PeriodNetInBytes + info.PeriodNetOutBytes
	if reportedPeriodNet := periodNetIn + periodNetOut; reportedPeriodNet > periodNet {
		periodNet = reportedPeriodNet
	}
	totalUsed := periodNet + info.ManualInBytes + info.ManualOutBytes
	if totalUsed < 0 {
		totalUsed = 0
	}
	limitBytes := info.LimitGB * 1024 * 1024 * 1024

	if totalUsed >= limitBytes {
		paused, err := h.repo.PauseNodeInstanceRouting(nodeID, instanceID, time.Now().UnixMilli())
		if err != nil {
			log.Printf("WARN: pause routing for node %d instance %s after traffic limit exceeded: %v", nodeID, instanceID, err)
			return
		}
		if !paused {
			return
		}
		log.Printf("Node %d instance %s traffic limit exceeded, routing paused: %.2f GB / %.2f GB", nodeID, instanceID, float64(totalUsed)/(1024*1024*1024), float64(limitBytes)/(1024*1024*1024))
		go func() {
			if err := h.redeployNodeRuntime(nodeID); err != nil {
				log.Printf("WARN: redeploy node %d after pausing instance %s: %v", nodeID, instanceID, err)
			}
		}()
		h.sendBotNotification(func(bot *telegram.Bot) {
			bot.SendNodeTrafficExceeded(info.Name)
		})
	}
}

// GetForwardConnections 获取指定转发的当前连接数
func (h *Handler) GetForwardConnections(nodeID int64, forwardID int64) int {
	if h.wsServer == nil {
		return 0
	}
	return h.wsServer.GetForwardCurrentConnections(nodeID, forwardID)
}

// GetFloxVersion 获取当前面板版本
func (h *Handler) GetFloxVersion() string {
	return h.floxVersion
}

type loginRequest struct {
	Username  string `json:"username"`
	Password  string `json:"password"`
	CaptchaID string `json:"captchaId"`
}

type captchaVerifyRequest struct {
	ID   string `json:"id"`
	Data string `json:"data"`
}

type nameRequest struct {
	Name string `json:"name"`
}

type configSingleRequest struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type changePasswordRequest struct {
	NewUsername     string `json:"newUsername"`
	CurrentPassword string `json:"currentPassword"`
	NewPassword     string `json:"newPassword"`
	ConfirmPassword string `json:"confirmPassword"`
}

type flowItem struct {
	N string `json:"n"`
	U int64  `json:"u"`
	D int64  `json:"d"`
	I string `json:"i,omitempty"`
}

type flowReportPayload struct {
	ReportID string     `json:"reportId"`
	Items    []flowItem `json:"items"`
}

var flowReportIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)

func newFlowRelayEventID() (string, error) {
	var randomID [32]byte
	if _, err := rand.Read(randomID[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", randomID[:]), nil
}

func parseFlowReportPayload(raw string) (flowReportPayload, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return flowReportPayload{}, false, errors.New("empty flow payload")
	}
	if strings.HasPrefix(trimmed, "[") {
		var items []flowItem
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return flowReportPayload{}, false, errors.New("invalid flow payload")
		}
		return flowReportPayload{Items: items}, false, nil
	}
	var payload flowReportPayload
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return flowReportPayload{}, true, errors.New("invalid flow payload")
	}
	payload.ReportID = strings.TrimSpace(payload.ReportID)
	if len(payload.ReportID) == 0 || len(payload.ReportID) > 128 || !flowReportIDPattern.MatchString(payload.ReportID) {
		return flowReportPayload{}, true, errors.New("invalid reportId")
	}
	if len(payload.Items) == 0 {
		return flowReportPayload{}, true, errors.New("flow items are required")
	}
	return payload, true, nil
}

func (h *Handler) afterFlowCommit(effect func()) {
	if effect == nil {
		return
	}
	if h != nil && h.flowEffects != nil {
		*h.flowEffects = append(*h.flowEffects, effect)
		return
	}
	effect()
}

func (h *Handler) processReportedFlowItem(scope, sourceID, reportID string, itemIndex int, persist func(*Handler) error) (bool, error) {
	if h == nil || h.repo == nil {
		return false, errors.New("invalid flow handler context")
	}
	eventID := ""
	if reportID == "" {
		var err error
		eventID, err = newFlowRelayEventID()
		if err != nil {
			return false, fmt.Errorf("generate flow relay event id: %w", err)
		}
	} else {
		eventID = fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%d", scope, sourceID, reportID, itemIndex))))
	}
	effects := make([]func(), 0, 4)
	processed := false
	var txHandler *Handler
	err := h.repo.WithTransaction(func(txRepo *repo.Repository) error {
		if reportID != "" {
			claimed, err := txRepo.ClaimFlowReportItem(scope, sourceID, reportID, itemIndex)
			if err != nil || !claimed {
				return err
			}
		}
		cloned := *h
		cloned.repo = txRepo
		cloned.flowEffects = &effects
		cloned.flowRelayReportID = eventID
		txHandler = &cloned
		if err := persist(txHandler); err != nil {
			return err
		}
		processed = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if processed {
		txHandler.repo = h.repo
		txHandler.flowEffects = nil
		for _, effect := range effects {
			effect()
		}
	}
	return processed, nil
}

const (
	pngDataURLPrefix          = "data:image/png;base64,"
	maxBrandAssetDataURLBytes = 1024 * 1024
)

func New(repo *repo.Repository, jwtSecret string, floxVersion ...string) *Handler {
	version := ""
	if len(floxVersion) > 0 {
		version = floxVersion[0]
	}
	h := &Handler{
		repo:                     repo,
		jwtSecret:                jwtSecret,
		wsServer:                 ws.NewServer(repo, jwtSecret),
		metrics:                  metrics.NewIngestionService(repo),
		healthCheck:              nil,
		bestExit:                 newBestExitManager(),
		floxVersion:              version,
		captchaTokens:            make(map[string]int64),
		nftablesDomainCache:      make(map[int64]string),
		remoteRuntimeApplied:     make(map[int64]string),
		remoteRuntimeRedeploying: make(map[int64]bool),
		remoteForwardMetrics:     make(map[int64]map[int64]remoteForwardMetric),
		crossBorderTimers:        make(map[string]*time.Timer),
		crossBorderInFlight:      make(map[string]struct{}),
		crossBorderNotifications: make(map[string]crossBorderNotificationState),
	}
	h.healthCheck = health.NewChecker(repo, h.wsServer)
	h.healthCheck.SetOnResult(h.onServiceMonitorResult)
	h.qualityProber = newTunnelQualityProber(h)
	h.wsServer.SetNodeOnlineHook(h.onNodeOnline)
	h.wsServer.SetNodeInstanceOnlineHook(h.onNodeInstanceOnline)
	h.wsServer.SetNodeOfflineHook(h.onNodeOffline)
	h.wsServer.SetNodeInstanceOfflineHook(h.onNodeInstanceOffline)
	h.wsServer.SetNodeMetricHook(func(nodeID int64, info ws.SystemInfo) {
		node, err := h.repo.GetNodeByID(nodeID)
		if err != nil || node == nil || node.Status != 1 {
			return
		}
		metricInfo := metrics.SystemInfo{
			Uptime:                 info.Uptime,
			BytesReceived:          info.BytesReceived,
			BytesTransmitted:       info.BytesTransmitted,
			PeriodBytesReceived:    info.PeriodBytesReceived,
			PeriodBytesTransmitted: info.PeriodBytesTransmitted,
			BaselineRecordedAt:     info.BaselineRecordedAt,
			NextResetAt:            info.NextResetAt,
			RenewalCycle:           info.RenewalCycle,
			CPUUsage:               info.CPUUsage,
			MemoryUsage:            info.MemoryUsage,
			DiskUsage:              info.DiskUsage,
			CPUCores:               info.CPUCores,
			MemTotalBytes:          info.MemTotalBytes,
			DiskTotalBytes:         info.DiskTotalBytes,
			DiskFreeBytes:          info.DiskFreeBytes,
			Load1:                  info.Load1,
			Load5:                  info.Load5,
			Load15:                 info.Load15,
			TCPConns:               info.TCPConns,
			UDPConns:               info.UDPConns,
			NetInSpeed:             info.NetInSpeed,
			NetOutSpeed:            info.NetOutSpeed,
			InstanceID:             info.InstanceID,
		}
		h.metrics.RecordNodeMetric(nodeID, metricInfo)
		h.maybeCheckNodeTraffic(nodeID, info.InstanceID, info.PeriodBytesReceived, info.PeriodBytesTransmitted)
		h.enforceNodeTrafficLimit(nodeID, info.InstanceID, info.PeriodNetInBytes, info.PeriodNetOutBytes)
	})
	h.nodeGroupHandler = NewNodeGroupHandler(repo)
	h.nodeTagHandler = NewNodeTagHandler(repo)
	h.packageGroupHandler = NewPackageGroupHandler(repo)

	cfgMap, _ := repo.GetConfigsByNames([]string{"telegram_bot_token", "telegram_chat_id", "telegram_enabled"})
	botToken := cfgMap["telegram_bot_token"]
	chatID := cfgMap["telegram_chat_id"]
	enabled := cfgMap["telegram_enabled"] == "true"
	h.telegramBot = telegram.New(botToken, chatID, enabled)
	h.telegramBot.SetNotifySwitches(h.loadTelegramNotifySwitches())
	h.telegramBot.SetQueryHandler(h.handleTelegramQuery)

	return h
}

func (h *Handler) WebSocketHandler() http.Handler {
	return h.wsServer
}

func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/user/login", h.login)
	mux.HandleFunc("/api/v1/user/register", h.userRegister)
	mux.HandleFunc("/api/v1/user/list", h.userList)
	mux.HandleFunc("/api/v1/user/create", h.userCreate)
	mux.HandleFunc("/api/v1/user/update", h.userUpdate)
	mux.HandleFunc("/api/v1/user/delete", h.userDelete)
	mux.HandleFunc("/api/v1/user/batch-delete", h.userBatchDelete)
	mux.HandleFunc("/api/v1/user/reset", h.userResetFlow)
	mux.HandleFunc("/api/v1/user/batch-reset", h.userBatchResetFlow)
	mux.HandleFunc("/api/v1/user/quota/reset", h.userQuotaReset)
	mux.HandleFunc("/api/v1/user/quota/history", h.userQuotaHistory)
	mux.HandleFunc("/api/v1/user/quota/history/delete", h.userQuotaHistoryDelete)
	mux.HandleFunc("/api/v1/user/renewal-logs", h.userRenewalLogs)
	mux.HandleFunc("/api/v1/user/renewal-log/delete", h.deleteUserRenewalLog)
	mux.HandleFunc("/api/v1/user/traffic-buy-logs", h.userTrafficBuyLogs)
	mux.HandleFunc("/api/v1/user/traffic-buy-log/delete", h.deleteUserTrafficBuyLog)
	mux.HandleFunc("/api/v1/user/notifications", h.userNotificationList)
	mux.HandleFunc("/api/v1/user/notifications/unread-count", h.userNotificationUnreadCount)
	mux.HandleFunc("/api/v1/user/notifications/state", h.userNotificationState)
	mux.HandleFunc("/api/v1/user/billing-history", h.userBillingHistory)
	mux.HandleFunc("/api/v1/user/admin/billing-history", h.adminUserBillingHistory)
	mux.HandleFunc("/api/v1/user/admin/billing-history/delete", h.adminDeleteUserBillingHistory)
	mux.HandleFunc("/api/v1/user/toggle-auto-renew", h.userToggleAutoRenew)
	mux.HandleFunc("/api/v1/user/toggle-auto-buy-traffic", h.userToggleAutoBuyTraffic)
	mux.HandleFunc("/api/v1/user/update-order", h.userUpdateOrder)
	mux.HandleFunc("/api/v1/user/groups", h.userGroups)
	mux.HandleFunc("/api/v1/config/get", h.getConfigByName)
	mux.HandleFunc("/api/v1/config/list", h.getConfigs)
	mux.HandleFunc("/api/v1/config/update", h.updateConfigs)
	mux.HandleFunc("/api/v1/config/update-single", h.updateSingleConfig)
	mux.HandleFunc("/api/v1/system/version", h.systemVersion)
	mux.HandleFunc("/api/v1/system/check-updates", h.systemCheckUpdates)
	mux.HandleFunc("/api/v1/system/upgrade", h.systemUpgrade)
	mux.HandleFunc("/api/v1/system/upgrade/status", h.systemUpgradeStatus)
	mux.HandleFunc("/api/v1/system/upgrade/acknowledge", h.systemUpgradeAcknowledge)
	mux.HandleFunc("/api/v1/backup/export", h.backupExport)
	mux.HandleFunc("/api/v1/backup/import", h.backupImport)
	mux.HandleFunc("/api/v1/backup/restore", h.backupImport)
	mux.HandleFunc("/api/v1/api/v1/backup/export", h.backupExport)
	mux.HandleFunc("/api/v1/api/v1/backup/import", h.backupImport)
	mux.HandleFunc("/api/v1/api/v1/backup/restore", h.backupImport)
	mux.HandleFunc("/api/v1/captcha/check", h.checkCaptcha)
	mux.HandleFunc("/api/v1/captcha/verify", h.captchaVerify)
	mux.HandleFunc("/api/v1/user/package", h.userPackage)
	mux.HandleFunc("/api/v1/user/my-subscription", h.userMySubscription)
	mux.HandleFunc("/api/v1/user/updatePassword", h.updatePassword)
	mux.HandleFunc("/api/v1/node/list", h.nodeList)
	mux.HandleFunc("/api/v1/node/create", h.nodeCreate)
	mux.HandleFunc("/api/v1/node/update", h.nodeUpdate)
	mux.HandleFunc("/api/v1/node/sdwan/issue-cert", h.nodeIssueSDWANCert)
	mux.HandleFunc("/api/v1/node/sdwan/bootstrap", h.nodeBootstrapSDWAN)
	mux.HandleFunc("/api/v1/node/sdwan/unbootstrap", h.nodeSDWANUnbootstrap)
	mux.HandleFunc("/api/v1/sdwan/status", h.sdwanStatus)
	mux.HandleFunc("/api/v1/sdwan/settings", h.sdwanSettings)
	mux.HandleFunc("/api/v1/sdwan/settings/save", h.sdwanSaveSettings)
	mux.HandleFunc("/api/v1/sdwan/reconcile", h.sdwanReconcile)
	mux.HandleFunc("/api/v1/sdwan/set-lighthouse", h.sdwanSetLighthouse)
	mux.HandleFunc("/api/v1/sdwan/toggle-backup-lighthouse", h.sdwanToggleBackupLighthouse)
	mux.HandleFunc("/api/v1/sdwan/group/list", h.sdwanGroupList)
	mux.HandleFunc("/api/v1/sdwan/group/create", h.sdwanGroupCreate)
	mux.HandleFunc("/api/v1/sdwan/group/update", h.sdwanGroupUpdate)
	mux.HandleFunc("/api/v1/sdwan/group/delete", h.sdwanGroupDelete)
	mux.HandleFunc("/api/v1/sdwan/group/reissue-certs", h.sdwanGroupReissueCerts)
	mux.HandleFunc("/api/v1/node/delete", h.nodeDelete)
	mux.HandleFunc("/api/v1/node/install-domestic", h.nodeInstallDomestic)
	mux.HandleFunc("/api/v1/node/install-overseas", h.nodeInstallOverseas)
	mux.HandleFunc("/api/v1/node/install-alternative", h.nodeInstallAlternative)
	mux.HandleFunc("/api/v1/node/install-offline", h.nodeInstallOffline)
	mux.HandleFunc("/api/v1/node/update-order", h.nodeUpdateOrder)
	mux.HandleFunc("/api/v1/node/instance-order/update", h.nodeInstanceOrderUpdate)
	mux.HandleFunc("/api/v1/node/dismiss-expiry-reminder", h.nodeDismissExpiryReminder)
	mux.HandleFunc("/api/v1/node/refresh-expiry-reminder", h.nodeRefreshExpiryReminder)
	mux.HandleFunc("/api/v1/node/batch-delete", h.nodeBatchDelete)
	mux.HandleFunc("/api/v1/node/check-status", h.nodeCheckStatus)
	mux.HandleFunc("/api/v1/node/upgrade", h.nodeUpgrade)
	mux.HandleFunc("/api/v1/node/batch-upgrade", h.nodeBatchUpgrade)
	mux.HandleFunc("/api/v1/node/releases", h.listReleases)
	mux.HandleFunc("/api/v1/node/batch-reset-traffic", h.nodeBatchResetTraffic)
	mux.HandleFunc("/api/v1/node/reset-total-flow", h.nodeResetTotalFlow)
	mux.HandleFunc("/api/v1/node/pause", h.nodePause)
	mux.HandleFunc("/api/v1/node/resume", h.nodeResume)
	mux.HandleFunc("/api/v1/node/instance-pause", h.nodeInstancePause)
	mux.HandleFunc("/api/v1/node/instance-resume", h.nodeInstanceResume)
	mux.HandleFunc("/api/v1/node/weight", h.nodeWeightUpdate)
	mux.HandleFunc("/api/v1/node/dns-failover/get", h.nodeDNSFailoverGet)
	mux.HandleFunc("/api/v1/node/dns-failover/save", h.nodeDNSFailoverSave)
	mux.HandleFunc("/api/v1/node/dns-failover/sync", h.nodeDNSFailoverSync)
	mux.HandleFunc("/api/v1/node/cross-border/recheck", h.crossBorderRecheck)
	mux.HandleFunc("/api/v1/node/cross-border/correct", h.crossBorderCorrect)
	mux.HandleFunc("/api/v1/dns-failover/global/get", h.dnsFailoverGlobalGet)
	mux.HandleFunc("/api/v1/dns-failover/global/save", h.dnsFailoverGlobalSave)
	mux.HandleFunc("/api/v1/dns-failover/global/reveal", h.dnsFailoverGlobalReveal)
	mux.HandleFunc("/api/v1/node/instance-port/list", h.nodeInstancePortList)
	mux.HandleFunc("/api/v1/node/instance-port/save", h.nodeInstancePortSave)
	mux.HandleFunc("/api/v1/node/instance-port/delete", h.nodeInstancePortDelete)
	mux.HandleFunc("/api/v1/node/info", h.nodeInfo)
	mux.HandleFunc("/api/v1/node/report-ip", h.nodeReportIP)
	mux.HandleFunc("/api/v1/node/install-mimic-deps", h.installMimicDeps)
	mux.HandleFunc("/api/v1/node/mimic-failures", h.mimicFailureList)
	mux.HandleFunc("/api/v1/tunnel/list", h.tunnelList)
	mux.HandleFunc("/api/v1/tunnel/create", h.tunnelCreate)
	mux.HandleFunc("/api/v1/tunnel/get", h.tunnelGet)
	mux.HandleFunc("/api/v1/tunnel/update", h.tunnelUpdate)
	mux.HandleFunc("/api/v1/tunnel/delete", h.tunnelDelete)
	mux.HandleFunc("/api/v1/tunnel/delete-preview", h.tunnelDeletePreview)
	mux.HandleFunc("/api/v1/tunnel/delete-with-forwards", h.tunnelDeleteWithForwards)
	mux.HandleFunc("/api/v1/tunnel/batch-delete-preview", h.tunnelBatchDeletePreview)
	mux.HandleFunc("/api/v1/tunnel/batch-delete-with-forwards", h.tunnelBatchDeleteWithForwards)
	mux.HandleFunc("/api/v1/tunnel/toggle-status", h.tunnelToggleStatus)
	mux.HandleFunc("/api/v1/tunnel/diagnose", h.tunnelDiagnose)
	mux.HandleFunc("/api/v1/tunnel/diagnose/stream", h.tunnelDiagnoseStream)
	mux.HandleFunc("/api/v1/tunnel/update-order", h.tunnelUpdateOrder)
	mux.HandleFunc("/api/v1/tunnel/batch-delete", h.tunnelBatchDelete)
	mux.HandleFunc("/api/v1/tunnel/batch-redeploy", h.tunnelBatchRedeploy)
	mux.HandleFunc("/api/v1/tunnel/user/assign", h.userTunnelAssign)
	mux.HandleFunc("/api/v1/tunnel/user/batch-assign", h.userTunnelBatchAssign)
	mux.HandleFunc("/api/v1/tunnel/user/remove", h.userTunnelRemove)
	mux.HandleFunc("/api/v1/tunnel/user/update", h.userTunnelUpdate)
	mux.HandleFunc("/api/v1/tunnel/user/batch-update-status", h.userTunnelBatchUpdateStatus)
	mux.HandleFunc("/api/v1/forward/list", h.forwardList)
	mux.HandleFunc("/api/v1/forward/create", h.forwardCreate)
	mux.HandleFunc("/api/v1/forward/update", h.forwardUpdate)
	mux.HandleFunc("/api/v1/forward/delete", h.forwardDelete)
	mux.HandleFunc("/api/v1/forward/force-delete", h.forwardForceDelete)
	mux.HandleFunc("/api/v1/forward/pause", h.forwardPause)
	mux.HandleFunc("/api/v1/forward/resume", h.forwardResume)
	mux.HandleFunc("/api/v1/forward/diagnose", h.forwardDiagnose)
	mux.HandleFunc("/api/v1/forward/diagnose/stream", h.forwardDiagnoseStream)
	mux.HandleFunc("/api/v1/forward/update-order", h.forwardUpdateOrder)
	mux.HandleFunc("/api/v1/forward/batch-delete", h.forwardBatchDelete)
	mux.HandleFunc("/api/v1/forward/batch-pause", h.forwardBatchPause)
	mux.HandleFunc("/api/v1/forward/batch-resume", h.forwardBatchResume)
	mux.HandleFunc("/api/v1/forward/batch-redeploy", h.forwardBatchRedeploy)
	mux.HandleFunc("/api/v1/forward/batch-change-tunnel", h.forwardBatchChangeTunnel)
	mux.HandleFunc("/api/v1/forward/batch-change-mode", h.forwardBatchChangeMode)
	mux.HandleFunc("/api/v1/forward/batch-reset-traffic", h.forwardBatchResetTraffic)
	mux.HandleFunc("/api/v1/forward/traffic-reset-logs", h.forwardTrafficResetLogs)
	mux.HandleFunc("/api/v1/forward/delete-audit", h.forwardDeleteAuditLogs)
	mux.HandleFunc("/api/v1/forward/traffic-reset-log/delete", h.deleteForwardTrafficResetLog)
	mux.HandleFunc("/api/v1/forward/mimic/generate-keys", h.mimicGenerateKeys)
	mux.HandleFunc("/api/v1/node/record-offline-log", h.nodeRecordOfflineLog)
	mux.HandleFunc("/api/v1/node/traffic-reset-logs", h.nodeTrafficResetLogs)
	mux.HandleFunc("/api/v1/node/traffic-reset-log/delete", h.deleteNodeTrafficResetLog)
	mux.HandleFunc("/api/v1/traffic-history/list", h.trafficHistoryList)
	mux.HandleFunc("/api/v1/traffic-history/delete", h.trafficHistoryDelete)

	mux.HandleFunc("/api/v1/speed-limit/list", h.speedLimitList)
	mux.HandleFunc("/api/v1/speed-limit/create", h.speedLimitCreate)
	mux.HandleFunc("/api/v1/speed-limit/update", h.speedLimitUpdate)
	mux.HandleFunc("/api/v1/speed-limit/delete", h.speedLimitDelete)
	mux.HandleFunc("/api/v1/tunnel/user/tunnel", h.userTunnelVisibleList)
	mux.HandleFunc("/api/v1/tunnel/user/list", h.userTunnelList)
	mux.HandleFunc("/api/v1/group/tunnel/list", h.tunnelGroupList)
	mux.HandleFunc("/api/v1/group/tunnel/create", h.groupTunnelCreate)
	mux.HandleFunc("/api/v1/group/tunnel/update", h.groupTunnelUpdate)
	mux.HandleFunc("/api/v1/group/tunnel/delete", h.groupTunnelDelete)
	mux.HandleFunc("/api/v1/group/tunnel/assign", h.groupTunnelAssign)
	// Tunnel Group Management for Tunnel Page (New)
	mux.HandleFunc("/api/v1/tunnel-group-new/list", h.tunnelGroupNewList)
	mux.HandleFunc("/api/v1/tunnel-group-new/create", h.tunnelGroupNewCreate)
	mux.HandleFunc("/api/v1/tunnel-group-new/update", h.tunnelGroupNewUpdate)
	mux.HandleFunc("/api/v1/tunnel-group-new/delete", h.tunnelGroupNewDelete)
	mux.HandleFunc("/api/v1/tunnel-group-new/assign", h.tunnelGroupNewAssign)
	mux.HandleFunc("/api/v1/tunnel-group-new/assign-single", h.tunnelGroupAssignSingle)
	// Tunnel Group Management for Tunnel Page
	mux.HandleFunc("/api/v1/tunnel-group/list", h.tunnelGroupListNew)
	mux.HandleFunc("/api/v1/tunnel-group/create", h.createTunnelGroupNew)
	mux.HandleFunc("/api/v1/tunnel-group/update", h.updateTunnelGroupNew)
	mux.HandleFunc("/api/v1/tunnel-group/delete", h.deleteTunnelGroupNew)
	mux.HandleFunc("/api/v1/tunnel-group/assign", h.assignTunnelToGroupNew)
	// Tunnel List Grouping (display only, independent from tunnel_group)
	mux.HandleFunc("/api/v1/tunnel-list/list", h.tunnelListHandler)
	mux.HandleFunc("/api/v1/tunnel-list/create", h.tunnelListCreate)
	mux.HandleFunc("/api/v1/tunnel-list/update", h.tunnelListUpdate)
	mux.HandleFunc("/api/v1/tunnel-list/delete", h.tunnelListDelete)
	mux.HandleFunc("/api/v1/tunnel-list/assign", h.tunnelListAssign)
	mux.HandleFunc("/api/v1/tunnel-list/order", h.tunnelListOrder)
	mux.HandleFunc("/api/v1/tunnel-list/tunnel-order", h.tunnelListTunnelOrder)
	mux.HandleFunc("/api/v1/group/user/list", h.userGroupList)
	mux.HandleFunc("/api/v1/group/user/create", h.groupUserCreate)
	mux.HandleFunc("/api/v1/group/user/update", h.groupUserUpdate)
	mux.HandleFunc("/api/v1/group/user/delete", h.groupUserDelete)
	mux.HandleFunc("/api/v1/group/user/assign", h.groupUserAssign)
	mux.HandleFunc("/api/v1/group/permission/list", h.groupPermissionList)
	mux.HandleFunc("/api/v1/group/permission/assign", h.groupPermissionAssign)
	mux.HandleFunc("/api/v1/group/permission/remove", h.groupPermissionRemove)
	mux.HandleFunc("/api/v1/open_api/sub_store", h.openAPISubStore)
	mux.HandleFunc("/api/v1/federation/share/list", h.federationShareList)
	mux.HandleFunc("/api/v1/federation/share/create", h.federationShareCreate)
	mux.HandleFunc("/api/v1/federation/share/update", h.federationShareUpdate)
	mux.HandleFunc("/api/v1/federation/share/delete", h.federationShareDelete)
	mux.HandleFunc("/api/v1/federation/share/reset-flow", h.federationShareResetFlow)
	mux.HandleFunc("/api/v1/federation/share/traffic-reset-logs", h.federationShareTrafficResetLogs)
	mux.HandleFunc("/api/v1/federation/share/traffic-reset-log/delete", h.deletePeerShareTrafficResetLog)
	mux.HandleFunc("/api/v1/federation/share/update-status", h.federationShareUpdateStatus)
	mux.HandleFunc("/api/v1/federation/share/notify", h.federationShareNotify)
	mux.HandleFunc("/api/v1/federation/share/notify-list", h.federationShareNotifyList)
	mux.HandleFunc("/api/v1/federation/share/notify-dismiss", h.federationShareNotifyDismiss)
	mux.HandleFunc("/api/v1/federation/share/remote-usage/list", h.federationRemoteUsageList)
	mux.HandleFunc("/api/v1/federation/connect", h.authPeer(h.federationConnect))
	mux.HandleFunc("/api/v1/federation/events", h.authPeer(h.federationEvents))
	mux.HandleFunc("/api/v1/federation/tunnel/create", h.authPeer(h.federationTunnelCreate))
	mux.HandleFunc("/api/v1/federation/runtime/reserve-port", h.authPeer(h.federationRuntimeReservePort))
	mux.HandleFunc("/api/v1/federation/runtime/apply-role", h.authPeer(h.federationRuntimeApplyRole))
	mux.HandleFunc("/api/v1/federation/runtime/release-role", h.authPeer(h.federationRuntimeReleaseRole))
	mux.HandleFunc("/api/v1/federation/runtime/diagnose", h.authPeer(h.federationRuntimeDiagnose))
	mux.HandleFunc("/api/v1/federation/runtime/service-status", h.authPeer(h.federationRuntimeServiceStatus))
	mux.HandleFunc("/api/v1/federation/runtime/authoritative-flow", h.authPeer(h.federationRuntimeAuthoritativeFlow))
	mux.HandleFunc("/api/v1/federation/runtime/reset-flow", h.federationRuntimeResetFlow)
	mux.HandleFunc("/api/v1/federation/runtime/command", h.authPeer(h.federationRuntimeCommand))
	mux.HandleFunc("/api/v1/federation/node/import", h.nodeImport)
	mux.HandleFunc("/api/v1/announcement/get", h.getAnnouncement)
	mux.HandleFunc("/api/v1/announcement/update", h.updateAnnouncement)
	mux.HandleFunc("/api/v1/license/info", h.licenseInfo)
	mux.HandleFunc("/api/v1/license/config", h.licenseConfig)
	mux.HandleFunc("/api/v1/license/transfer", h.licenseTransfer)
	mux.HandleFunc("/api/v1/telegram/test", h.telegramTest)

	mux.HandleFunc("/api/v1/monitor/access", h.monitorAccessHandler)
	mux.HandleFunc("/api/v1/monitor/public/nodes", h.monitorPublicNodeListHandler)
	mux.HandleFunc("/api/v1/monitor/public/nodes/metrics", h.monitorPublicNodeMetricsHandler)
	mux.HandleFunc("/api/v1/monitor/public/node-instance-groups", h.monitorPublicNodeInstanceGroupsHandler)
	mux.HandleFunc("/api/v1/monitor/nodes/", h.monitorNodeMetricsHandler)
	mux.HandleFunc("/api/v1/monitor/nodes", h.monitorNodeListHandler)
	mux.HandleFunc("/api/v1/monitor/tunnels", h.monitorTunnelListHandler)
	mux.HandleFunc("/api/v1/monitor/node-instance-groups", h.monitorNodeInstanceGroupsHandler)
	mux.HandleFunc("/api/v1/monitor/tunnels/quality", h.monitorTunnelQualityHandler)
	mux.HandleFunc("/api/v1/monitor/tunnels/", h.monitorTunnelMetrics)
	mux.HandleFunc("/api/v1/monitor/services", h.monitorServiceListHandler)
	mux.HandleFunc("/api/v1/monitor/services/create", h.monitorServiceCreate)
	mux.HandleFunc("/api/v1/monitor/services/update", h.monitorServiceUpdate)
	mux.HandleFunc("/api/v1/monitor/services/delete", h.monitorServiceDelete)
	mux.HandleFunc("/api/v1/monitor/services/run", h.monitorServiceRun)
	mux.HandleFunc("/api/v1/monitor/services/latest-results", h.monitorServiceLatestResultsHandler)
	mux.HandleFunc("/api/v1/monitor/services/limits", h.monitorServiceLimitsHandler)
	mux.HandleFunc("/api/v1/monitor/services/", h.monitorServiceResultsHandler)
	mux.HandleFunc("/api/v1/monitor/permission/list", h.monitorPermissionList)
	mux.HandleFunc("/api/v1/monitor/permission/assign", h.monitorPermissionAssign)
	mux.HandleFunc("/api/v1/monitor/permission/remove", h.monitorPermissionRemove)
	mux.HandleFunc("/api/v1/monitor/permission/batch-assign", h.monitorPermissionBatchAssign)
	mux.HandleFunc("/api/v1/monitor/permission/batch-remove", h.monitorPermissionBatchRemove)

	// Node group and tag management
	mux.HandleFunc("/api/v1/node-group/list", h.nodeGroupHandler.list)
	mux.HandleFunc("/api/v1/node-group/create", h.nodeGroupHandler.create)
	mux.HandleFunc("/api/v1/node-group/update", h.nodeGroupHandler.update)
	mux.HandleFunc("/api/v1/node-group/delete", h.nodeGroupHandler.delete)
	mux.HandleFunc("/api/v1/node-group/assign", h.nodeGroupHandler.assign)
	mux.HandleFunc("/api/v1/node-tag/list", h.nodeTagHandler.list)
	mux.HandleFunc("/api/v1/node-tag/create", h.nodeTagHandler.create)
	mux.HandleFunc("/api/v1/node-tag/update", h.nodeTagHandler.update)
	mux.HandleFunc("/api/v1/node-tag/delete", h.nodeTagHandler.delete)
	mux.HandleFunc("/api/v1/node-tag/assign", h.nodeTagHandler.assign)

	// Package group management
	mux.HandleFunc("/api/v1/package-group/list", h.packageGroupHandler.list)
	mux.HandleFunc("/api/v1/package-group/create", h.packageGroupHandler.create)
	mux.HandleFunc("/api/v1/package-group/update", h.packageGroupHandler.update)
	mux.HandleFunc("/api/v1/package-group/delete", h.packageGroupHandler.delete)
	mux.HandleFunc("/api/v1/package-group/assign", h.packageGroupHandler.assign)

	// Package (套餐)
	mux.HandleFunc("/api/v1/package/list", h.listPackages)
	mux.HandleFunc("/api/v1/package/create", h.createPackage)
	mux.HandleFunc("/api/v1/package/update", h.updatePackage)
	mux.HandleFunc("/api/v1/package/delete", h.deletePackage)
	mux.HandleFunc("/api/v1/package/detail", h.getPackageDetail)
	mux.HandleFunc("/api/v1/package/order/create", h.createPackageOrder)
	mux.HandleFunc("/api/v1/package/assign", h.assignPackageToUser)
	mux.HandleFunc("/api/v1/package/store-status", h.getStoreStatus)
	mux.HandleFunc("/api/v1/package/store-status/save", h.setStoreStatus)
	mux.HandleFunc("/api/v1/package/toggle-auto-buy-traffic", h.togglePackageAutoBuyTraffic)
	mux.HandleFunc("/api/v1/package/auto-buy-traffic/list", h.listAutoBuyTrafficPackages)

	mux.HandleFunc("/api/v1/order/create", h.createOrder)
	mux.HandleFunc("/api/v1/order/list", h.listOrders)
	mux.HandleFunc("/api/v1/order/admin/list", h.listAllOrders)
	mux.HandleFunc("/api/v1/order/cancel", h.cancelOrder)
	mux.HandleFunc("/api/v1/order/status", h.getOrderStatus)
	mux.HandleFunc("/api/v1/order/admin/delete", h.adminDeleteOrder)
	mux.HandleFunc("/api/v1/order/admin/update", h.adminUpdateOrder)
	mux.HandleFunc("/api/v1/order/admin/refund", h.adminRefundOrder)
	mux.HandleFunc("/api/v1/order/admin/complete", h.adminCompleteOrder)
	mux.HandleFunc("/api/v1/order/admin/batch-complete", h.adminBatchCompleteOrders)
	mux.HandleFunc("/api/v1/order/admin/batch-refund", h.adminBatchRefundOrders)
	mux.HandleFunc("/api/v1/order/admin/batch-delete", h.adminBatchDeleteOrders)

	mux.HandleFunc("/api/v1/payment/pay", h.payOrder)
	mux.HandleFunc("/api/v1/payment/callback/yipay", h.yipayCallback)
	mux.HandleFunc("/api/v1/payment/callback/usdt", h.usdtCallback)
	mux.HandleFunc("/api/v1/payment/stats", h.paymentStats)
	mux.HandleFunc("/api/v1/payment/config", h.getPaymentConfigs)
	mux.HandleFunc("/api/v1/payment/config/save", h.savePaymentConfig)
	mux.HandleFunc("/api/v1/payment/config/admin/list", h.listAllPaymentConfigs)
	mux.HandleFunc("/api/v1/payment/config/delete", h.deletePaymentConfig)

	// Billing
	mux.HandleFunc("/api/v1/billing/redeem/create", h.createRedeemCodes)
	mux.HandleFunc("/api/v1/billing/redeem/list", h.listRedeemCodes)
	mux.HandleFunc("/api/v1/billing/redeem/delete", h.deleteRedeemCode)
	mux.HandleFunc("/api/v1/billing/discount/create", h.createDiscountCode)
	mux.HandleFunc("/api/v1/billing/discount/list", h.listDiscountCodes)
	mux.HandleFunc("/api/v1/billing/discount/delete", h.deleteDiscountCode)
	mux.HandleFunc("/api/v1/billing/balance-log/list", h.listBalanceLogs)
	mux.HandleFunc("/api/v1/billing/balance-log/delete", h.adminDeleteBalanceLog)
	mux.HandleFunc("/api/v1/billing/balance-log/batch-delete", h.adminBatchDeleteBalanceLogs)
	mux.HandleFunc("/api/v1/billing/balance-log/cleanup", h.adminCleanupBalanceLogs)
	mux.HandleFunc("/api/v1/billing/feature-status", h.getBillingFeatureStatus)
	mux.HandleFunc("/api/v1/billing/feature-status/save", h.setBillingFeatureStatus)

	mux.HandleFunc("/flow/test", h.flowTest)
	mux.HandleFunc("/flow/config", h.flowConfig)
	mux.HandleFunc("/flow/upload", h.flowUpload)
	mux.HandleFunc("/flow/relay", h.flowRelay)
	mux.HandleFunc("/error", h.errorPage)

	h.registerRouteExtensions(mux)
}

func (h *Handler) login(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req loginRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.Err(500, "请求参数错误"))
		return
	}

	if strings.TrimSpace(req.Username) == "" {
		response.WriteJSON(w, response.Err(500, "用户名不能为空"))
		return
	}
	if strings.TrimSpace(req.Password) == "" {
		response.WriteJSON(w, response.Err(500, "密码不能为空"))
		return
	}

	captchaEnabled, err := h.captchaEnabled()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if captchaEnabled && !h.apiClientCaptchaBypassEnabled(r) {
		captchaID := strings.TrimSpace(req.CaptchaID)
		if captchaID == "" {
			response.WriteJSON(w, response.ErrDefault("验证码校验失败"))
			return
		}

		if !h.consumeCaptchaToken(captchaID) {
			secretCfg, err := h.repo.GetConfigByName("cloudflare_secret_key")
			if err != nil || secretCfg == nil || strings.TrimSpace(secretCfg.Value) == "" {
				response.WriteJSON(w, response.ErrDefault("验证码校验失败"))
				return
			}

			if !h.verifyCloudflareTurnstile(captchaID, strings.TrimSpace(secretCfg.Value)) {
				response.WriteJSON(w, response.ErrDefault("验证码校验失败"))
				return
			}
		}
	}

	user, err := h.repo.GetUserByUsername(req.Username)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if user == nil {
		response.WriteJSON(w, response.ErrDefault("账号或密码错误"))
		return
	}
	if user.Pwd != security.MD5(req.Password) {
		response.WriteJSON(w, response.ErrDefault("账号或密码错误"))
		return
	}
	if user.Status == 0 {
		response.WriteJSON(w, response.ErrDefault("账号被停用"))
		return
	}

	nowMillis := time.Now().UnixMilli()
	restricted := false
	if user.ExpTime > 0 && user.ExpTime < nowMillis {
		restricted = true
	}

	token, err := auth.GenerateToken(user.ID, user.User, user.RoleID, h.jwtSecret)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	isDefaultAdmin := false
	if user.User == "admin" {
		initPwdCfg, _ := h.repo.GetConfigByName("initial_admin_password")
		if initPwdCfg != nil && initPwdCfg.Value == req.Password {
			isDefaultAdmin = true
		}
	}
	response.WriteJSON(w, response.OK(map[string]interface{}{
		"token":          token,
		"name":           user.User,
		"role_id":        user.RoleID,
		"restricted":     restricted,
		"isDefaultAdmin": isDefaultAdmin,
	}))
}

func (h *Handler) getConfigByName(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req nameRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("配置名称不能为空"))
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		response.WriteJSON(w, response.ErrDefault("配置名称不能为空"))
		return
	}

	cfg, err := h.repo.GetConfigByName(req.Name)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if cfg == nil {
		response.WriteJSON(w, response.ErrDefault("配置不存在"))
		return
	}

	response.WriteJSON(w, response.OK(cfg))
}

func (h *Handler) getConfigs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	cfgMap, err := h.repo.ListConfigs()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	response.WriteJSON(w, response.OK(cfgMap))
}

func (h *Handler) userList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		Current int    `json:"current"`
		Size    int    `json:"size"`
		Keyword string `json:"keyword"`
	}
	if err := decodeJSON(r.Body, &req); err != nil && err != io.EOF {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}

	users, err := h.repo.ListUsers()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	keyword := strings.ToLower(strings.TrimSpace(req.Keyword))
	if keyword != "" {
		filtered := make([]map[string]interface{}, 0, len(users))
		for _, item := range users {
			username := strings.ToLower(strings.TrimSpace(fmt.Sprint(item["user"])))
			displayName := strings.ToLower(strings.TrimSpace(fmt.Sprint(item["name"])))
			if strings.Contains(username, keyword) || strings.Contains(displayName, keyword) {
				filtered = append(filtered, item)
			}
		}
		users = filtered
	}

	response.WriteJSON(w, response.OK(users))
}

func (h *Handler) nodeList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		GroupID *int64 `json:"groupId"`
		TagID   *int64 `json:"tagId"`
	}

	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}

	opts := &repo.ListNodesOptions{
		GroupID: req.GroupID,
		TagID:   req.TagID,
	}

	items, err := h.repo.ListNodes(opts)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	// 根据 WebSocket 连接状态动态修正节点在线状态
	if h.wsServer != nil {
		for _, item := range items {
			if nodeID, ok := item["id"].(int64); ok {
				if h.wsServer.IsNodeConnected(nodeID) {
					item["status"] = 1
				}
			}
		}
	}
	h.syncRemoteNodeStatuses(items)

	if userID, roleID, err := userRoleFromRequest(r); err == nil && roleID != 0 {
		allowed, permissionErr := h.canUserCreateManualTunnel(userID, roleID)
		if permissionErr != nil {
			response.WriteJSON(w, response.Err(-2, permissionErr.Error()))
			return
		}
		if !allowed {
			response.WriteJSON(w, response.OK([]map[string]interface{}{}))
			return
		}
		safeItems := make([]map[string]interface{}, 0, len(items))
		for _, item := range items {
			safeItems = append(safeItems, map[string]interface{}{
				"id":           item["id"],
				"name":         item["name"],
				"remark":       item["remark"],
				"status":       item["status"],
				"isRemote":     item["isRemote"],
				"groupId":      item["groupId"],
				"trafficRatio": item["trafficRatio"],
				"serverIp":     item["serverIp"],
				"serverIpV4":   item["serverIpV4"],
				"serverIpV6":   item["serverIpV6"],
				"extraIPs":     item["extraIPs"],
			})
		}
		response.WriteJSON(w, response.OK(safeItems))
		return
	}

	response.WriteJSON(w, response.OK(items))
}

// mimicFailureList 返回所有 Mimic 安装失败的节点
func (h *Handler) mimicFailureList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	nodes, err := h.repo.ListNodesWithMimicFailures()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	// 转换为前端需要的格式
	type mimicFailure struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		ServerIP  string `json:"serverIp"`
		Status    string `json:"status"`
		Error     string `json:"error"`
		UpdatedAt int64  `json:"updatedAt"`
	}

	failures := make([]mimicFailure, 0, len(nodes))
	for _, n := range nodes {
		failures = append(failures, mimicFailure{
			ID:        n.ID,
			Name:      n.Name,
			ServerIP:  n.ServerIP,
			Status:    n.MimicStatus,
			Error:     n.MimicError,
			UpdatedAt: n.MimicUpdatedAt,
		})
	}

	response.WriteJSON(w, response.OK(failures))
}

// installMimicDeps 触发指定节点（或全部）安装 Mimic 依赖
func (h *Handler) installMimicDeps(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		IDs     []int64 `json:"ids"`
		Targets []struct {
			NodeID     int64  `json:"nodeId"`
			InstanceID string `json:"instanceId"`
		} `json:"targets"`
	}
	json.NewDecoder(r.Body).Decode(&req)

	nodes, err := h.repo.ListNodes(nil)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	type result struct {
		NodeID     int64  `json:"nodeId"`
		NodeName   string `json:"nodeName"`
		InstanceID string `json:"instanceId,omitempty"`
		Success    bool   `json:"success"`
		Message    string `json:"message"`
	}

	results := make([]result, 0, len(nodes))
	var mu sync.Mutex
	var wg sync.WaitGroup

	for _, nodeMap := range nodes {
		nodeID := asInt64(nodeMap["id"], 0)
		nodeName := asString(nodeMap["name"])

		// 如果指定了 ids，只处理选中的节点
		if len(req.IDs) > 0 {
			found := false
			for _, id := range req.IDs {
				if id == nodeID {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		instanceID := ""
		for _, target := range req.Targets {
			if target.NodeID == nodeID {
				instanceID = strings.TrimSpace(target.InstanceID)
				break
			}
		}
		if len(req.Targets) > 0 && instanceID == "" {
			continue
		}

		wg.Add(1)
		go func(nid int64, nname, iid string) {
			defer wg.Done()
			var cmdErr error
			if iid != "" {
				_, cmdErr = h.sendNodeCommandToInstanceWithTimeout(nid, iid, "InstallMimicDeps", nil, 5*time.Minute, true, false)
			} else {
				_, cmdErr = h.sendNodeCommandWithTimeout(nid, "InstallMimicDeps", nil, 5*time.Minute, true, false)
			}
			mu.Lock()
			defer mu.Unlock()
			if cmdErr != nil {
				fmt.Printf("[mimic] install deps failed on node %d (%s): %v\n", nid, nname, cmdErr)
				results = append(results, result{
					NodeID: nid, NodeName: nname, InstanceID: iid,
					Success: false, Message: cmdErr.Error(),
				})
			} else {
				fmt.Printf("[mimic] install deps succeeded on node %d (%s)\n", nid, nname)
				results = append(results, result{
					NodeID: nid, NodeName: nname, InstanceID: iid,
					Success: true, Message: "OK",
				})
			}
		}(nodeID, nodeName, instanceID)
	}
	wg.Wait()

	response.WriteJSON(w, response.OK(results))
}

func (h *Handler) tunnelList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	items, err := h.repo.ListTunnels()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	h.attachBestExitStatesOrLog(items)
	response.WriteJSON(w, response.OK(items))
}

func (h *Handler) forwardList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		Current int `json:"current"`
		Size    int `json:"size"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		req.Current = 1
		req.Size = 0
	}
	if req.Current < 1 {
		req.Current = 1
	}
	if req.Size < 1 {
		req.Size = 0
	}

	userID, roleID, err := userRoleFromRequest(r)
	if err != nil {
		response.WriteJSON(w, response.Err(401, "无效的token或token已过期"))
		return
	}

	var items []map[string]interface{}
	var total int64
	if req.Size > 0 {
		items, err = h.repo.ListForwardsPage(req.Current, req.Size)
		if err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
		total, err = h.repo.CountForwards()
		if err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
		if roleID != 0 {
			filtered := make([]map[string]interface{}, 0, len(items))
			for _, item := range items {
				if asInt64(item["userId"], 0) == userID {
					filtered = append(filtered, item)
				}
			}
			items = filtered
		}
	} else {
		items, err = h.repo.ListForwards()
		if err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
		if roleID != 0 {
			filtered := make([]map[string]interface{}, 0, len(items))
			for _, item := range items {
				if asInt64(item["userId"], 0) == userID {
					filtered = append(filtered, item)
				}
			}
			items = filtered
		}
		total = int64(len(items))
	}

	// 补充当前连接数和实时带宽
	refreshedRemoteNodes := make(map[int64]struct{})
	for i := range items {
		forwardID := asInt64(items[i]["id"], 0)
		status := asInt(items[i]["status"], 1)
		if forwardID > 0 {
			// 暂停状态的转发不展示实时指标
			if status != 1 {
				items[i]["currentConnections"] = 0
				items[i]["inSpeed"] = 0
				items[i]["outSpeed"] = 0
				continue
			}
			tunnelID := asInt64(items[i]["tunnelId"], 0)
			entryNodeIDs, err := h.tunnelEntryNodeIDs(tunnelID)
			if err != nil || len(entryNodeIDs) == 0 {
				items[i]["currentConnections"] = 0
				items[i]["inSpeed"] = 0
				items[i]["outSpeed"] = 0
				continue
			}
			connections := 0
			var inSpeed, outSpeed uint64
			if metric := h.wsServer.GetForwardMetric(forwardID); metric != nil {
				inSpeed += metric.InSpeed
				outSpeed += metric.OutSpeed
			}
			seenEntryNodes := make(map[int64]struct{}, len(entryNodeIDs))
			for _, nodeID := range entryNodeIDs {
				if _, seen := seenEntryNodes[nodeID]; seen {
					continue
				}
				seenEntryNodes[nodeID] = struct{}{}
				isRemote, _, _, remoteErr := h.repo.GetNodeRemoteFields(nodeID)
				if remoteErr != nil || isRemote != 1 {
					connections += h.GetForwardConnections(nodeID, forwardID)
					continue
				}
				metric, ok := h.getRemoteForwardMetric(nodeID, forwardID)
				if !ok {
					if _, refreshed := refreshedRemoteNodes[nodeID]; !refreshed {
						h.refreshRemoteForwardMetrics(nodeID)
						refreshedRemoteNodes[nodeID] = struct{}{}
					}
					metric, ok = h.getRemoteForwardMetric(nodeID, forwardID)
				}
				if ok {
					connections += metric.Connections
					inSpeed += metric.InSpeed
					outSpeed += metric.OutSpeed
				}
			}
			items[i]["currentConnections"] = connections
			items[i]["inSpeed"] = inSpeed
			items[i]["outSpeed"] = outSpeed
		}
	}

	response.WriteJSON(w, response.OK(map[string]interface{}{
		"items": items,
		"total": total,
	}))
}

func (h *Handler) speedLimitList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	items, err := h.repo.ListSpeedLimits()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	response.WriteJSON(w, response.OK(items))
}

func (h *Handler) openAPISubStore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	if h == nil || h.repo == nil {
		response.WriteJSON(w, response.Err(-2, "database unavailable"))
		return
	}

	username := strings.TrimSpace(r.URL.Query().Get("user"))
	password := strings.TrimSpace(r.URL.Query().Get("pwd"))
	tunnel := strings.TrimSpace(r.URL.Query().Get("tunnel"))
	if tunnel == "" {
		tunnel = "-1"
	}

	if username == "" {
		response.WriteJSON(w, response.ErrDefault("用户不能为空"))
		return
	}
	if password == "" {
		response.WriteJSON(w, response.ErrDefault("密码不能为空"))
		return
	}

	user, err := h.repo.GetUserByUsername(username)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if user == nil || user.Pwd != security.MD5(password) {
		response.WriteJSON(w, response.ErrDefault("鉴权失败"))
		return
	}

	const giga = int64(1024 * 1024 * 1024)
	headerValue := ""

	if tunnel == "-1" {
		headerValue = buildSubscriptionHeader(user.OutFlow, user.InFlow, user.Flow*giga, user.ExpTime/1000)
	} else {
		tunnelID, parseErr := strconv.ParseInt(tunnel, 10, 64)
		if parseErr != nil || tunnelID <= 0 {
			response.WriteJSON(w, response.ErrDefault("隧道不存在"))
			return
		}

		ut, err := h.repo.GetUserTunnelByID(tunnelID)
		if err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
		if ut == nil {
			response.WriteJSON(w, response.ErrDefault("隧道不存在"))
			return
		}
		if ut.UserID != user.ID {
			response.WriteJSON(w, response.ErrDefault("隧道不存在"))
			return
		}

		headerValue = buildSubscriptionHeader(ut.OutFlow, ut.InFlow, ut.Flow*giga, ut.ExpTime/1000)
	}

	w.Header().Set("subscription-userinfo", headerValue)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(headerValue))
}

func (h *Handler) errorPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=UTF-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte("<!DOCTYPE html><html lang='zh-CN'><head><meta charset='UTF-8'><meta name='viewport' content='width=device-width, initial-scale=1.0'><title>错误 404</title></head><body><div style='min-height:100vh;display:flex;align-items:center;justify-content:center;flex-direction:column;font-family:-apple-system,BlinkMacSystemFont,Segoe UI,Arial,sans-serif;'><div style='font-size:6rem;color:#333;font-weight:300;'>404</div><div style='font-size:1.2rem;color:#666;'>你推开了后端的大门，却发现里面只有寂寞。</div></div></body></html>"))
}

func buildSubscriptionHeader(upload, download, total, expire int64) string {
	return fmt.Sprintf("upload=%d; download=%d; total=%d; expire=%d", download, upload, total, expire)
}

func (h *Handler) userTunnelVisibleList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	userID, roleID, err := userRoleFromRequest(r)
	if err != nil {
		response.WriteJSON(w, response.Err(401, "无效的token或token已过期"))
		return
	}

	items := make([]map[string]interface{}, 0)
	if roleID == 0 {
		items, err = h.repo.ListEnabledTunnelSummaries()
	} else {
		items, err = h.repo.ListUserAccessibleTunnels(userID)
	}
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	response.WriteJSON(w, response.OK(items))
}

func (h *Handler) userTunnelList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		UserID int64 `json:"userId"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}
	if req.UserID <= 0 {
		response.WriteJSON(w, response.OK([]interface{}{}))
		return
	}

	tunnels, err := h.repo.GetUserPackageTunnels(req.UserID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	out := make([]map[string]interface{}, 0, len(tunnels))
	for _, t := range tunnels {
		item := map[string]interface{}{
			"id":                t.ID,
			"userId":            t.UserID,
			"tunnelId":          t.TunnelID,
			"tunnelName":        t.TunnelName,
			"status":            t.Status,
			"flow":              t.Flow,
			"num":               t.Num,
			"expTime":           t.ExpTime,
			"flowResetTime":     t.FlowResetTime,
			"inFlow":            t.InFlow,
			"outFlow":           t.OutFlow,
			"tunnelFlow":        t.TunnelFlow,
			"trafficRatio":      t.TunnelTrafficRatio,
			"speedId":           nil,
			"speedLimitName":    nil,
			"ceilingSpeed":      nil,
			"forwardSpeedLimit": nil,
		}
		if t.SpeedID.Valid {
			item["speedId"] = t.SpeedID.Int64
		}
		if t.SpeedLimit.Valid {
			item["speedLimitName"] = t.SpeedLimit.String
		}
		if t.CeilingSpeed.Valid {
			item["ceilingSpeed"] = t.CeilingSpeed.Int64
		}
		if t.ForwardSpeedLimit.Valid {
			item["forwardSpeedLimit"] = t.ForwardSpeedLimit.Int64
		}
		out = append(out, item)
	}
	response.WriteJSON(w, response.OK(out))
}

func (h *Handler) tunnelGroupList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	items, err := h.repo.ListTunnelGroups()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	response.WriteJSON(w, response.OK(items))
}

func (h *Handler) userGroupList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	items, err := h.repo.ListUserGroups()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	response.WriteJSON(w, response.OK(items))
}

func (h *Handler) groupPermissionList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	items, err := h.repo.ListGroupPermissions()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	response.WriteJSON(w, response.OK(items))
}

func (h *Handler) checkCaptcha(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	enabled, err := h.captchaEnabled()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if enabled {
		response.WriteJSON(w, response.OK(1))
		return
	}
	response.WriteJSON(w, response.OK(0))
}

func (h *Handler) captchaVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req captchaVerifyRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		h.writeCaptchaVerifyResult(w, false, "")
		return
	}
	id := strings.TrimSpace(req.ID)
	data := strings.TrimSpace(req.Data)
	if id == "" || data == "" {
		h.writeCaptchaVerifyResult(w, false, "")
		return
	}

	verified := false
	secretCfg, err := h.repo.GetConfigByName("cloudflare_secret_key")
	if err == nil && secretCfg != nil && strings.TrimSpace(secretCfg.Value) != "" {
		verified = h.verifyCloudflareTurnstile(data, strings.TrimSpace(secretCfg.Value))
	} else {
		verified = data == "ok"
	}
	if !verified {
		h.writeCaptchaVerifyResult(w, false, "")
		return
	}

	h.markCaptchaToken(id)
	h.writeCaptchaVerifyResult(w, true, id)
}

func (h *Handler) flowTest(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("test"))
}

func (h *Handler) flowConfig(w http.ResponseWriter, r *http.Request) {
	secret := r.URL.Query().Get("secret")
	node, err := h.repo.GetNodeBySecret(secret)
	if err != nil || node == nil {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
		return
	}

	rawData, err := readAndDecryptFlowBody(r.Body, secret)
	if err == nil && strings.TrimSpace(rawData) != "" {
		h.cleanNodeConfigs(node.ID, rawData)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok"))
}

func (h *Handler) flowUpload(w http.ResponseWriter, r *http.Request) {
	secret := r.URL.Query().Get("secret")
	node, _ := h.repo.GetNodeBySecret(secret)
	if node == nil {
		log.Printf("[flowUpload] node not found by secret (len=%d)", len(secret))
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
		return
	}

	raw, err := readAndDecryptFlowBody(r.Body, secret)
	if err != nil {
		log.Printf("[flowUpload] readAndDecryptFlowBody error: %v", err)
	} else if strings.TrimSpace(raw) == "" {
		log.Printf("[flowUpload] empty body from node %d", node.ID)
	} else {
		payload, envelope, parseErr := parseFlowReportPayload(raw)
		if parseErr != nil {
			log.Printf("[flowUpload] json unmarshal failed node=%d raw=%.200s", node.ID, raw)
			if envelope {
				http.Error(w, parseErr.Error(), http.StatusBadRequest)
				return
			}
		} else {
			instanceID := strings.TrimSpace(r.URL.Query().Get("instance_id"))
			if instanceID == "" {
				instanceID = strings.TrimSpace(r.URL.Query().Get("instanceId"))
			}
			if instanceID == "" {
				log.Printf("[flowUpload] missing instance id node=%d; dropping %d flow items", node.ID, len(payload.Items))
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("ok"))
				return
			}
			exists, existsErr := h.repo.NodeInstanceExists(node.ID, instanceID)
			if existsErr != nil || !exists {
				log.Printf("[flowUpload] invalid instance node=%d instance=%q err=%v", node.ID, instanceID, existsErr)
				http.Error(w, "invalid instance", http.StatusConflict)
				return
			}
			// 实例被禁用（weight=0）时，丢弃本次流量上报并立即推送停止命令。
			// 这是响应式补漏：主动禁用时 WebSocket 可能断开导致命令丢失，
			// 而此处 gost 明显在线（能发 HTTP 上报），推送命令成功率极高。
			if weight, wErr := h.repo.GetNodeInstanceWeight(node.ID, instanceID); wErr == nil && weight <= 0 {
				go h.pauseForwardsOnInstanceAsync(node.ID, instanceID)
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("ok"))
				return
			}
			sourceID := fmt.Sprintf("node:%d:instance:%s", node.ID, instanceID)
			for itemIndex, item := range payload.Items {
				_, err := h.processReportedFlowItem("upload", sourceID, payload.ReportID, itemIndex, func(itemHandler *Handler) error {
					if err := itemHandler.persistTunnelMetricsFromFlowItems(node.ID, []flowItem{item}, time.Now().UnixMilli()); err != nil {
						return err
					}
					return itemHandler.processFlowItem(node.ID, instanceID, item)
				})
				if err != nil {
					// 幽灵 service：serviceName 指向的 forward 在 DB 已不存在（record not found）。
					// 这类 item 永远不会成功，若返回 503 让 Agent 重试，会把同一批里正常规则的
					// 流量也一起丢弃（连坐）。这里跳过该 item，继续处理其余，返回 200。
					if errors.Is(err, gorm.ErrRecordNotFound) {
						log.Printf("[flowUpload] skip ghost flow item node=%d index=%d service=%q: %v", node.ID, itemIndex, item.N, err)
						continue
					}
					// 其他可恢复失败（如 ownership mismatch）保持 503，让 Agent 重试整批。
					log.Printf("[flowUpload] persist flow failed node=%d index=%d: %v", node.ID, itemIndex, err)
					http.Error(w, "flow persistence failed", http.StatusServiceUnavailable)
					return
				}
			}
		}
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok"))
}

// flowRelay handles traffic relayed from Provider panels when entry node is remote.
// Provider sends the original rem_s<shareID>_<forwardID>_<userID>_<tunnelID> service.
// Consumer attributes the item to the matching forward and its full topology.
func (h *Handler) flowRelay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	secret := r.URL.Query().Get("secret")
	if secret == "" {
		secret = r.URL.Query().Get("token")
	}
	if secret == "" {
		http.Error(w, "missing secret", http.StatusUnauthorized)
		return
	}

	raw, err := readAndDecryptFlowBody(r.Body, secret)
	if err != nil {
		log.Printf("[flowRelay] readAndDecryptFlowBody error: %v", err)
		http.Error(w, "invalid flow payload", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(raw) == "" {
		log.Printf("[flowRelay] empty body from provider")
		http.Error(w, "empty flow payload", http.StatusBadRequest)
		return
	}
	payload, _, parseErr := parseFlowReportPayload(raw)
	if parseErr != nil || len(payload.Items) == 0 {
		log.Printf("[flowRelay] json unmarshal failed raw=%.200s", raw)
		http.Error(w, "invalid flow payload", http.StatusBadRequest)
		return
	}
	type relayMatch struct {
		item         flowItem
		itemIndex    int
		shareID      int64
		userID       int64
		userTunnelID int64
		nodeID       int64
		forwardID    int64
		topology     *repo.ForwardTrafficTopology
	}
	matches := make([]relayMatch, 0, len(payload.Items))
	for itemIndex, item := range payload.Items {
		serviceName := strings.TrimSpace(item.N)
		shareID, forwardID, userID, userTunnelID, ok := parseRelayedForwardServiceName(serviceName)
		if !ok {
			http.Error(w, "invalid flow service", http.StatusBadRequest)
			return
		}
		nodes, err := h.repo.FindRemoteNodesByShareIDAndToken(shareID, secret)
		if err != nil {
			log.Printf("[flowRelay] resolve share failed share=%d: %v", shareID, err)
			http.Error(w, "flow match failed", http.StatusServiceUnavailable)
			return
		}
		if len(nodes) == 0 {
			http.Error(w, "flow share not found", http.StatusUnauthorized)
			return
		}
		var match *relayMatch
		for _, node := range nodes {
			forward, err := h.repo.GetActiveForwardByEntryNode(forwardID, node.ID, userID, userTunnelID)
			if err != nil {
				log.Printf("[flowRelay] resolve forward failed forward=%d node=%d: %v", forwardID, node.ID, err)
				http.Error(w, "flow match failed", http.StatusServiceUnavailable)
				return
			}
			if forward == nil {
				continue
			}
			if match != nil {
				http.Error(w, "ambiguous flow match", http.StatusConflict)
				return
			}
			topology, err := h.repo.GetForwardTrafficTopology(forward.ID, node.ID)
			if err != nil {
				log.Printf("[flowRelay] resolve topology failed forward=%d node=%d: %v", forward.ID, node.ID, err)
				http.Error(w, "flow topology rejected", http.StatusConflict)
				return
			}
			match = &relayMatch{item: item, itemIndex: itemIndex, shareID: shareID, userID: userID, userTunnelID: userTunnelID, nodeID: node.ID, forwardID: forward.ID, topology: topology}
		}
		if match == nil {
			continue
		}
		matches = append(matches, *match)
	}
	for _, match := range matches {
		inFlow := int64(math.Round(float64(match.item.D) * match.topology.TotalRatio))
		outFlow := int64(math.Round(float64(match.item.U) * match.topology.TotalRatio))
		sourceID := fmt.Sprintf("share:%d", match.shareID)
		processed, err := h.processReportedFlowItem("relay", sourceID, payload.ReportID, match.itemIndex, func(itemHandler *Handler) error {
			// Relay 路径只累加用户/规则/隧道流量，不累加节点和实例流量
			// 节点和实例流量已在本地权威路径（flow_policy.go）统计过，避免重复累加
			if err := itemHandler.repo.AddFlow(match.forwardID, match.userID, match.userTunnelID, inFlow, outFlow); err != nil {
				return err
			}
			itemHandler.afterFlowCommit(func() { itemHandler.reportAuthoritativeFlowToProviders(match.topology, match.item) })
			quota, quotaErr := itemHandler.repo.AddUserQuotaUsage(match.userID, inFlow+outFlow, time.Now())
			if quotaErr != nil {
				return quotaErr
			}
			itemHandler.afterFlowCommit(func() { itemHandler.enforceUserQuotaIfNeeded(match.userID, quota) })
			itemHandler.afterFlowCommit(func() { itemHandler.notifyUserTrafficThreshold(match.userID) })
			itemHandler.afterFlowCommit(func() { itemHandler.enforceForwardTrafficLimit(match.forwardID) })
			if match.userTunnelID > 0 {
				itemHandler.afterFlowCommit(func() { itemHandler.enforceFlowPolicies(match.userID, match.userTunnelID) })
			}
			return nil
		})
		if err != nil {
			log.Printf("[flowRelay] add forward traffic failed forward=%d: %v", match.forwardID, err)
			http.Error(w, "flow persistence failed", http.StatusServiceUnavailable)
			return
		}
		if processed {
			log.Printf("[flowRelay] attributed share=%d raw=%d/%d total=%d/%d forward=%d node=%d", match.shareID, match.item.U, match.item.D, outFlow, inFlow, match.forwardID, match.nodeID)
		}
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok"))
}

func (h *Handler) updateConfigs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var payload map[string]string
	if err := decodeJSON(r.Body, &payload); err != nil {
		response.WriteJSON(w, response.ErrDefault("配置数据不能为空"))
		return
	}
	if len(payload) == 0 {
		response.WriteJSON(w, response.ErrDefault("配置数据不能为空"))
		return
	}

	now := time.Now().UnixMilli()
	for k, v := range payload {
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}

		value, err := normalizeAndValidateConfigValue(key, v)
		if err != nil {
			response.WriteJSON(w, response.ErrDefault(err.Error()))
			return
		}

		if err := h.repo.UpsertConfig(key, value, now); err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
	}

	response.WriteJSON(w, response.OKEmpty())
}

func (h *Handler) updateSingleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req configSingleRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("配置名称不能为空"))
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		response.WriteJSON(w, response.ErrDefault("配置名称不能为空"))
		return
	}

	value, err := normalizeAndValidateConfigValue(name, req.Value)
	if err != nil {
		response.WriteJSON(w, response.ErrDefault(err.Error()))
		return
	}

	if value == "" && name != "app_logo" && name != "app_favicon" {
		response.WriteJSON(w, response.ErrDefault("配置值不能为空"))
		return
	}

	if err := h.repo.UpsertConfig(name, value, time.Now().UnixMilli()); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OKEmpty())
}

func normalizeAndValidateConfigValue(key, value string) (string, error) {
	switch strings.TrimSpace(key) {
	case "app_logo", "app_favicon":
		normalized := strings.TrimSpace(value)
		if normalized == "" {
			return "", nil
		}

		if !strings.HasPrefix(normalized, pngDataURLPrefix) {
			return "", fmt.Errorf("品牌图片必须通过上传生成 PNG 数据")
		}

		if len(normalized) > maxBrandAssetDataURLBytes {
			return "", fmt.Errorf("品牌图片过大，请上传更小图片")
		}

		payload := strings.TrimSpace(strings.TrimPrefix(normalized, pngDataURLPrefix))
		if payload == "" {
			return "", fmt.Errorf("品牌图片数据不能为空")
		}

		if _, err := base64.StdEncoding.DecodeString(payload); err != nil {
			return "", fmt.Errorf("品牌图片数据格式无效")
		}

		return pngDataURLPrefix + payload, nil
	default:
		return value, nil
	}
}

func (h *Handler) userPackage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	claims, ok := r.Context().Value(middleware.ClaimsContextKey).(auth.Claims)
	if !ok {
		response.WriteJSON(w, response.Err(401, "无效的token或token已过期"))
		return
	}

	userID, err := parseUserID(claims.Sub)
	if err != nil {
		response.WriteJSON(w, response.Err(401, "无效的token或token已过期"))
		return
	}

	user, err := h.repo.GetUserByID(userID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if user == nil {
		response.WriteJSON(w, response.ErrDefault("用户不存在"))
		return
	}

	tunnels, err := h.repo.GetUserPackageTunnels(userID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	forwards, err := h.repo.GetUserPackageForwards(userID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	stats, err := h.repo.GetStatisticsFlows(userID, 24)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	sort.Slice(stats, func(i, j int) bool { return stats[i].ID < stats[j].ID })
	canCreateManualTunnel, err := h.canUserCreateManualTunnel(userID, user.RoleID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	tunnelOut := make([]map[string]interface{}, 0, len(tunnels))
	for _, t := range tunnels {
		item := map[string]interface{}{
			"id":                t.ID,
			"userId":            t.UserID,
			"tunnelId":          t.TunnelID,
			"tunnelName":        t.TunnelName,
			"tunnelFlow":        t.TunnelFlow,
			"flow":              t.Flow,
			"inFlow":            t.InFlow,
			"outFlow":           t.OutFlow,
			"num":               t.Num,
			"flowResetTime":     t.FlowResetTime,
			"expTime":           t.ExpTime,
			"speedId":           nil,
			"speedLimitName":    nil,
			"speed":             nil,
			"ceilingSpeed":      nil,
			"forwardSpeedLimit": nil,
		}
		if t.SpeedID.Valid {
			item["speedId"] = t.SpeedID.Int64
		}
		if t.SpeedLimit.Valid {
			item["speedLimitName"] = t.SpeedLimit.String
		}
		if t.Speed.Valid {
			item["speed"] = t.Speed.Int64
		}
		if t.CeilingSpeed.Valid {
			item["ceilingSpeed"] = t.CeilingSpeed.Int64
		}
		if t.ForwardSpeedLimit.Valid {
			item["forwardSpeedLimit"] = t.ForwardSpeedLimit.Int64
		}
		tunnelOut = append(tunnelOut, item)
	}

	forwardOut := make([]map[string]interface{}, 0, len(forwards))
	for _, f := range forwards {
		item := map[string]interface{}{
			"id":          f.ID,
			"name":        f.Name,
			"tunnelId":    f.TunnelID,
			"tunnelName":  f.TunnelName,
			"inIp":        f.InIP,
			"inPort":      nil,
			"remoteAddr":  f.RemoteAddr,
			"inFlow":      f.InFlow,
			"outFlow":     f.OutFlow,
			"status":      f.Status,
			"createdTime": f.CreatedAt,
		}
		if f.InPort.Valid {
			item["inPort"] = f.InPort.Int64
		}
		forwardOut = append(forwardOut, item)
	}

	payload := map[string]interface{}{
		"userInfo": map[string]interface{}{
			"id":                      user.ID,
			"name":                    user.User,
			"user":                    user.User,
			"status":                  user.Status,
			"flow":                    user.Flow,
			"inFlow":                  user.InFlow,
			"outFlow":                 user.OutFlow,
			"num":                     user.Num,
			"expTime":                 user.ExpTime,
			"flowResetTime":           user.FlowResetTime,
			"createdTime":             user.CreatedTime,
			"updatedTime":             nullableNullInt64(user.UpdatedTime),
			"renewalAmount":           user.RenewalAmount,
			"balance":                 user.Balance,
			"autoRenew":               user.AutoRenew,
			"autoBuyTraffic":          user.AutoBuyTraffic,
			"buyTrafficAmount":        user.BuyTrafficAmount,
			"buyTrafficPrice":         user.BuyTrafficPrice,
			"autoBuyTrafficPackageId": user.AutoBuyTrafficPackageID,
			"autoBuyTrafficThreshold": user.AutoBuyTrafficThreshold,
			"baseFlow":                user.BaseFlow,
			"trafficFlow":             user.TrafficFlow,
			"forwardSpeedLimit":       user.ForwardSpeedLimit,
			"canCreateManualTunnel":   canCreateManualTunnel,
		},
		"tunnelPermissions": tunnelOut,
		"forwards":          forwardOut,
		"statisticsFlows":   stats,
	}

	response.WriteJSON(w, response.OK(payload))
}

func (h *Handler) updatePassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	claims, ok := r.Context().Value(middleware.ClaimsContextKey).(auth.Claims)
	if !ok {
		response.WriteJSON(w, response.Err(401, "无效的token或token已过期"))
		return
	}

	userID, err := parseUserID(claims.Sub)
	if err != nil {
		response.WriteJSON(w, response.Err(401, "无效的token或token已过期"))
		return
	}

	var req changePasswordRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("修改账号密码时发生错误"))
		return
	}

	if strings.TrimSpace(req.NewUsername) == "" {
		response.WriteJSON(w, response.ErrDefault("新用户名不能为空"))
		return
	}
	if strings.TrimSpace(req.CurrentPassword) == "" {
		response.WriteJSON(w, response.ErrDefault("当前密码不能为空"))
		return
	}
	if strings.TrimSpace(req.NewPassword) == "" {
		response.WriteJSON(w, response.ErrDefault("新密码不能为空"))
		return
	}
	if strings.TrimSpace(req.ConfirmPassword) == "" {
		response.WriteJSON(w, response.ErrDefault("确认密码不能为空"))
		return
	}
	if req.NewPassword != req.ConfirmPassword {
		response.WriteJSON(w, response.ErrDefault("新密码和确认密码不匹配"))
		return
	}

	user, err := h.repo.GetUserByID(userID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if user == nil {
		response.WriteJSON(w, response.ErrDefault("用户不存在"))
		return
	}

	if user.Pwd != security.MD5(req.CurrentPassword) {
		response.WriteJSON(w, response.ErrDefault("当前密码错误"))
		return
	}

	exists, err := h.repo.UsernameExistsExceptID(req.NewUsername, userID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if exists {
		response.WriteJSON(w, response.ErrDefault("用户名已存在"))
		return
	}

	if err := h.repo.UpdateUserNameAndPassword(userID, req.NewUsername, security.MD5(req.NewPassword), time.Now().UnixMilli()); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OKEmpty())
}

func (h *Handler) userMySubscription(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	userID, err := userIDFromRequest(r)
	if err != nil || userID <= 0 {
		response.WriteJSON(w, response.Err(401, "用户信息错误"))
		return
	}
	sub, pkg, err := h.repo.GetUserActiveSubscription(userID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if sub == nil {
		response.WriteJSON(w, response.OK(map[string]interface{}{
			"subscription": nil,
			"package":      nil,
		}))
		return
	}
	response.WriteJSON(w, response.OK(map[string]interface{}{
		"subscription": sub,
		"package":      pkg,
	}))
}

func (h *Handler) captchaEnabled() (bool, error) {
	cfg, err := h.repo.GetConfigByName("captcha_enabled")
	if err != nil {
		return false, err
	}
	if cfg == nil || !strings.EqualFold(strings.TrimSpace(cfg.Value), "true") {
		return false, nil
	}

	siteCfg, err := h.repo.GetConfigByName("cloudflare_site_key")
	if err != nil {
		return false, err
	}
	if siteCfg == nil || strings.TrimSpace(siteCfg.Value) == "" {
		return false, nil
	}

	secretCfg, err := h.repo.GetConfigByName("cloudflare_secret_key")
	if err != nil {
		return false, err
	}
	if secretCfg == nil || strings.TrimSpace(secretCfg.Value) == "" {
		return false, nil
	}

	return true, nil
}

func (h *Handler) apiClientCaptchaBypassEnabled(r *http.Request) bool {
	if r == nil {
		return false
	}

	client := strings.ToLower(strings.TrimSpace(r.Header.Get("X-FLOX-API-Client")))
	switch client {
	case "whmcs", "whmcs-module":
		return true
	default:
		return false
	}
}

func (h *Handler) markCaptchaToken(token string) {
	if h == nil {
		return
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return
	}
	now := time.Now().UnixMilli()
	exp := now + int64(5*time.Minute/time.Millisecond)

	h.captchaMu.Lock()
	defer h.captchaMu.Unlock()
	if h.captchaTokens == nil {
		h.captchaTokens = make(map[string]int64)
	}
	for k, v := range h.captchaTokens {
		if v <= now {
			delete(h.captchaTokens, k)
		}
	}
	h.captchaTokens[token] = exp
}

func (h *Handler) consumeCaptchaToken(token string) bool {
	if h == nil {
		return false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	now := time.Now().UnixMilli()

	h.captchaMu.Lock()
	defer h.captchaMu.Unlock()
	if h.captchaTokens == nil {
		return false
	}
	for k, v := range h.captchaTokens {
		if v <= now {
			delete(h.captchaTokens, k)
		}
	}
	exp, ok := h.captchaTokens[token]
	if !ok {
		return false
	}
	delete(h.captchaTokens, token)
	return exp > now
}

func (h *Handler) writeCaptchaVerifyResult(w http.ResponseWriter, success bool, token string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	payload := map[string]interface{}{
		"success": success,
		"data": map[string]interface{}{
			"validToken": token,
		},
	}
	_ = json.NewEncoder(w).Encode(payload)
}

func decodeJSON(body io.ReadCloser, out interface{}) error {
	defer body.Close()
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	return decoder.Decode(out)
}

func parseUserID(sub string) (int64, error) {
	id, err := strconv.ParseInt(sub, 10, 64)
	if err != nil || id <= 0 {
		return 0, strconv.ErrSyntax
	}
	return id, nil
}

func userIDFromRequest(r *http.Request) (int64, error) {
	claims, ok := r.Context().Value(middleware.ClaimsContextKey).(auth.Claims)
	if !ok {
		return 0, strconv.ErrSyntax
	}
	return parseUserID(claims.Sub)
}

func userRoleFromRequest(r *http.Request) (int64, int, error) {
	claims, ok := r.Context().Value(middleware.ClaimsContextKey).(auth.Claims)
	if !ok {
		return 0, 0, strconv.ErrSyntax
	}
	userID, err := parseUserID(claims.Sub)
	if err != nil {
		return 0, 0, err
	}
	return userID, claims.RoleID, nil
}

func nullableNullInt64(v sql.NullInt64) interface{} {
	if v.Valid {
		return v.Int64
	}
	return nil
}

// flowCryptoCache caches AES crypto instances by secret to avoid per-request SHA256+GCM init.
var flowCryptoCache sync.Map

func getOrCreateFlowCrypto(secret string) *security.AESCrypto {
	if v, ok := flowCryptoCache.Load(secret); ok {
		return v.(*security.AESCrypto)
	}
	c, err := security.NewAESCrypto(secret)
	if err != nil {
		return nil
	}
	flowCryptoCache.Store(secret, c)
	return c
}

func readAndDecryptFlowBody(body io.ReadCloser, secret string) (string, error) {
	defer body.Close()
	raw, err := io.ReadAll(io.LimitReader(body, 10<<20)) // 10MB limit
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(string(raw))
	if text == "" {
		return "", nil
	}

	var wrap struct {
		Encrypted bool   `json:"encrypted"`
		Data      string `json:"data"`
		Timestamp int64  `json:"timestamp"`
	}
	if err := json.Unmarshal(raw, &wrap); err != nil || !wrap.Encrypted || strings.TrimSpace(wrap.Data) == "" {
		return text, nil
	}

	crypto := getOrCreateFlowCrypto(secret)
	if crypto == nil {
		return text, nil
	}
	plain, err := crypto.Decrypt(wrap.Data)
	if err != nil {
		return text, nil
	}
	return string(plain), nil
}

var turnstileHTTPClient = &http.Client{Timeout: 10 * time.Second}

func (h *Handler) verifyCloudflareTurnstile(token, secretKey string) bool {
	if token == "" || secretKey == "" {
		return false
	}
	resp, err := turnstileHTTPClient.PostForm("https://challenges.cloudflare.com/turnstile/v0/siteverify", url.Values{
		"secret":   {secretKey},
		"response": {token},
	})
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var body struct {
		Success bool `json:"success"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return false
	}
	return body.Success
}

type backupExportRequest struct {
	Types []string `json:"types"`
	Mode  string   `json:"mode"` // "core" or "full"
}

func (h *Handler) backupExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req backupExportRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		req.Types = []string{}
		req.Mode = "full"
	}

	var backup interface{}
	var err error

	if len(req.Types) == 0 {
		backup, err = h.repo.ExportAll(req.Mode)
	} else {
		backup, err = h.repo.ExportPartial(req.Types)
	}

	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	mode := req.Mode
	if mode == "" {
		mode = "full"
	}
	if len(req.Types) > 0 {
		mode = strings.Join(req.Types, "_")
	}
	h.sendBotNotification(func(bot *telegram.Bot) {
		bot.SendBackupComplete(mode)
	})

	w.Header().Set("Content-Disposition", "attachment; filename=backup.json")
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(backup); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
}

type backupImportRequest struct {
	Types []string               `json:"types"`
	Data  map[string]interface{} `json:"-"`
	repo.BackupData
}

func (h *Handler) backupImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var rawJSON map[string]interface{}
	if err := decodeJSON(r.Body, &rawJSON); err != nil {
		response.WriteJSON(w, response.Err(500, "请求参数错误"))
		return
	}

	autoBackup, err := h.repo.ExportAll("full")
	if err != nil {
		response.WriteJSON(w, response.Err(-2, fmt.Sprintf("导入前自动备份失败：%v", err)))
		return
	}

	version, ok := rawJSON["version"].(string)
	if !ok || version == "" {
		response.WriteJSON(w, response.Err(500, "备份数据格式错误"))
		return
	}

	typesToImport := []string{}
	if typesVal, ok := rawJSON["types"]; ok {
		if typesArr, ok := typesVal.([]interface{}); ok {
			for _, t := range typesArr {
				if s, ok := t.(string); ok {
					typesToImport = append(typesToImport, s)
				}
			}
		}
	}

	if len(typesToImport) == 0 {
		for key := range rawJSON {
			if key != "version" && key != "exported_at" && key != "types" {
				typesToImport = append(typesToImport, key)
			}
		}
	}

	result, err := h.repo.ImportRaw(rawJSON, typesToImport)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, fmt.Sprintf("导入失败：%v", err)))
		return
	}

	resultMap, ok := result.(map[string]interface{})
	if !ok {
		response.WriteJSON(w, response.Err(-2, "导入结果格式错误"))
		return
	}

	resultMap["auto_backup"] = autoBackup
	response.WriteJSON(w, response.OK(resultMap))
}

func (h *Handler) getAnnouncement(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	ann, err := h.repo.GetAnnouncement()
	if err != nil {
		response.WriteJSON(w, response.Err(-1, fmt.Sprintf("获取公告失败: %v", err)))
		return
	}

	if ann == nil {
		response.WriteJSON(w, response.OK(map[string]interface{}{
			"content": "",
			"enabled": 0,
		}))
		return
	}

	response.WriteJSON(w, response.OK(map[string]interface{}{
		"content": ann.Content,
		"enabled": ann.Enabled,
	}))
}

// ─── Tunnel Group Management for Tunnel Page ─────────────────────────────

func (h *Handler) tunnelGroupListNew(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	groups, err := h.repo.ListTunnelGroupsNew()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	// Build response with tunnel count
	type GroupWithCount struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
		Inx         int    `json:"inx"`
		Status      int    `json:"status"`
		CreatedTime int64  `json:"createdTime"`
		UpdatedTime int64  `json:"updatedTime"`
		TunnelCount int64  `json:"tunnelCount"`
	}

	result := make([]GroupWithCount, 0, len(groups))
	for _, g := range groups {
		count, _ := h.repo.ListTunnelIDsByTunnelGroup(g.ID)
		result = append(result, GroupWithCount{
			ID:          g.ID,
			Name:        g.Name,
			Color:       g.Color,
			Description: g.Description,
			Inx:         g.Inx,
			Status:      g.Status,
			CreatedTime: g.CreatedTime,
			UpdatedTime: g.UpdatedTime,
			TunnelCount: int64(len(count)),
		})
	}

	response.WriteJSON(w, response.OK(result))
}

func (h *Handler) createTunnelGroupNew(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
		Inx         int    `json:"inx"`
		Status      int    `json:"status"`
	}

	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}

	if req.Name == "" {
		response.WriteJSON(w, response.ErrDefault("分组名称不能为空"))
		return
	}

	if req.Color == "" {
		req.Color = "#3b82f6"
	}

	now := time.Now().UnixMilli()
	group, err := h.repo.CreateTunnelGroupNew(req.Name, req.Color, req.Description, req.Inx, req.Status, now)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OK(group))
}

func (h *Handler) updateTunnelGroupNew(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		ID          int64  `json:"id"`
		Name        string `json:"name"`
		Color       string `json:"color"`
		Description string `json:"description"`
		Inx         int    `json:"inx"`
		Status      int    `json:"status"`
	}

	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}

	if req.ID <= 0 {
		response.WriteJSON(w, response.ErrDefault("分组 ID 无效"))
		return
	}

	if req.Name == "" {
		response.WriteJSON(w, response.ErrDefault("分组名称不能为空"))
		return
	}

	if req.Color == "" {
		req.Color = "#3b82f6"
	}

	now := time.Now().UnixMilli()
	if err := h.repo.UpdateTunnelGroupNew(req.ID, req.Name, req.Color, req.Description, req.Inx, req.Status, now); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OKEmpty())
}

func (h *Handler) deleteTunnelGroupNew(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		ID int64 `json:"id"`
	}

	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}

	if req.ID <= 0 {
		response.WriteJSON(w, response.ErrDefault("分组 ID 无效"))
		return
	}

	if err := h.repo.DeleteTunnelGroupNew(req.ID); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OKEmpty())
}

func (h *Handler) assignTunnelToGroupNew(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		TunnelId int64   `json:"tunnelId"`
		GroupIds []int64 `json:"groupIds"`
	}

	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}

	if req.TunnelId <= 0 {
		response.WriteJSON(w, response.ErrDefault("隧道 ID 无效"))
		return
	}

	if err := h.repo.AssignTunnelToGroupNew(req.TunnelId, req.GroupIds); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OKEmpty())
}

func (h *Handler) updateAnnouncement(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		Content string `json:"content"`
		Enabled int    `json:"enabled"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.Err(500, "请求参数错误"))
		return
	}

	now := time.Now().UnixMilli()
	if err := h.repo.UpsertAnnouncement(req.Content, req.Enabled, now); err != nil {
		response.WriteJSON(w, response.Err(-1, fmt.Sprintf("更新公告失败：%v", err)))
		return
	}

	response.WriteJSON(w, response.OKEmpty())
}

// nodeInfo 获取当前节点信息（通过 secret 验证）
func (h *Handler) nodeInfo(w http.ResponseWriter, r *http.Request) {
	secret := r.Header.Get("Authorization")
	if secret == "" {
		response.WriteJSON(w, response.Err(401, "缺少认证信息"))
		return
	}

	node, err := h.repo.GetNodeBySecret(secret)
	if err != nil {
		response.WriteJSON(w, response.Err(404, "节点不存在"))
		return
	}

	response.WriteJSON(w, response.OK(map[string]interface{}{
		"id":           node.ID,
		"name":         node.Name,
		"secret":       secret,
		"renewalCycle": "month",
		"expiryTime":   node.ExpiryTime.Int64,
	}))
}

// nodeReportIP 节点上报公网 IP
func (h *Handler) nodeReportIP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	secret := r.Header.Get("Authorization")
	if secret == "" {
		response.WriteJSON(w, response.Err(401, "缺少认证信息"))
		return
	}

	var req struct {
		InstanceID string `json:"instance_id"`
		Hostname   string `json:"hostname"`
		PublicIP   string `json:"public_ip"`
		PublicIPV4 string `json:"public_ip_v4"`
		PublicIPV6 string `json:"public_ip_v6"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		response.WriteJSON(w, response.ErrDefault("无效的请求数据"))
		return
	}

	// 通过 secret 找到节点
	node, err := h.repo.GetNodeBySecret(secret)
	if err != nil {
		response.WriteJSON(w, response.Err(404, "节点不存在"))
		return
	}
	previousIPV4, previousIPV6, _, err := h.repo.GetNodeInstancePublicIPs(node.ID, req.InstanceID)
	if err != nil {
		response.WriteJSON(w, response.Err(-1, fmt.Sprintf("读取实例 IP 失败：%v", err)))
		return
	}
	scheduleIfIPChanged := func(publicIPV4, publicIPV6 string) {
		publicIPV4 = strings.TrimSpace(publicIPV4)
		publicIPV6 = strings.TrimSpace(publicIPV6)
		if publicIPV4 == "" {
			publicIPV4 = previousIPV4
		}
		if publicIPV6 == "" {
			publicIPV6 = previousIPV6
		}
		if publicIPV4 != previousIPV4 || publicIPV6 != previousIPV6 {
			h.scheduleCrossBorderCheckForInstance(node.ID, req.InstanceID, 3*time.Second)
		}
	}

	// 支持新格式 (public_ip_v4 + public_ip_v6) 和旧格式 (public_ip)，均写入节点实例表。
	if req.PublicIPV4 != "" || req.PublicIPV6 != "" {
		if err := h.repo.UpsertNodeInstance(repo.NodeInstanceUpsert{
			NodeID:     node.ID,
			InstanceID: req.InstanceID,
			Hostname:   req.Hostname,
			PublicIPV4: req.PublicIPV4,
			PublicIPV6: req.PublicIPV6,
			Now:        time.Now().UnixMilli(),
		}); err != nil {
			response.WriteJSON(w, response.Err(-1, fmt.Sprintf("更新 IP 失败：%v", err)))
			return
		}
		scheduleIfIPChanged(req.PublicIPV4, req.PublicIPV6)
		response.WriteJSON(w, response.OK(map[string]interface{}{
			"node_id":      node.ID,
			"instance_id":  req.InstanceID,
			"public_ip_v4": req.PublicIPV4,
			"public_ip_v6": req.PublicIPV6,
		}))
	} else if req.PublicIP != "" {
		publicIPV4 := req.PublicIP
		publicIPV6 := ""
		if strings.Contains(req.PublicIP, ":") {
			publicIPV4 = ""
			publicIPV6 = req.PublicIP
		}
		if err := h.repo.UpsertNodeInstance(repo.NodeInstanceUpsert{
			NodeID:     node.ID,
			InstanceID: req.InstanceID,
			Hostname:   req.Hostname,
			PublicIPV4: publicIPV4,
			PublicIPV6: publicIPV6,
			Now:        time.Now().UnixMilli(),
		}); err != nil {
			response.WriteJSON(w, response.Err(-1, fmt.Sprintf("更新 IP 失败：%v", err)))
			return
		}
		scheduleIfIPChanged(publicIPV4, publicIPV6)
		response.WriteJSON(w, response.OK(map[string]interface{}{
			"node_id":     node.ID,
			"instance_id": req.InstanceID,
			"public_ip":   req.PublicIP,
		}))
	} else {
		response.WriteJSON(w, response.ErrDefault("IP 地址不能为空"))
		return
	}
}
