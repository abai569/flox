package handler

import (
	"encoding/json"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go-backend/internal/http/response"
	"go-backend/internal/monitoring"
	"go-backend/internal/store/model"
	"go-backend/internal/store/repo"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

const (
	defaultMetricsRangeMs = int64(60 * 60 * 1000)      // 1h
	maxMetricsRangeMs     = int64(24 * 60 * 60 * 1000) // 24h
)

var monitorIPRegionCache sync.Map // map[string]monitorIPRegionCacheItem

type monitorIPRegionCacheItem struct {
	value     monitorIPRegion
	expiresAt int64
}

type monitorIPRegion struct {
	Region      string
	CountryCode string
	ASN         int
	Org         string
	ISP         string
}

func lookupMonitorIPRegion(ip string) monitorIPRegion {
	ip = strings.TrimSpace(ip)
	if ip == "" || ip == "-" {
		return monitorIPRegion{Region: "-"}
	}
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return monitorIPRegion{Region: "-"}
	}
	if !parsed.IsGlobalUnicast() || parsed.IsPrivate() || parsed.IsLoopback() || parsed.IsLinkLocalUnicast() {
		return monitorIPRegion{Region: "内网"}
	}
	now := time.Now().UnixMilli()
	if cached, ok := monitorIPRegionCache.Load(ip); ok {
		item := cached.(monitorIPRegionCacheItem)
		if item.expiresAt > now {
			return item.value
		}
	}
	value := queryMonitorIPRegion(ip)
	if value.Region == "" {
		value.Region = "-"
	}
	ttl := int64(10 * 60 * 1000)
	if value.Region != "-" {
		ttl = int64(24 * 60 * 60 * 1000)
	}
	monitorIPRegionCache.Store(ip, monitorIPRegionCacheItem{value: value, expiresAt: now + ttl})
	return value
}

func queryMonitorIPRegion(ip string) monitorIPRegion {
	ripeRegion := queryRIPEMonitorIPRegion(ip)
	ipwhoRegion := queryIPWhoMonitorIPRegion(ip)
	if isLikelyHongKongMonitorRegion(ipwhoRegion) || shouldCheckIPQueryHongKong(ipwhoRegion, ripeRegion) && isLikelyHongKongMonitorRegion(queryIPQueryMonitorIPRegion(ip)) {
		return monitorIPRegion{Region: "香港", CountryCode: "hk"}
	}
	if ripeRegion.Region != "" {
		if ipwhoRegion.Region == "" || (ripeRegion.CountryCode != "" && ripeRegion.CountryCode != ipwhoRegion.CountryCode) {
			return ripeRegion
		}
	}
	if ipwhoRegion.Region != "" {
		return ipwhoRegion
	}
	return ripeRegion
}

func shouldCheckIPQueryHongKong(regions ...monitorIPRegion) bool {
	for _, region := range regions {
		if region.CountryCode == "cn" {
			return true
		}
	}
	return false
}

func queryIPQueryMonitorIPRegion(ip string) monitorIPRegion {
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Get("https://api.ipquery.io/" + ip)
	if err != nil {
		return monitorIPRegion{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return monitorIPRegion{}
	}
	var data struct {
		ISP struct {
			ASN string `json:"asn"`
			Org string `json:"org"`
			ISP string `json:"isp"`
		} `json:"isp"`
		Location struct {
			CountryCode string `json:"country_code"`
		} `json:"location"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return monitorIPRegion{}
	}
	return monitorIPRegion{
		CountryCode: normalizeMonitorCountryCode(data.Location.CountryCode),
		Org:         strings.TrimSpace(data.ISP.Org),
		ISP:         strings.TrimSpace(data.ISP.ISP),
	}
}

func queryIPWhoMonitorIPRegion(ip string) monitorIPRegion {
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Get("https://ipwho.is/" + ip + "?lang=zh-CN")
	if err != nil {
		return monitorIPRegion{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return monitorIPRegion{}
	}
	var data struct {
		Success     bool   `json:"success"`
		Country     string `json:"country"`
		CountryCode string `json:"country_code"`
		Region      string `json:"region"`
		City        string `json:"city"`
		Connection  struct {
			ASN int    `json:"asn"`
			Org string `json:"org"`
			ISP string `json:"isp"`
		} `json:"connection"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil || !data.Success {
		return monitorIPRegion{}
	}
	return monitorIPRegion{
		Region:      formatMonitorIPRegion(data.Country, data.Region, data.City),
		CountryCode: normalizeMonitorCountryCode(data.CountryCode),
		ASN:         data.Connection.ASN,
		Org:         strings.TrimSpace(data.Connection.Org),
		ISP:         strings.TrimSpace(data.Connection.ISP),
	}
}

func queryRIPEMonitorIPRegion(ip string) monitorIPRegion {
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := client.Get("https://stat.ripe.net/data/geoloc/data.json?resource=" + ip)
	if err != nil {
		return monitorIPRegion{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return monitorIPRegion{}
	}
	var data struct {
		Status string `json:"status"`
		Data   struct {
			LocatedResources []struct {
				Locations []struct {
					Country string  `json:"country"`
					City    string  `json:"city"`
					Covered float64 `json:"covered_percentage"`
				} `json:"locations"`
			} `json:"located_resources"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil || data.Status != "ok" {
		return monitorIPRegion{}
	}
	var best monitorIPRegion
	bestCovered := -1.0
	for _, resource := range data.Data.LocatedResources {
		for _, location := range resource.Locations {
			code := normalizeMonitorCountryCode(location.Country)
			if code == "" || location.Covered < bestCovered {
				continue
			}
			country := monitorCountryNameFromCode(code)
			city := normalizeRIPEMonitorCity(location.City)
			best = monitorIPRegion{Region: formatMonitorIPRegion(country, "", city), CountryCode: code}
			bestCovered = location.Covered
		}
	}
	return best
}

func normalizeMonitorCountryCode(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if len(code) != 2 {
		return ""
	}
	for _, r := range code {
		if r < 'a' || r > 'z' {
			return ""
		}
	}
	return code
}

func monitorCountryNameFromCode(code string) string {
	code = normalizeMonitorCountryCode(code)
	if code == "" {
		return ""
	}
	region, err := language.ParseRegion(strings.ToUpper(code))
	if err != nil {
		return strings.ToUpper(code)
	}
	name := display.Regions(language.Chinese).Name(region)
	if name == code || name == "" {
		return strings.ToUpper(code)
	}
	return name
}

func normalizeRIPEMonitorCity(city string) string {
	city = normalizeMonitorLocationPart(city)
	switch strings.ToLower(city) {
	case "tokyo":
		return "东京"
	case "hong kong", "hongkong":
		return "香港"
	case "osaka":
		return "大阪"
	case "singapore":
		return "新加坡"
	case "seoul":
		return "首尔"
	case "taipei":
		return "台北"
	}
	return city
}

func isLikelyHongKongMonitorRegion(region monitorIPRegion) bool {
	if region.CountryCode != "cn" {
		return false
	}
	text := strings.ToLower(strings.Join([]string{region.Org, region.ISP}, " "))
	if strings.Contains(text, "hong kong") || strings.Contains(text, "hongkong") {
		return true
	}
	return false
}

func formatMonitorIPRegion(country, region, city string) string {
	parts := collectMonitorLocationTokens(country, region, city)
	if len(parts) == 0 {
		return ""
	}
	countryPart := normalizeMonitorLocationPart(parts[0])
	if countryPart == "" {
		return ""
	}
	if countryPart == "香港" || countryPart == "澳门" || countryPart == "台湾" {
		countryPart = "中国"
	}
	if hasMonitorLocationPart(parts, "香港") {
		return "中国 香港"
	}
	if hasMonitorLocationPart(parts, "澳门") {
		return "中国 澳门"
	}
	if countryPart == "中国" && hasMonitorLocationPart(parts, "台湾") {
		cityPart := ""
		for _, part := range parts[1:] {
			part = trimMonitorLocationPrefixes(part, "中国", "台湾")
			if part != "" && part != "台湾" {
				cityPart = part
			}
		}
		if cityPart != "" {
			return "中国 " + cityPart
		}
		return "中国 台湾"
	}
	if countryPart == "日本" && len(parts) > 1 {
		cityPart := trimMonitorLocationPrefixes(parts[1], countryPart)
		if cityPart != "" {
			return "日本 " + cityPart
		}
	}
	cityPart := ""
	for _, part := range parts[1:] {
		part = trimMonitorLocationPrefixes(part, countryPart)
		if part != "" && part != countryPart {
			cityPart = part
		}
	}
	if cityPart == "" {
		return countryPart
	}
	return countryPart + " " + cityPart
}

func collectMonitorLocationTokens(values ...string) []string {
	tokens := make([]string, 0, len(values))
	for _, value := range values {
		for _, token := range strings.FieldsFunc(value, func(r rune) bool {
			return r == ',' || r == '，' || r == '、' || r == '/'
		}) {
			token = strings.TrimSpace(token)
			if token == "" || token == "-" {
				continue
			}
			tokens = append(tokens, token)
		}
	}
	return tokens
}

func appendMonitorLocationPart(parts []string, part string) []string {
	part = normalizeMonitorLocationPart(part)
	if part == "" {
		return parts
	}
	for _, prefix := range parts {
		if prefix == "" || prefix == part || !strings.HasPrefix(part, prefix) {
			continue
		}
		trimmed := normalizeMonitorLocationPart(strings.TrimPrefix(part, prefix))
		if trimmed != "" && trimmed != part {
			part = trimmed
			break
		}
	}
	for _, existing := range parts {
		if existing == part || strings.HasSuffix(existing, part) {
			return parts
		}
	}
	return append(parts, part)
}

func normalizeMonitorLocationPart(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || value == "-" {
		return ""
	}
	lower := strings.ToLower(value)
	switch lower {
	case "china", "cn", "prc":
		return "中国"
	case "hong kong", "hong kong sar", "hong kong sar china", "hong kong s.a.r.", "hk":
		return "香港"
	case "macao", "macau", "macao sar", "macau sar", "mo":
		return "澳门"
	case "taiwan", "tw":
		return "台湾"
	}
	replacements := []struct {
		old string
		new string
	}{
		{"中华人民共和国", "中国"},
		{"中国大陆", "中国"},
		{"香港特别行政区", "香港"},
		{"澳门特别行政区", "澳门"},
		{"台湾省", "台湾"},
	}
	for _, replacement := range replacements {
		value = strings.ReplaceAll(value, replacement.old, replacement.new)
	}
	for _, suffix := range []string{"特别行政区", "特别行政", "省", "市"} {
		if strings.HasSuffix(value, suffix) && len(value) > len(suffix) {
			value = strings.TrimSuffix(value, suffix)
		}
	}
	return strings.TrimSpace(value)
}

func hasMonitorLocationPart(parts []string, target string) bool {
	for _, part := range parts {
		if part == target || strings.Contains(part, target) {
			return true
		}
	}
	return false
}

func trimMonitorLocationPrefixes(value string, prefixes ...string) string {
	value = normalizeMonitorLocationPart(value)
	for {
		trimmed := false
		for _, prefix := range prefixes {
			if strings.HasPrefix(value, prefix) {
				value = normalizeMonitorLocationPart(strings.TrimPrefix(value, prefix))
				trimmed = true
			}
		}
		if !trimmed {
			break
		}
	}
	return value
}

func resolveMonitorIPRegionMap(rows []repo.MonitorNodeInstanceGroupRow) map[string]monitorIPRegion {
	unique := make(map[string]struct{})
	for _, row := range rows {
		for _, ip := range []string{row.PublicIPV4, row.PublicIPV6} {
			ip = strings.TrimSpace(ip)
			if ip != "" {
				unique[ip] = struct{}{}
			}
		}
	}
	regions := make(map[string]monitorIPRegion, len(unique))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for ip := range unique {
		ip := ip
		wg.Add(1)
		go func() {
			defer wg.Done()
			region := lookupMonitorIPRegion(ip)
			mu.Lock()
			regions[ip] = region
			mu.Unlock()
		}()
	}
	wg.Wait()
	return regions
}

func (h *Handler) resolveServiceMonitorLimits() monitoring.ServiceMonitorLimits {
	defaults := monitoring.DefaultServiceMonitorLimits()
	if h == nil || h.repo == nil {
		return defaults
	}
	cfg, err := h.repo.GetConfigsByNames([]string{
		monitoring.ConfigServiceMonitorCheckerScanIntervalSec,
		monitoring.ConfigServiceMonitorWorkerLimit,
		monitoring.ConfigServiceMonitorMinIntervalSec,
		monitoring.ConfigServiceMonitorDefaultIntervalSec,
		monitoring.ConfigServiceMonitorMinTimeoutSec,
		monitoring.ConfigServiceMonitorDefaultTimeoutSec,
		monitoring.ConfigServiceMonitorMaxTimeoutSec,
	})
	if err != nil {
		return defaults
	}
	return monitoring.ServiceMonitorLimitsFromConfigMap(cfg)
}

func (h *Handler) monitorNodeMetricsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	scope, ok := h.resolveMonitorScope(w, r)
	if !ok {
		return
	}

	path := r.URL.Path
	prefix := "/api/v1/monitor/nodes/"
	if !strings.HasPrefix(path, prefix) {
		response.WriteJSON(w, response.ErrDefault("无效的路径"))
		return
	}

	rest := strings.TrimPrefix(path, prefix)
	if strings.HasSuffix(rest, "/metrics/latest") {
		h.handleNodeMetricsLatest(w, r, strings.TrimSuffix(rest, "/metrics/latest"), scope)
		return
	}
	if strings.HasSuffix(rest, "/metrics") {
		h.handleNodeMetrics(w, r, strings.TrimSuffix(rest, "/metrics"), scope)
		return
	}

	response.WriteJSON(w, response.ErrDefault("无效的路径"))
}

type monitorNodeListItem struct {
	ID                  int64  `json:"id"`
	Inx                 int    `json:"inx"`
	Name                string `json:"name"`
	Status              int    `json:"status"`
	IsRemote            int    `json:"isRemote"`
	Version             string `json:"version"`
	Weight              int    `json:"weight"`
	InstanceCount       int64  `json:"instanceCount"`
	OnlineInstanceCount int64  `json:"onlineInstanceCount"`
	UpdatedTime         int64  `json:"updatedTime"`
}

func (h *Handler) monitorNodeListHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	scope, ok := h.resolveMonitorScope(w, r)
	if !ok {
		return
	}

	var nodes []model.Node
	var err error
	if scope.fullAccess {
		nodes, err = h.repo.ListMonitorNodes()
	} else {
		nodeIDs, idsErr := h.getAccessibleNodeIDs(scope)
		if idsErr != nil {
			response.WriteJSON(w, response.Err(-2, idsErr.Error()))
			return
		}
		nodes, err = h.repo.ListMonitorNodesByIDs(nodeIDs)
	}
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	nodeIDs := make([]int64, 0, len(nodes))
	for _, n := range nodes {
		nodeIDs = append(nodeIDs, n.ID)
	}
	instanceCounts, err := h.repo.CountNodeInstancesByNodeIDs(nodeIDs)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	items := make([]monitorNodeListItem, 0, len(nodes))
	for _, n := range nodes {
		updated := int64(0)
		if n.UpdatedTime.Valid {
			updated = n.UpdatedTime.Int64
		}
		counts := instanceCounts[n.ID]
		items = append(items, monitorNodeListItem{
			ID:                  n.ID,
			Inx:                 n.Inx,
			Name:                n.Name,
			Status:              n.Status,
			IsRemote:            n.IsRemote,
			Version:             n.Version.String,
			Weight:              n.Weight,
			InstanceCount:       counts.Total,
			OnlineInstanceCount: counts.Online,
			UpdatedTime:         updated,
		})
	}

	response.WriteJSON(w, response.OK(items))
}

type monitorTunnelListItem struct {
	ID          int64  `json:"id"`
	Inx         int    `json:"inx"`
	Name        string `json:"name"`
	Status      int    `json:"status"`
	UpdatedTime int64  `json:"updatedTime"`
}

func (h *Handler) monitorTunnelListHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	scope, ok := h.resolveMonitorScope(w, r)
	if !ok {
		return
	}

	var tunnels []model.Tunnel
	var err error
	if scope.fullAccess {
		tunnels, err = h.repo.ListMonitorTunnels()
	} else {
		tunnelIDs, idsErr := h.getAccessibleTunnelIDs(scope)
		if idsErr != nil {
			response.WriteJSON(w, response.Err(-2, idsErr.Error()))
			return
		}
		tunnels, err = h.repo.ListMonitorTunnelsByIDs(tunnelIDs)
	}
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	items := make([]monitorTunnelListItem, 0, len(tunnels))
	for _, t := range tunnels {
		items = append(items, monitorTunnelListItem{
			ID:          t.ID,
			Inx:         t.Inx,
			Name:        t.Name,
			Status:      t.Status,
			UpdatedTime: t.UpdatedTime,
		})
	}

	response.WriteJSON(w, response.OK(items))
}

type monitorNodeInstanceGroupMember struct {
	NodeID                       int64   `json:"nodeId"`
	NodeName                     string  `json:"nodeName"`
	NetworkRegion                string  `json:"networkRegion"`
	InstanceID                   string  `json:"instanceId"`
	DisplayIndex                 int     `json:"displayIndex"`
	DisplayName                  string  `json:"displayName"`
	Remark                       string  `json:"remark"`
	Hostname                     string  `json:"hostname"`
	IntranetIP                   string  `json:"intranetIp"`
	PublicIPV4                   string  `json:"publicIpV4"`
	PublicIPV6                   string  `json:"publicIpV6"`
	IPV4Region                   string  `json:"publicIpV4Region"`
	IPV4CountryCode              string  `json:"publicIpV4CountryCode"`
	IPV6Region                   string  `json:"publicIpV6Region"`
	IPV6CountryCode              string  `json:"publicIpV6CountryCode"`
	Status                       int     `json:"status"`
	Weight                       int     `json:"weight"`
	PortRange                    string  `json:"portRange"`
	ExpiryTime                   int64   `json:"expiryTime"`
	RenewalCycle                 string  `json:"renewalCycle"`
	ExpiryReminderDismissed      int     `json:"expiryReminderDismissed"`
	ExpiryReminderDismissedUntil int64   `json:"expiryReminderDismissedUntil"`
	FlowResetTime                int     `json:"flowResetTime"`
	TrafficLimit                 int64   `json:"trafficLimit"`
	TrafficLimitMode             int     `json:"trafficLimitMode"`
	TotalInFlow                  int64   `json:"totalInFlow"`
	TotalOutFlow                 int64   `json:"totalOutFlow"`
	OnlineCount                  int64   `json:"onlineCount"`
	TCPConns                     int64   `json:"tcpConns"`
	UDPConns                     int64   `json:"udpConns"`
	NetInSpeed                   int64   `json:"netInSpeed"`
	NetOutSpeed                  int64   `json:"netOutSpeed"`
	NetInBytes                   int64   `json:"netInBytes"`
	NetOutBytes                  int64   `json:"netOutBytes"`
	PeriodNetInBytes             int64   `json:"periodNetInBytes"`
	PeriodNetOutBytes            int64   `json:"periodNetOutBytes"`
	ManualTrafficInBytes         int64   `json:"manualTrafficInBytes"`
	ManualTrafficOutBytes        int64   `json:"manualTrafficOutBytes"`
	Uptime                       int64   `json:"uptime"`
	PeriodRx                     int64   `json:"periodRx"`
	PeriodTx                     int64   `json:"periodTx"`
	CPUUsage                     float64 `json:"cpuUsage"`
	MemoryUsage                  float64 `json:"memoryUsage"`
	DiskUsage                    float64 `json:"diskUsage"`
	CPUCores                     int     `json:"cpuCores"`
	MemTotalBytes                int64   `json:"memTotalBytes"`
	DiskTotalBytes               int64   `json:"diskTotalBytes"`
	DiskFreeBytes                int64   `json:"diskFreeBytes"`
	CrossBorderStatus            string  `json:"crossBorderStatus"`
	CrossBorderError             string  `json:"crossBorderError"`
	CrossBorderCheckedAt         int64   `json:"crossBorderCheckedAt"`
	CrossBorderObservationUntil  int64   `json:"crossBorderObservationUntil"`
}

type monitorNodeInstanceGroupItem struct {
	ID            int64                            `json:"id"`
	Name          string                           `json:"name"`
	Status        int                              `json:"status"`
	TotalInSpeed  int64                            `json:"totalInSpeed"`
	TotalOutSpeed int64                            `json:"totalOutSpeed"`
	Members       []monitorNodeInstanceGroupMember `json:"members"`
}

type monitorPublicNodeInstanceGroupMember struct {
	NodeID                int64   `json:"nodeId"`
	NodeName              string  `json:"nodeName"`
	InstanceID            string  `json:"instanceId"`
	DisplayIndex          int     `json:"displayIndex"`
	DisplayName           string  `json:"displayName"`
	IPV4Region            string  `json:"publicIpV4Region"`
	IPV4CountryCode       string  `json:"publicIpV4CountryCode"`
	IPV6Region            string  `json:"publicIpV6Region"`
	IPV6CountryCode       string  `json:"publicIpV6CountryCode"`
	Status                int     `json:"status"`
	OnlineCount           int64   `json:"onlineCount"`
	TCPConns              int64   `json:"tcpConns"`
	UDPConns              int64   `json:"udpConns"`
	NetInSpeed            int64   `json:"netInSpeed"`
	NetOutSpeed           int64   `json:"netOutSpeed"`
	NetInBytes            int64   `json:"netInBytes"`
	NetOutBytes           int64   `json:"netOutBytes"`
	PeriodNetInBytes      int64   `json:"periodNetInBytes"`
	PeriodNetOutBytes     int64   `json:"periodNetOutBytes"`
	ManualTrafficInBytes  int64   `json:"manualTrafficInBytes"`
	ManualTrafficOutBytes int64   `json:"manualTrafficOutBytes"`
	Uptime                int64   `json:"uptime"`
	PeriodRx              int64   `json:"periodRx"`
	PeriodTx              int64   `json:"periodTx"`
	CPUUsage              float64 `json:"cpuUsage"`
	MemoryUsage           float64 `json:"memoryUsage"`
	DiskUsage             float64 `json:"diskUsage"`
	CPUCores              int     `json:"cpuCores"`
	MemTotalBytes         int64   `json:"memTotalBytes"`
	DiskTotalBytes        int64   `json:"diskTotalBytes"`
	DiskFreeBytes         int64   `json:"diskFreeBytes"`
}

type monitorPublicNodeInstanceGroupItem struct {
	ID            int64                                  `json:"id"`
	Name          string                                 `json:"name"`
	Status        int                                    `json:"status"`
	TotalInSpeed  int64                                  `json:"totalInSpeed"`
	TotalOutSpeed int64                                  `json:"totalOutSpeed"`
	Members       []monitorPublicNodeInstanceGroupMember `json:"members"`
}

func (h *Handler) monitorNodeInstanceGroupsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	scope, ok := h.resolveMonitorScope(w, r)
	if !ok {
		return
	}

	var nodeIDs []int64
	var err error
	if !scope.fullAccess {
		nodeIDs, err = h.getAccessibleNodeIDs(scope)
		if err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
		if len(nodeIDs) == 0 {
			response.WriteJSON(w, response.OK([]monitorNodeInstanceGroupItem{}))
			return
		}
	}

	rows, err := h.repo.ListMonitorNodeInstanceGroups(nodeIDs, true)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	regionByIP := resolveMonitorIPRegionMap(rows)

	groups := make([]monitorNodeInstanceGroupItem, 0)
	groupIndex := make(map[int64]int)
	seenMembers := make(map[int64]map[string]struct{})
	for _, row := range rows {
		idx, exists := groupIndex[row.NodeID]
		if !exists {
			groupIndex[row.NodeID] = len(groups)
			idx = len(groups)
			groups = append(groups, monitorNodeInstanceGroupItem{
				ID:      row.NodeID,
				Name:    row.NodeName,
				Status:  row.NodeStatus,
				Members: make([]monitorNodeInstanceGroupMember, 0),
			})
			seenMembers[row.NodeID] = make(map[string]struct{})
		}
		memberKey := strconv.FormatInt(row.NodeID, 10) + ":" + row.InstanceID
		if _, ok := seenMembers[row.NodeID][memberKey]; ok {
			continue
		}
		seenMembers[row.NodeID][memberKey] = struct{}{}
		v4Region := regionByIP[strings.TrimSpace(row.PublicIPV4)]
		v6Region := regionByIP[strings.TrimSpace(row.PublicIPV6)]
		member := monitorNodeInstanceGroupMember{
			NodeID:                       row.NodeID,
			NodeName:                     row.NodeName,
			NetworkRegion:                row.NetworkRegion,
			InstanceID:                   row.InstanceID,
			DisplayIndex:                 row.DisplayIndex,
			DisplayName:                  strings.TrimSpace(row.DisplayName),
			Remark:                       strings.TrimSpace(row.Remark),
			Hostname:                     row.Hostname,
			IntranetIP:                   row.IntranetIP,
			PublicIPV4:                   row.PublicIPV4,
			PublicIPV6:                   row.PublicIPV6,
			IPV4Region:                   v4Region.Region,
			IPV4CountryCode:              v4Region.CountryCode,
			IPV6Region:                   v6Region.Region,
			IPV6CountryCode:              v6Region.CountryCode,
			Status:                       row.Status,
			Weight:                       row.Weight,
			PortRange:                    row.PortRange,
			ExpiryTime:                   row.ExpiryTime,
			RenewalCycle:                 row.RenewalCycle,
			ExpiryReminderDismissed:      row.ExpiryReminderDismissed,
			ExpiryReminderDismissedUntil: row.ExpiryReminderDismissedUntil,
			FlowResetTime:                row.FlowResetTime,
			TrafficLimit:                 row.TrafficLimit,
			TrafficLimitMode:             row.TrafficLimitMode,
			TotalInFlow:                  row.TotalInFlow,
			TotalOutFlow:                 row.TotalOutFlow,
			OnlineCount:                  row.TCPConns + row.UDPConns,
			TCPConns:                     row.TCPConns,
			UDPConns:                     row.UDPConns,
			NetInSpeed:                   row.NetInSpeed,
			NetOutSpeed:                  row.NetOutSpeed,
			NetInBytes:                   row.NetInBytes,
			NetOutBytes:                  row.NetOutBytes,
			PeriodNetInBytes:             row.PeriodNetInBytes,
			PeriodNetOutBytes:            row.PeriodNetOutBytes,
			ManualTrafficInBytes:         row.ManualTrafficInBytes,
			ManualTrafficOutBytes:        row.ManualTrafficOutBytes,
			Uptime:                       row.Uptime,
			PeriodRx:                     row.PeriodRx,
			PeriodTx:                     row.PeriodTx,
			CPUUsage:                     row.CPUUsage,
			MemoryUsage:                  row.MemUsage,
			DiskUsage:                    row.DiskUsage,
			CPUCores:                     row.CPUCores,
			MemTotalBytes:                row.MemTotalBytes,
			DiskTotalBytes:               row.DiskTotalBytes,
			DiskFreeBytes:                row.DiskFreeBytes,
			CrossBorderStatus:            row.CrossBorderStatus,
			CrossBorderError:             row.CrossBorderError,
			CrossBorderCheckedAt:         row.CrossBorderCheckedAt,
			CrossBorderObservationUntil:  row.CrossBorderObservationUntil,
		}
		groups[idx].Members = append(groups[idx].Members, member)
		groups[idx].TotalInSpeed += row.NetInSpeed
		groups[idx].TotalOutSpeed += row.NetOutSpeed
	}

	response.WriteJSON(w, response.OK(groups))
}

func (h *Handler) monitorPublicNodeInstanceGroupsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	cfg, err := h.repo.GetConfigByName("login_monitor_link")
	if err != nil || cfg == nil || cfg.Value != "true" {
		response.WriteJSON(w, response.OK([]monitorPublicNodeInstanceGroupItem{}))
		return
	}

	rows, err := h.repo.ListMonitorNodeInstanceGroups(nil, false)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	regionByIP := resolveMonitorIPRegionMap(rows)

	groups := make([]monitorPublicNodeInstanceGroupItem, 0)
	groupIndex := make(map[int64]int)
	seenMembers := make(map[int64]map[string]struct{})
	for _, row := range rows {
		idx, exists := groupIndex[row.NodeID]
		if !exists {
			groupIndex[row.NodeID] = len(groups)
			idx = len(groups)
			groups = append(groups, monitorPublicNodeInstanceGroupItem{
				ID:      row.NodeID,
				Name:    row.NodeName,
				Status:  row.NodeStatus,
				Members: make([]monitorPublicNodeInstanceGroupMember, 0),
			})
			seenMembers[row.NodeID] = make(map[string]struct{})
		}
		memberKey := strconv.FormatInt(row.NodeID, 10) + ":" + row.InstanceID
		if _, ok := seenMembers[row.NodeID][memberKey]; ok {
			continue
		}
		seenMembers[row.NodeID][memberKey] = struct{}{}
		v4Region := regionByIP[strings.TrimSpace(row.PublicIPV4)]
		v6Region := regionByIP[strings.TrimSpace(row.PublicIPV6)]
		member := monitorPublicNodeInstanceGroupMember{
			NodeID:                row.NodeID,
			NodeName:              row.NodeName,
			InstanceID:            row.InstanceID,
			DisplayIndex:          row.DisplayIndex,
			DisplayName:           strings.TrimSpace(row.DisplayName),
			IPV4Region:            v4Region.Region,
			IPV4CountryCode:       v4Region.CountryCode,
			IPV6Region:            v6Region.Region,
			IPV6CountryCode:       v6Region.CountryCode,
			Status:                row.Status,
			OnlineCount:           row.TCPConns + row.UDPConns,
			TCPConns:              row.TCPConns,
			UDPConns:              row.UDPConns,
			NetInSpeed:            row.NetInSpeed,
			NetOutSpeed:           row.NetOutSpeed,
			NetInBytes:            row.NetInBytes,
			NetOutBytes:           row.NetOutBytes,
			PeriodNetInBytes:      row.PeriodNetInBytes,
			PeriodNetOutBytes:     row.PeriodNetOutBytes,
			ManualTrafficInBytes:  row.ManualTrafficInBytes,
			ManualTrafficOutBytes: row.ManualTrafficOutBytes,
			Uptime:                row.Uptime,
			PeriodRx:              row.PeriodRx,
			PeriodTx:              row.PeriodTx,
			CPUUsage:              row.CPUUsage,
			MemoryUsage:           row.MemUsage,
			DiskUsage:             row.DiskUsage,
			CPUCores:              row.CPUCores,
			MemTotalBytes:         row.MemTotalBytes,
			DiskTotalBytes:        row.DiskTotalBytes,
			DiskFreeBytes:         row.DiskFreeBytes,
		}
		groups[idx].Members = append(groups[idx].Members, member)
		groups[idx].TotalInSpeed += row.NetInSpeed
		groups[idx].TotalOutSpeed += row.NetOutSpeed
	}

	response.WriteJSON(w, response.OK(groups))
}

func (h *Handler) handleNodeMetrics(w http.ResponseWriter, r *http.Request, nodeIDStr string, scope *monitorScope) {
	nodeID, err := strconv.ParseInt(nodeIDStr, 10, 64)
	if err != nil || nodeID <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的节点ID"))
		return
	}
	if !h.checkNodeAccess(scope, nodeID) {
		response.WriteJSON(w, response.Err(403, "你没有该节点的权限"))
		return
	}

	now := time.Now().UnixMilli()
	startMs := now - defaultMetricsRangeMs
	endMs := now

	if s := r.URL.Query().Get("start"); s != "" {
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			startMs = v
		}
	}
	if e := r.URL.Query().Get("end"); e != "" {
		if v, err := strconv.ParseInt(e, 10, 64); err == nil {
			endMs = v
		}
	}
	if startMs <= 0 || endMs <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的时间范围"))
		return
	}
	if endMs < startMs {
		response.WriteJSON(w, response.ErrDefault("无效的时间范围"))
		return
	}
	if endMs-startMs > maxMetricsRangeMs {
		response.WriteJSON(w, response.ErrDefault("时间范围过大"))
		return
	}

	instanceID := strings.TrimSpace(r.URL.Query().Get("instanceId"))
	metrics, err := h.repo.GetNodeMetrics(nodeID, startMs, endMs, instanceID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OK(metrics))
}

func (h *Handler) handleNodeMetricsLatest(w http.ResponseWriter, _ *http.Request, nodeIDStr string, scope *monitorScope) {
	nodeID, err := strconv.ParseInt(nodeIDStr, 10, 64)
	if err != nil || nodeID <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的节点ID"))
		return
	}
	if !h.checkNodeAccess(scope, nodeID) {
		response.WriteJSON(w, response.Err(403, "你没有该节点的权限"))
		return
	}

	metric, err := h.repo.GetLatestNodeMetric(nodeID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if metric == nil {
		response.WriteJSON(w, response.OK(nil))
		return
	}

	response.WriteJSON(w, response.OK(metric))
}

func (h *Handler) monitorTunnelQualityHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	scope, ok := h.resolveMonitorScope(w, r)
	if !ok {
		return
	}

	var qualities []model.TunnelQuality
	var err error
	if scope.fullAccess {
		// Try in-memory cache first
		if h.qualityProber != nil {
			items := h.qualityProber.GetAll()
			if len(items) > 0 {
				response.WriteJSON(w, response.OK(items))
				return
			}
		}
		qualities, err = h.repo.GetLatestTunnelQualities()
	} else {
		tunnelIDs, idsErr := h.getAccessibleTunnelIDs(scope)
		if idsErr != nil {
			response.WriteJSON(w, response.Err(-2, idsErr.Error()))
			return
		}
		if len(tunnelIDs) == 0 {
			response.WriteJSON(w, response.OK([]tunnelQualitySnapshot{}))
			return
		}
		qualities, err = h.repo.GetLatestTunnelQualitiesByTunnelIDs(tunnelIDs)
	}
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	snapshots := make([]tunnelQualitySnapshot, 0, len(qualities))
	for _, q := range qualities {
		snapshots = append(snapshots, tunnelQualitySnapshot{
			TunnelID:           q.TunnelID,
			EntryToExitLatency: q.EntryToExitLatency,
			ExitToBingLatency:  q.ExitToBingLatency,
			EntryToExitLoss:    q.EntryToExitLoss,
			ExitToBingLoss:     q.ExitToBingLoss,
			Success:            q.Success == 1,
			ErrorMessage:       q.ErrorMessage,
			Timestamp:          q.Timestamp,
		})
	}
	response.WriteJSON(w, response.OK(snapshots))
}

// monitorTunnelQualityHistory returns quality probe history for charting.
// GET /api/v1/monitor/tunnels/{id}/quality?start=...&end=...
// Mirrors monitorTunnelMetrics / monitorServiceResultsHandler pattern.
func (h *Handler) monitorTunnelQualityHistory(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	scope, ok := h.resolveMonitorScope(w, r)
	if !ok {
		return
	}

	tunnelIDStr := extractPathParam(r.URL.Path, "/api/v1/monitor/tunnels/", "/quality")
	tunnelID, err := strconv.ParseInt(tunnelIDStr, 10, 64)
	if err != nil || tunnelID <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的隧道ID"))
		return
	}
	if err := h.ensureTunnelPermission(scope.userID, scope.roleID, tunnelID); err != nil {
		response.WriteJSON(w, response.Err(403, "你没有该隧道的权限"))
		return
	}

	now := time.Now().UnixMilli()
	startMs := now - defaultMetricsRangeMs
	endMs := now

	if s := r.URL.Query().Get("start"); s != "" {
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			startMs = v
		}
	}
	if e := r.URL.Query().Get("end"); e != "" {
		if v, err := strconv.ParseInt(e, 10, 64); err == nil {
			endMs = v
		}
	}
	if startMs <= 0 || endMs <= 0 || endMs < startMs {
		response.WriteJSON(w, response.ErrDefault("无效的时间范围"))
		return
	}
	if endMs-startMs > maxMetricsRangeMs {
		response.WriteJSON(w, response.ErrDefault("时间范围过大"))
		return
	}

	results, err := h.repo.GetTunnelQualityHistory(tunnelID, startMs, endMs)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OK(results))
}

func (h *Handler) monitorTunnelMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	scope, ok := h.resolveMonitorScope(w, r)
	if !ok {
		return
	}

	path := r.URL.Path
	prefix := "/api/v1/monitor/tunnels/"
	if !strings.HasPrefix(path, prefix) {
		response.WriteJSON(w, response.ErrDefault("无效的路径"))
		return
	}

	rest := strings.TrimPrefix(path, prefix)

	// Route: /api/v1/monitor/tunnels/{id}/quality
	if strings.HasSuffix(rest, "/quality") {
		h.monitorTunnelQualityHistory(w, r)
		return
	}

	// Route: /api/v1/monitor/tunnels/{id}/metrics (original)
	tunnelIDStr := extractPathParam(path, prefix, "/metrics")
	tunnelID, err := strconv.ParseInt(tunnelIDStr, 10, 64)
	if err != nil || tunnelID <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的隧道ID"))
		return
	}
	if err := h.ensureTunnelPermission(scope.userID, scope.roleID, tunnelID); err != nil {
		response.WriteJSON(w, response.Err(403, "你没有该隧道的权限"))
		return
	}

	now := time.Now().UnixMilli()
	startMs := now - defaultMetricsRangeMs
	endMs := now

	if s := r.URL.Query().Get("start"); s != "" {
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			startMs = v
		}
	}
	if e := r.URL.Query().Get("end"); e != "" {
		if v, err := strconv.ParseInt(e, 10, 64); err == nil {
			endMs = v
		}
	}
	if startMs <= 0 || endMs <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的时间范围"))
		return
	}
	if endMs < startMs {
		response.WriteJSON(w, response.ErrDefault("无效的时间范围"))
		return
	}
	if endMs-startMs > maxMetricsRangeMs {
		response.WriteJSON(w, response.ErrDefault("时间范围过大"))
		return
	}

	metrics, err := h.repo.GetTunnelMetricsAggregated(tunnelID, startMs, endMs)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OK(metrics))
}

func (h *Handler) monitorServiceListHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	scope, ok := h.resolveMonitorScope(w, r)
	if !ok {
		return
	}

	var monitors []model.ServiceMonitor
	var err error
	if scope.fullAccess {
		monitors, err = h.repo.ListServiceMonitors()
	} else {
		nodeIDs, idsErr := h.getAccessibleNodeIDs(scope)
		if idsErr != nil {
			response.WriteJSON(w, response.Err(-2, idsErr.Error()))
			return
		}
		monitors, err = h.repo.ListServiceMonitorsByNodeIDs(nodeIDs)
	}
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OK(monitors))
}

type createServiceMonitorRequest struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Target      string `json:"target"`
	IntervalSec int    `json:"intervalSec"`
	TimeoutSec  int    `json:"timeoutSec"`
	NodeID      int64  `json:"nodeId"`
	Enabled     *int   `json:"enabled"`
}

func (h *Handler) monitorServiceCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	if !h.ensureMonitoringAccess(w, r) {
		return
	}

	var req createServiceMonitorRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		response.WriteJSON(w, response.ErrDefault("名称不能为空"))
		return
	}

	monitorType := strings.ToLower(strings.TrimSpace(req.Type))
	if monitorType != "tcp" && monitorType != "icmp" {
		response.WriteJSON(w, response.ErrDefault("类型必须是 tcp 或 icmp"))
		return
	}

	target := strings.TrimSpace(req.Target)
	if target == "" {
		response.WriteJSON(w, response.ErrDefault("目标地址不能为空"))
		return
	}

	limits := h.resolveServiceMonitorLimits()

	intervalSec := req.IntervalSec
	if intervalSec <= 0 {
		intervalSec = limits.DefaultIntervalSec
	}
	if intervalSec < limits.MinIntervalSec {
		intervalSec = limits.MinIntervalSec
	}

	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = limits.DefaultTimeoutSec
	}
	if timeoutSec < limits.MinTimeoutSec {
		timeoutSec = limits.MinTimeoutSec
	}
	if timeoutSec > limits.MaxTimeoutSec {
		timeoutSec = limits.MaxTimeoutSec
	}

	enabled := 1
	if req.Enabled != nil {
		if *req.Enabled == 0 || *req.Enabled == 1 {
			enabled = *req.Enabled
		}
	}

	now := time.Now().UnixMilli()
	if req.NodeID > 0 {
		n, err := h.repo.GetNodeByID(req.NodeID)
		if err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
		if n == nil {
			response.WriteJSON(w, response.ErrDefault("节点不存在"))
			return
		}
	}
	m := &model.ServiceMonitor{
		Name:        name,
		Type:        monitorType,
		Target:      target,
		IntervalSec: intervalSec,
		TimeoutSec:  timeoutSec,
		NodeID:      req.NodeID,
		Enabled:     enabled,
		CreatedTime: now,
		UpdatedTime: now,
	}
	if m.Type == "icmp" && m.NodeID <= 0 {
		response.WriteJSON(w, response.ErrDefault("ICMP 监控必须选择执行节点"))
		return
	}
	// enabled is already normalized above.

	if err := h.repo.CreateServiceMonitor(m); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OK(m))
}

type updateServiceMonitorRequest struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Target      string `json:"target"`
	IntervalSec int    `json:"intervalSec"`
	TimeoutSec  int    `json:"timeoutSec"`
	NodeID      *int64 `json:"nodeId"`
	Enabled     *int   `json:"enabled"`
}

func (h *Handler) monitorServiceUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	if !h.ensureMonitoringAccess(w, r) {
		return
	}

	var req updateServiceMonitorRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}

	if req.ID <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的监控ID"))
		return
	}

	existing, err := h.repo.GetServiceMonitor(req.ID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if existing == nil {
		response.WriteJSON(w, response.ErrDefault("监控不存在"))
		return
	}

	name := strings.TrimSpace(req.Name)
	if name != "" {
		existing.Name = name
	}

	monitorType := strings.ToLower(strings.TrimSpace(req.Type))
	if monitorType == "tcp" || monitorType == "icmp" {
		existing.Type = monitorType
	}

	target := strings.TrimSpace(req.Target)
	if target != "" {
		existing.Target = target
	}

	limits := h.resolveServiceMonitorLimits()

	if req.IntervalSec > 0 {
		intervalSec := req.IntervalSec
		if intervalSec < limits.MinIntervalSec {
			intervalSec = limits.MinIntervalSec
		}
		existing.IntervalSec = intervalSec
	}
	if req.TimeoutSec > 0 {
		timeoutSec := req.TimeoutSec
		if timeoutSec < limits.MinTimeoutSec {
			timeoutSec = limits.MinTimeoutSec
		}
		if timeoutSec > limits.MaxTimeoutSec {
			timeoutSec = limits.MaxTimeoutSec
		}
		existing.TimeoutSec = timeoutSec
	}

	if req.NodeID != nil {
		existing.NodeID = *req.NodeID
	}
	if req.Enabled != nil {
		if *req.Enabled == 0 || *req.Enabled == 1 {
			existing.Enabled = *req.Enabled
		}
	}

	existing.UpdatedTime = time.Now().UnixMilli()
	if existing.Type == "icmp" && existing.NodeID <= 0 {
		response.WriteJSON(w, response.ErrDefault("ICMP 监控必须选择执行节点"))
		return
	}
	if existing.NodeID > 0 {
		n, err := h.repo.GetNodeByID(existing.NodeID)
		if err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
		if n == nil {
			response.WriteJSON(w, response.ErrDefault("节点不存在"))
			return
		}
	}

	if err := h.repo.UpdateServiceMonitor(existing); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OK(existing))
}

type deleteServiceMonitorRequest struct {
	ID int64 `json:"id"`
}

func (h *Handler) monitorServiceDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	if !h.ensureMonitoringAccess(w, r) {
		return
	}

	var req deleteServiceMonitorRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}

	if req.ID <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的监控ID"))
		return
	}

	if err := h.repo.DeleteServiceMonitor(req.ID); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OKEmpty())
}

func (h *Handler) monitorServiceRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	if !h.ensureMonitoringAccess(w, r) {
		return
	}
	if h.healthCheck == nil {
		response.WriteJSON(w, response.ErrDefault("监控服务不可用"))
		return
	}

	var req deleteServiceMonitorRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}
	if req.ID <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的监控ID"))
		return
	}

	m, err := h.repo.GetServiceMonitor(req.ID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if m == nil {
		response.WriteJSON(w, response.OK([]model.ServiceMonitorResult{}))
		return
	}

	res, err := h.healthCheck.RunOnce(m)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if err := h.repo.InsertServiceMonitorResult(res); err != nil {
		log.Printf("monitoring write failed op=service_monitor_result.manual_insert monitor_id=%d err=%v", res.MonitorID, err)
	}
	response.WriteJSON(w, response.OK(res))
}

func (h *Handler) monitorServiceResultsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	scope, ok := h.resolveMonitorScope(w, r)
	if !ok {
		return
	}

	monitorIDStr := extractPathParam(r.URL.Path, "/api/v1/monitor/services/", "/results")
	monitorID, err := strconv.ParseInt(monitorIDStr, 10, 64)
	if err != nil || monitorID <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的监控ID"))
		return
	}

	// Check the service monitor belongs to an accessible node
	m, err := h.repo.GetServiceMonitor(monitorID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if m == nil {
		response.WriteJSON(w, response.OK([]model.ServiceMonitorResult{}))
		return
	}
	if !scope.fullAccess && !h.checkNodeAccess(scope, m.NodeID) {
		response.WriteJSON(w, response.Err(403, "你没有该监控的权限"))
		return
	}

	// If start/end time range is provided, use time-based query (mirrors node metrics / tunnel quality pattern).
	startStr := r.URL.Query().Get("start")
	endStr := r.URL.Query().Get("end")
	if startStr != "" && endStr != "" {
		startMs, err1 := strconv.ParseInt(startStr, 10, 64)
		endMs, err2 := strconv.ParseInt(endStr, 10, 64)
		if err1 != nil || err2 != nil || startMs <= 0 || endMs <= 0 || endMs < startMs {
			response.WriteJSON(w, response.ErrDefault("无效的时间范围"))
			return
		}
		if endMs-startMs > maxMetricsRangeMs {
			response.WriteJSON(w, response.ErrDefault("时间范围过大"))
			return
		}
		results, err := h.repo.GetServiceMonitorResultsByTimeRange(monitorID, startMs, endMs)
		if err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
		response.WriteJSON(w, response.OK(results))
		return
	}

	// Fallback: count-based limit query (backward compat).
	limit := 100
	if l := r.URL.Query().Get("limit"); l != "" {
		if v, err := strconv.Atoi(l); err == nil && v > 0 && v <= 1000 {
			limit = v
		}
	}

	results, err := h.repo.GetServiceMonitorResults(monitorID, limit)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	response.WriteJSON(w, response.OK(results))
}

func (h *Handler) monitorServiceLatestResultsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	scope, ok := h.resolveMonitorScope(w, r)
	if !ok {
		return
	}

	if scope.fullAccess {
		// Try in-memory cache first (updated every 1s)
		if h.healthCheck != nil {
			cached := h.healthCheck.GetLatestCached()
			if len(cached) > 0 {
				response.WriteJSON(w, response.OK(cached))
				return
			}
		}
		// Fallback to database
		results, err := h.repo.GetLatestServiceMonitorResults()
		if err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
		response.WriteJSON(w, response.OK(results))
		return
	}

	nodeIDs, idsErr := h.getAccessibleNodeIDs(scope)
	if idsErr != nil {
		response.WriteJSON(w, response.Err(-2, idsErr.Error()))
		return
	}
	if len(nodeIDs) == 0 {
		response.WriteJSON(w, response.OK([]model.ServiceMonitorResult{}))
		return
	}
	results, err := h.repo.GetLatestServiceMonitorResultsByNodeIDs(nodeIDs)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	response.WriteJSON(w, response.OK(results))
}

func (h *Handler) monitorServiceLimitsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	if !h.ensureMonitoringAccess(w, r) {
		return
	}
	response.WriteJSON(w, response.OK(h.resolveServiceMonitorLimits()))
}

func extractPathParam(path, prefix, suffix string) string {
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	rest := strings.TrimPrefix(path, prefix)
	if suffix != "" {
		rest = strings.TrimSuffix(rest, suffix)
	}
	return rest
}

type monitorAccessData struct {
	Allowed    bool   `json:"allowed"`
	FullAccess bool   `json:"fullAccess,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// monitorAccessHandler is a lightweight capability check for frontend navigation.
// It does NOT replace authorization on the actual monitoring endpoints.
func (h *Handler) monitorAccessHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	userID, roleID, err := userRoleFromRequest(r)
	if err != nil {
		response.WriteJSON(w, response.Err(401, "未登录或token已过期"))
		return
	}
	if roleID == 0 {
		response.WriteJSON(w, response.OK(monitorAccessData{Allowed: true, FullAccess: true}))
		return
	}

	perm, err := h.repo.GetMonitorPermission(userID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	data := monitorAccessData{Allowed: perm != nil}
	if perm != nil {
		data.FullAccess = perm.FullAccess == 1
	}
	if !data.Allowed {
		data.Reason = "need_admin_grant"
	}
	response.WriteJSON(w, response.OK(data))
}

type monitorScope struct {
	userID     int64
	roleID     int
	fullAccess bool
}

func (h *Handler) ensureAdminAccess(w http.ResponseWriter, r *http.Request) bool {
	_, roleID, err := userRoleFromRequest(r)
	if err != nil {
		response.WriteJSON(w, response.Err(401, "未登录或token已过期"))
		return false
	}
	if roleID != 0 {
		response.WriteJSON(w, response.Err(403, "权限不足，仅管理员可操作"))
		return false
	}
	return true
}

func (h *Handler) ensureMonitoringAccess(w http.ResponseWriter, r *http.Request) bool {
	_, ok := h.resolveMonitorScope(w, r)
	return ok
}

func (h *Handler) resolveMonitorScope(w http.ResponseWriter, r *http.Request) (*monitorScope, bool) {
	userID, roleID, err := userRoleFromRequest(r)
	if err != nil {
		response.WriteJSON(w, response.Err(401, "未登录或token已过期"))
		return nil, false
	}
	if roleID == 0 {
		return &monitorScope{userID: userID, roleID: roleID, fullAccess: true}, true
	}
	perm, err := h.repo.GetMonitorPermission(userID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return nil, false
	}
	if perm == nil {
		response.WriteJSON(w, response.Err(403, "权限不足：当前账户非管理员，且未被授予监控权限。请联系管理员在用户管理中授权监控权限。"))
		return nil, false
	}
	return &monitorScope{userID: userID, roleID: roleID, fullAccess: perm.FullAccess == 1}, true
}

func (h *Handler) getAccessibleTunnelIDs(scope *monitorScope) ([]int64, error) {
	if scope.fullAccess {
		return nil, nil
	}
	return h.repo.ListUserTunnelIDSet(scope.userID)
}

func (h *Handler) getAccessibleNodeIDs(scope *monitorScope) ([]int64, error) {
	if scope.fullAccess {
		return nil, nil
	}
	tunnelIDs, err := h.repo.ListUserTunnelIDSet(scope.userID)
	if err != nil {
		return nil, err
	}
	if len(tunnelIDs) == 0 {
		return []int64{}, nil
	}
	return h.repo.ListNodeIDsByTunnelIDs(tunnelIDs)
}

func (h *Handler) checkNodeAccess(scope *monitorScope, nodeID int64) bool {
	if scope.fullAccess {
		return true
	}
	nodeIDs, err := h.getAccessibleNodeIDs(scope)
	if err != nil {
		return false
	}
	for _, id := range nodeIDs {
		if id == nodeID {
			return true
		}
	}
	return false
}

func (h *Handler) monitorPermissionList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	if !h.ensureAdminAccess(w, r) {
		return
	}

	items, err := h.repo.ListMonitorPermissions()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	response.WriteJSON(w, response.OK(items))
}

type monitorPermissionMutationRequest struct {
	UserID     int64 `json:"userId"`
	FullAccess *int  `json:"fullAccess,omitempty"`
}

func (h *Handler) monitorPermissionAssign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	if !h.ensureAdminAccess(w, r) {
		return
	}

	var req monitorPermissionMutationRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}
	if req.UserID <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的用户ID"))
		return
	}

	u, err := h.repo.GetUserByID(req.UserID)
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if u == nil {
		response.WriteJSON(w, response.ErrDefault("用户不存在"))
		return
	}

	now := time.Now().UnixMilli()
	if err := h.repo.InsertMonitorPermission(req.UserID, now); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	fa := 0
	if req.FullAccess != nil {
		fa = *req.FullAccess
	}
	if fa == 0 || fa == 1 {
		if err := h.repo.UpdateMonitorPermissionFullAccess(req.UserID, fa); err != nil {
			response.WriteJSON(w, response.Err(-2, err.Error()))
			return
		}
	}
	response.WriteJSON(w, response.OKEmpty())
}

type monitorPublicNodeListItem struct {
	ID          int64  `json:"id"`
	Inx         int    `json:"inx"`
	Name        string `json:"name"`
	Status      int    `json:"status"`
	Version     string `json:"version"`
	UpdatedTime int64  `json:"updatedTime"`
}

func (h *Handler) monitorPublicNodeListHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	cfg, err := h.repo.GetConfigByName("login_monitor_link")
	if err != nil || cfg == nil || cfg.Value != "true" {
		response.WriteJSON(w, response.OK([]monitorPublicNodeListItem{}))
		return
	}

	nodes, err := h.repo.ListMonitorNodes()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	items := make([]monitorPublicNodeListItem, 0, len(nodes))
	for _, n := range nodes {
		updated := int64(0)
		if n.UpdatedTime.Valid {
			updated = n.UpdatedTime.Int64
		}
		items = append(items, monitorPublicNodeListItem{
			ID:          n.ID,
			Inx:         n.Inx,
			Name:        n.Name,
			Status:      n.Status,
			Version:     n.Version.String,
			UpdatedTime: updated,
		})
	}

	response.WriteJSON(w, response.OK(items))
}

type monitorPublicNodeMetricsItem struct {
	ID          int64   `json:"id"`
	Inx         int     `json:"inx"`
	Name        string  `json:"name"`
	Status      int     `json:"status"`
	Version     string  `json:"version"`
	UpdatedTime int64   `json:"updatedTime"`
	CPUUsage    float64 `json:"cpuUsage"`
	MemUsage    float64 `json:"memoryUsage"`
	DiskUsage   float64 `json:"diskUsage"`
	NetInSpeed  int64   `json:"netInSpeed"`
	NetOutSpeed int64   `json:"netOutSpeed"`
	NetInBytes  int64   `json:"netInBytes"`
	NetOutBytes int64   `json:"netOutBytes"`
	Uptime      int64   `json:"uptime"`
	TCPConns    int64   `json:"tcpConns"`
	Load1       float64 `json:"load1"`
}

func (h *Handler) monitorPublicNodeMetricsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	cfg, err := h.repo.GetConfigByName("login_monitor_link")
	if err != nil || cfg == nil || cfg.Value != "true" {
		response.WriteJSON(w, response.OK([]monitorPublicNodeMetricsItem{}))
		return
	}

	nodes, err := h.repo.ListMonitorNodes()
	if err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}

	items := make([]monitorPublicNodeMetricsItem, 0, len(nodes))
	for _, n := range nodes {
		updated := int64(0)
		if n.UpdatedTime.Valid {
			updated = n.UpdatedTime.Int64
		}

		item := monitorPublicNodeMetricsItem{
			ID:          n.ID,
			Inx:         n.Inx,
			Name:        n.Name,
			Status:      n.Status,
			Version:     n.Version.String,
			UpdatedTime: updated,
		}

		metric, err := h.repo.GetLatestNodeMetric(n.ID)
		if err == nil && metric != nil {
			item.CPUUsage = metric.CPUUsage
			item.MemUsage = metric.MemUsage
			item.DiskUsage = metric.DiskUsage
			item.NetInSpeed = metric.NetInSpeed
			item.NetOutSpeed = metric.NetOutSpeed
			item.NetInBytes = metric.NetInBytes
			item.NetOutBytes = metric.NetOutBytes
			item.Uptime = metric.Uptime
			item.TCPConns = metric.TCPConns
			item.Load1 = metric.Load1
		}

		items = append(items, item)
	}

	response.WriteJSON(w, response.OK(items))
}

func (h *Handler) monitorPermissionRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}
	if !h.ensureAdminAccess(w, r) {
		return
	}

	var req monitorPermissionMutationRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}
	if req.UserID <= 0 {
		response.WriteJSON(w, response.ErrDefault("无效的用户ID"))
		return
	}

	if err := h.repo.DeleteMonitorPermission(req.UserID); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	response.WriteJSON(w, response.OKEmpty())
}
