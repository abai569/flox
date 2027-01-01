package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	httpmw "go-backend/internal/http/middleware"
	"go-backend/internal/http/response"
	"go-backend/internal/middleware"
)

func (h *Handler) licenseConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		response.WriteJSON(w, response.ErrDefault("请求失败"))
		return
	}

	var req struct {
		LicenseKey     string `json:"license_key"`
		Domain         string `json:"domain"`
		HmacKey        string `json:"hmac_key"`
		ActualDomain   string `json:"actual_domain"`
		ActualProtocol string `json:"actual_protocol"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		response.WriteJSON(w, response.ErrDefault("请求参数错误"))
		return
	}

	if req.Domain == "" {
		response.WriteJSON(w, response.ErrDefault("面板域名不能为空"))
		return
	}

	// 校验：实际访问域名必须与填写域名一致（无论 HTTP/HTTPS）
	// 通过 IP:端口 直接访问时跳过，保证域名被墙/失效后仍可重新绑定正式域名。
	if !httpmw.IsDirectIPAccess(r) && req.ActualDomain != req.Domain {
		response.WriteJSON(w, response.ErrDefault("实际访问域名与填写域名不一致"))
		return
	}

	// 非 HTTPS 访问记录警告，但不阻断（域名校验已确保访问域名与填写的域名一致）
	if req.ActualProtocol != "https:" {
		log.Println("⚠️ 授权配置通过 HTTP 保存，建议配置 HTTPS 访问面板")
	}

	const defaultLicenseServerURL = "https://sq.abai.eu.org"
	url := defaultLicenseServerURL
	if os.Getenv("LICENSE_SERVER_URL") != "" {
		url = os.Getenv("LICENSE_SERVER_URL")
	}

	now := time.Now().UnixMilli()

	// 授权码为空时自动生成7天体验授权
	actualLicenseKey := strings.TrimSpace(req.LicenseKey)
	if actualLicenseKey != "" {
		activatedLicenseKey, activationErr := requestActivationLicense(url, actualLicenseKey, req.Domain)
		if activationErr == nil {
			// 兑换码兑换成功：保存授权服务器返回的正式 UUID 授权码
			actualLicenseKey = activatedLicenseKey
		} else {
			// 兑换失败不能直接把输入当授权码保存：先确认输入本身是否已是授权服务器上的
			// 正式授权码（UUID），否则直接报错，避免用无效值覆盖已保存的 license_key。
			exists, _, verifyErr := checkLicenseKey(url, actualLicenseKey, req.Domain)
			if verifyErr != nil {
				response.WriteJSON(w, response.ErrDefault("授权服务器连接失败: "+verifyErr.Error()))
				return
			}
			if !exists {
				response.WriteJSON(w, response.ErrDefault(activationErr.Error()))
				return
			}
		}
	}
	if actualLicenseKey == "" {
		// 优先检查本地是否已有授权，避免重复生成
		existingDomainCfg, _ := h.repo.GetConfigByName("server_domain")
		existingKeyCfg, _ := h.repo.GetConfigByName("license_key")

		if existingDomainCfg != nil && existingDomainCfg.Value == req.Domain {
			if existingKeyCfg != nil && existingKeyCfg.Value != "" {
				// 修复：检查本地旧 Key 是否还有效
				if !isLicenseKeyValid(url, existingKeyCfg.Value, req.Domain) {
					log.Println("⚠️ 本地缓存的授权已失效，将申请新体验授权")
				} else {
					actualLicenseKey = existingKeyCfg.Value
				}
			}
		}

		// 如果没有本地缓存的授权（或已失效），则向远程请求体验授权
		if actualLicenseKey == "" {
			trialKey, err := requestTrialLicense(url, req.Domain)
			if err != nil {
				response.WriteJSON(w, response.ErrDefault("获取体验授权失败: "+err.Error()))
				return
			}
			actualLicenseKey = trialKey
		}
	}

	if err := h.repo.UpsertConfig("license_key", actualLicenseKey, now); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if err := h.repo.UpsertConfig("server_domain", req.Domain, now); err != nil {
		response.WriteJSON(w, response.Err(-2, err.Error()))
		return
	}
	if err := h.repo.UpsertConfig("panel_protocol", strings.TrimSuffix(strings.ToLower(strings.TrimSpace(req.ActualProtocol)), ":"), now); err != nil {
		log.Printf("sync config panel_protocol failed: %v", err)
	}

	if err := h.repo.UpsertConfig("license_server_url", url, now); err != nil {
		log.Printf("⚠️ sync config license_server_url failed: %v", err)
	}

	accessDomain := req.ActualDomain
	// IP:端口 直连配置时，验证请求统一使用正式域名，避免 access_domain 带 IP 导致误判。
	if httpmw.IsDirectIPAccess(r) {
		accessDomain = req.Domain
	}
	middleware.UpdateCheckParams(url, actualLicenseKey, req.Domain, accessDomain, req.ActualProtocol)

	// 修改 HMAC 密钥（非空才保存），并立即生效
	if req.HmacKey != "" {
		if err := h.repo.UpsertConfig("hmac_key", req.HmacKey, now); err != nil {
			log.Printf("⚠️ sync config hmac_key failed: %v", err)
		}
		os.Setenv("HMAC_SECRET_KEY", req.HmacKey)
	}

	// 同步验证授权，立即返回结果
	middleware.ForceSyncCheck()
	valid, _, reason, _ := middleware.GetLicenseState()

	go func() {
		if err := UpdateEnvFile(actualLicenseKey, req.Domain, url, req.HmacKey); err != nil {
			log.Printf("⚠️ failed to write .env persistence: %v", err)
		}
	}()

	response.WriteJSON(w, response.OK(map[string]interface{}{
		"valid":  valid,
		"reason": reason,
	}))
}

var licenseHTTPClient = &http.Client{Timeout: 10 * time.Second}

func requestActivationLicense(serverURL, code, domain string) (string, error) {
	body, _ := json.Marshal(map[string]string{
		"code":   code,
		"domain": domain,
	})
	resp, err := licenseHTTPClient.Post(serverURL+"/api/activate", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var errResp struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&errResp)
		if msg := strings.TrimSpace(errResp.Error); msg != "" {
			return "", errors.New(msg)
		}
		return "", errors.New("激活请求失败")
	}

	var result struct {
		LicenseKey string `json:"license_key"`
		ExpireTime int64  `json:"expire_time"`
		Domain     string `json:"domain"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.LicenseKey == "" {
		return "", errors.New("activation response missing license key")
	}
	return result.LicenseKey, nil
}

// checkLicenseKey 查询输入是否已经是授权服务器上的正式授权码。
// 返回 exists=false 仅当授权服务器明确返回「授权码不存在」；
// 过期、禁用、域名不匹配等仍视为授权码存在，交由后续验证返回准确原因。
func checkLicenseKey(serverURL, licenseKey, domain string) (bool, string, error) {
	body, _ := json.Marshal(map[string]string{
		"license_key":     licenseKey,
		"domain":          domain,
		"access_domain":   domain,
		"access_protocol": "https:",
	})
	resp, err := licenseHTTPClient.Post(serverURL+"/api/verify", "application/json", bytes.NewReader(body))
	if err != nil {
		return false, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false, "", errors.New("授权服务器响应异常")
	}

	var result struct {
		Valid  bool   `json:"valid"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false, "", err
	}
	if result.Valid {
		return true, "", nil
	}
	if result.Reason == "授权码不存在" {
		return false, result.Reason, nil
	}
	return true, result.Reason, nil
}

// isLicenseKeyValid checks if a license key is still valid by calling the verify API.
func isLicenseKeyValid(serverURL, licenseKey, domain string) bool {
	body, _ := json.Marshal(map[string]string{
		"license_key": licenseKey,
		"domain":      domain,
	})
	resp, err := licenseHTTPClient.Post(serverURL+"/api/verify", "application/json", bytes.NewReader(body))
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	var result struct {
		Valid bool `json:"valid"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return false
	}
	return result.Valid
}

func requestTrialLicense(serverURL, domain string) (string, error) {
	body, _ := json.Marshal(map[string]string{"domain": domain})
	resp, err := licenseHTTPClient.Post(serverURL+"/api/trial", "application/json", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	var result struct {
		LicenseKey string `json:"license_key"`
		Error      string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if result.Error != "" {
		return "", errors.New(result.Error)
	}
	return result.LicenseKey, nil
}
