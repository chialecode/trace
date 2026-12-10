package douyin

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/douyin/sign"
)

const (
	// StoryFilterReason is the filter_detail.filter_reason returned by Douyin Web
	// aweme/detail for Story25 (日常) works, which require the cookieless App detail fallback.
	StoryFilterReason = "story_25_filter"

	defaultAppDeviceRegisterEndpoint = "https://log.snssdk.com/service/2/device_register/"
	defaultAppAwemeDetailEndpoint    = "https://api.amemv.com/aweme/v1/aweme/detail/"

	appRegisterHost = "log.snssdk.com"
	appDetailHost   = "api.amemv.com"

	appAID                = 1128
	appVersionCode        = 390500
	appVersionName        = "39.5.0"
	appChannel            = "wandoujia_aweme"
	appOSVersion          = "13"
	appOSAPI              = 33
	appDeviceModel        = "Pixel 6"
	appDeviceBrand        = "google"
	appDPI                = 420
	appResolutionQuery    = "1080*2400"
	appResolutionBody     = "1080x2400"
	appSDKVersion         = "2"
	appPassportSDKVersion = "203226"

	appUserAgent = "com.ss.android.ugc.aweme/390500 (Linux; U; Android 13; zh_CN; Pixel 6; Build/TQ3A.230805.001; Cronet/TTNetVersion:6b6f6e6e 2024-04-10 QuicVersion:47946d2a 2024-03-28)"

	appRegisterMaxBodyBytes     = 64 * 1024
	appFallbackCooldownDuration = 10 * time.Minute
)

// appDeviceIdentity holds an ephemeral anonymous Android device registration
// cached strictly in memory (never persisted to credential.Store or disk).
type appDeviceIdentity struct {
	deviceID  string
	installID string
	cdid      string
	openUDID  string
}

type appDeviceRegisterCall struct {
	done           chan struct{}
	dev            appDeviceIdentity
	err            error
	callerCanceled bool
	autoSource     string
}

func (c *Client) canAttemptAppStoryFallback() bool {
	if c == nil || c.appHTTPClient == nil {
		return false
	}
	regEP := strings.TrimSpace(c.endpoints.AppDeviceRegister)
	detEP := strings.TrimSpace(c.endpoints.AppAwemeDetail)
	if regEP == "" || detEP == "" {
		return false
	}
	if c.allowLocalhost && (regEP == defaultAppDeviceRegisterEndpoint || detEP == defaultAppAwemeDetailEndpoint) {
		return false
	}
	return true
}

func (c *Client) appFallbackCooldownRemaining() time.Duration {
	now := c.nowFn()
	c.appDevMu.Lock()
	until := c.appCooldownUntil
	c.appDevMu.Unlock()
	if until.After(now) {
		return until.Sub(now)
	}
	return 0
}

func (c *Client) enterAppFallbackCooldown() {
	now := c.nowFn()
	until := now.Add(appFallbackCooldownDuration)
	c.appDevMu.Lock()
	if until.After(c.appCooldownUntil) {
		c.appCooldownUntil = until
	}
	c.appDevMu.Unlock()
}

func (c *Client) evictAppDevice(dev appDeviceIdentity) {
	c.appDevMu.Lock()
	if c.appDevice != nil &&
		c.appDevice.deviceID == dev.deviceID &&
		c.appDevice.installID == dev.installID {
		c.appDevice = nil
	}
	c.appDevMu.Unlock()
}

func (c *Client) validateAppEndpointURL(u *url.URL, expectedHost string) error {
	if u == nil || u.Host == "" || u.User != nil {
		return &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBlocked,
			Message: "已拦截不安全的抖音 App 接口地址",
		}
	}
	host := strings.ToLower(u.Hostname())
	if c.allowLocalhost && site.IsLoopbackHost(host) {
		if strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https") {
			return nil
		}
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBlocked,
			Message: "已拦截非 HTTPS 抖音 App 接口请求",
		}
	}
	if port := u.Port(); port != "" && port != "443" {
		return &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBlocked,
			Message: "已拦截非常规端口抖音 App 接口请求",
		}
	}
	if !strings.EqualFold(host, expectedHost) {
		return &site.Error{
			Site:    site.Douyin,
			Kind:    site.ErrKindBlocked,
			Message: "抖音 App 接口域名不在允许列表中: " + host,
		}
	}
	return nil
}

func baseAppQueryPairs() []sign.Pair {
	verCode := strconv.Itoa(appVersionCode)
	return []sign.Pair{
		{Key: "aid", Value: strconv.Itoa(appAID)},
		{Key: "app_name", Value: "aweme"},
		{Key: "version_code", Value: verCode},
		{Key: "version_name", Value: appVersionName},
		{Key: "device_platform", Value: "android"},
		{Key: "os", Value: "android"},
		{Key: "os_version", Value: appOSVersion},
		{Key: "ssmix", Value: "a"},
		{Key: "language", Value: "zh"},
		{Key: "channel", Value: appChannel},
		{Key: "device_type", Value: appDeviceModel},
		{Key: "device_brand", Value: appDeviceBrand},
		{Key: "resolution", Value: appResolutionQuery},
		{Key: "dpi", Value: strconv.Itoa(appDPI)},
		{Key: "host_abi", Value: "arm64-v8a"},
		{Key: "manifest_version_code", Value: verCode},
		{Key: "update_version_code", Value: verCode},
		{Key: "ac", Value: "wifi"},
		{Key: "app_type", Value: "normal"},
	}
}

// encodeAppQuery serializes ordered query pairs using standard form-URL encoding
// (matching the wire bytes passed to X-Gorgon without re-encoding or key sorting).
func encodeAppQuery(pairs []sign.Pair) string {
	if len(pairs) == 0 {
		return ""
	}
	var b strings.Builder
	for i, p := range pairs {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(p.Key))
		b.WriteByte('=')
		b.WriteString(url.QueryEscape(p.Value))
	}
	return b.String()
}

// applyAppHeaders attaches strictly anonymous Android App headers + X-Gorgon/X-Khronos
// and explicitly strips any Cookie or Web session headers to guarantee zero cookie leakage.
func applyAppHeaders(req *http.Request, rawQuery, body string, khronos int64) {
	req.Header.Set("User-Agent", appUserAgent)
	req.Header.Set(sign.HeaderXGorgon, sign.XGorgon(rawQuery, body, "", khronos))
	req.Header.Set(sign.HeaderXKhronos, strconv.FormatInt(khronos, 10))
	req.Header.Set("sdk-version", appSDKVersion)
	req.Header.Set("passport-sdk-version", appPassportSDKVersion)
	if body != "" {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set(sign.HeaderXSSStub, sign.XSSStub(body))
	} else {
		req.Header.Del("Content-Type")
		req.Header.Del(sign.HeaderXSSStub)
	}
	// Hard isolation: never carry user Cookies or Web session headers.
	req.Header.Del("Cookie")
	req.Header.Del("Referer")
	req.Header.Del("Origin")
	req.Header.Del(sign.HeaderUIFID)
	req.Header.Del(sign.QueryParamSecSDKSignature)
	req.Header.Del(sign.HeaderSecSDKExpire)
	req.Header.Del("Sec-Ch-Ua")
	req.Header.Del("Sec-Ch-Ua-Mobile")
	req.Header.Del("Sec-Ch-Ua-Platform")
}

func generateAppUUID(entropy io.Reader) (string, error) {
	if entropy == nil {
		entropy = rand.Reader
	}
	var b [16]byte
	if _, err := io.ReadFull(entropy, b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0F) | 0x40 // UUID v4
	b[8] = (b[8] & 0x3F) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func generateOpenUDID(entropy io.Reader) (string, error) {
	if entropy == nil {
		entropy = rand.Reader
	}
	var b [8]byte
	if _, err := io.ReadFull(entropy, b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

type appDeviceRegisterPayload struct {
	MagicTag string                  `json:"magic_tag"`
	Header   appDeviceRegisterHeader `json:"header"`
	GenTime  int64                   `json:"_gen_time"`
}

type appDeviceRegisterHeader struct {
	DisplayName         string `json:"display_name"`
	AID                 int    `json:"aid"`
	Channel             string `json:"channel"`
	Package             string `json:"package"`
	AppVersion          string `json:"app_version"`
	VersionCode         int    `json:"version_code"`
	ManifestVersionCode int    `json:"manifest_version_code"`
	UpdateVersionCode   int    `json:"update_version_code"`
	OS                  string `json:"os"`
	OSVersion           string `json:"os_version"`
	OSAPI               int    `json:"os_api"`
	DeviceModel         string `json:"device_model"`
	DeviceBrand         string `json:"device_brand"`
	CPUABI              string `json:"cpu_abi"`
	DensityDPI          int    `json:"density_dpi"`
	Resolution          string `json:"resolution"`
	Language            string `json:"language"`
	Region              string `json:"region"`
	TZName              string `json:"tz_name"`
	CDID                string `json:"cdid"`
	OpenUDID            string `json:"openudid"`
	ClientUDID          string `json:"clientudid"`
	ReqID               string `json:"req_id"`
}

func buildAppRegisterBody(cdid, openUDID, clientUDID, reqID string, khronos int64) (string, error) {
	payload := appDeviceRegisterPayload{
		MagicTag: "ss_app_log",
		Header: appDeviceRegisterHeader{
			DisplayName:         "抖音",
			AID:                 appAID,
			Channel:             appChannel,
			Package:             "com.ss.android.ugc.aweme",
			AppVersion:          appVersionName,
			VersionCode:         appVersionCode,
			ManifestVersionCode: appVersionCode,
			UpdateVersionCode:   appVersionCode,
			OS:                  "Android",
			OSVersion:           appOSVersion,
			OSAPI:               appOSAPI,
			DeviceModel:         appDeviceModel,
			DeviceBrand:         appDeviceBrand,
			CPUABI:              "arm64-v8a",
			DensityDPI:          appDPI,
			Resolution:          appResolutionBody,
			Language:            "zh",
			Region:              "CN",
			TZName:              "Asia/Shanghai",
			CDID:                cdid,
			OpenUDID:            openUDID,
			ClientUDID:          clientUDID,
			ReqID:               reqID,
		},
		GenTime: khronos,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ensureAppDevice lazily registers and caches one anonymous Android device ID
// in process memory using single-flight coordination. Concurrent Story25 calls
// share the same in-flight registration request.
func (c *Client) ensureAppDevice(ctx context.Context) (appDeviceIdentity, error) {
	for {
		if ctx.Err() != nil {
			return appDeviceIdentity{}, &site.Error{
				Site:     site.Douyin,
				Kind:     site.ErrKindNetwork,
				Endpoint: site.SanitizeEndpoint(c.endpoints.AppDeviceRegister),
				Message:  "请求已取消",
				Err:      ctx.Err(),
			}
		}

		c.appDevMu.Lock()
		if c.appCooldownUntil.After(c.nowFn()) {
			c.appDevMu.Unlock()
			return appDeviceIdentity{}, &site.Error{
				Site:     site.Douyin,
				Kind:     site.ErrKindRateLimited,
				Endpoint: site.SanitizeEndpoint(c.endpoints.AppDeviceRegister),
				Message:  "抖音日常作品 App 详情兜底处于风控冷却期，已暂缓请求",
			}
		}
		if c.appDevice != nil {
			dev := *c.appDevice
			c.appDevMu.Unlock()
			return dev, nil
		}
		if call := c.appRegCall; call != nil {
			c.appDevMu.Unlock()
			select {
			case <-ctx.Done():
				return appDeviceIdentity{}, &site.Error{
					Site:     site.Douyin,
					Kind:     site.ErrKindNetwork,
					Endpoint: site.SanitizeEndpoint(c.endpoints.AppDeviceRegister),
					Message:  "请求已取消",
					Err:      ctx.Err(),
				}
			case <-call.done:
				if call.err != nil {
					if call.callerCanceled && ctx.Err() == nil {
						continue
					}
					if (site.IsKind(call.err, site.ErrKindQuota) || site.IsKind(call.err, site.ErrKindBackoff)) &&
						call.autoSource != site.AutomaticRequestSource(ctx) {
						continue
					}
					return appDeviceIdentity{}, call.err
				}
				return call.dev, nil
			}
		}

		call := &appDeviceRegisterCall{
			done:       make(chan struct{}),
			autoSource: site.AutomaticRequestSource(ctx),
		}
		c.appRegCall = call
		c.appDevMu.Unlock()

		return c.executeAppDeviceRegisterCall(ctx, call)
	}
}

func (c *Client) executeAppDeviceRegisterCall(ctx context.Context, call *appDeviceRegisterCall) (dev appDeviceIdentity, err error) {
	defer func() {
		canceled := ctx.Err() != nil
		c.appDevMu.Lock()
		call.dev = dev
		call.err = err
		call.callerCanceled = canceled
		if err == nil && isNonZeroDeviceToken(dev.deviceID) && isNonZeroDeviceToken(dev.installID) {
			cp := dev
			c.appDevice = &cp
		}
		if c.appRegCall == call {
			c.appRegCall = nil
		}
		close(call.done)
		c.appDevMu.Unlock()
	}()
	return c.registerAnonymousAppDevice(ctx)
}

func (c *Client) registerAnonymousAppDevice(ctx context.Context) (appDeviceIdentity, error) {
	parsedURL, err := url.Parse(strings.TrimSpace(c.endpoints.AppDeviceRegister))
	if err != nil || parsedURL.Host == "" {
		return appDeviceIdentity{}, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindBadRequest,
			Endpoint: site.SanitizeEndpoint(c.endpoints.AppDeviceRegister),
			Message:  "无效的抖音匿名设备注册地址",
		}
	}
	if err := c.validateAppEndpointURL(parsedURL, appRegisterHost); err != nil {
		return appDeviceIdentity{}, err
	}
	epLabel := sanitizeEndpointLabel(parsedURL)

	if err := c.checkAutomaticBudget(ctx, epLabel); err != nil {
		return appDeviceIdentity{}, err
	}
	release, err := c.acquireSlotAndPace(ctx)
	if err != nil {
		return appDeviceIdentity{}, err
	}
	defer release()

	cdid, err := generateAppUUID(c.entropy)
	if err != nil {
		return appDeviceIdentity{}, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindBadRequest,
			Endpoint: epLabel,
			Message:  "生成匿名设备标识失败",
			Err:      err,
		}
	}
	openUDID, err := generateOpenUDID(c.entropy)
	if err != nil {
		return appDeviceIdentity{}, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindBadRequest,
			Endpoint: epLabel,
			Message:  "生成匿名设备标识失败",
			Err:      err,
		}
	}
	clientUDID, err := generateAppUUID(c.entropy)
	if err != nil {
		return appDeviceIdentity{}, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindBadRequest,
			Endpoint: epLabel,
			Message:  "生成匿名设备标识失败",
			Err:      err,
		}
	}
	reqID, err := generateAppUUID(c.entropy)
	if err != nil {
		return appDeviceIdentity{}, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindBadRequest,
			Endpoint: epLabel,
			Message:  "生成匿名设备标识失败",
			Err:      err,
		}
	}

	now := c.nowFn()
	khronos := now.Unix()
	rticket := strconv.FormatInt(now.UnixMilli(), 10)

	params := append(baseAppQueryPairs(),
		sign.Pair{Key: "cpu_support64", Value: "true"},
		sign.Pair{Key: "cdid", Value: cdid},
		sign.Pair{Key: "openudid", Value: openUDID},
		sign.Pair{Key: "ts", Value: strconv.FormatInt(khronos, 10)},
		sign.Pair{Key: "_rticket", Value: rticket},
	)
	rawQuery := encodeAppQuery(params)
	parsedURL.RawQuery = rawQuery

	bodyStr, err := buildAppRegisterBody(cdid, openUDID, clientUDID, reqID, khronos)
	if err != nil {
		return appDeviceIdentity{}, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindBadRequest,
			Endpoint: epLabel,
			Message:  "构造抖音匿名设备注册载荷失败",
			Err:      err,
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, parsedURL.String(), strings.NewReader(bodyStr))
	if err != nil {
		return appDeviceIdentity{}, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindBadRequest,
			Endpoint: epLabel,
			Message:  "构造抖音匿名设备注册请求失败",
			Err:      site.UnwrapURLError(err),
		}
	}
	applyAppHeaders(req, rawQuery, bodyStr, khronos)

	resp, err := c.appHTTPClient.Do(req)
	if err != nil {
		netErr := &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindNetwork,
			Endpoint: epLabel,
			Message:  "请求抖音匿名设备注册失败，请检查网络连接",
			Err:      site.UnwrapURLError(err),
		}
		c.ReportAutomaticError(ctx, netErr)
		return appDeviceIdentity{}, netErr
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, appRegisterMaxBodyBytes)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			return appDeviceIdentity{}, &site.Error{
				Site:       site.Douyin,
				Kind:       site.ErrKindBlocked,
				HTTPStatus: resp.StatusCode,
				Endpoint:   epLabel,
				Message:    "抖音匿名设备注册响应超出安全大小上限",
			}
		}
		netErr := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindNetwork,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "读取抖音匿名设备注册响应失败",
			Err:        err,
		}
		c.ReportAutomaticError(ctx, netErr)
		return appDeviceIdentity{}, netErr
	}

	if err := c.classifyAppHTTPAndRiskError(ctx, epLabel, resp.StatusCode, resp.Header, body, nil); err != nil {
		return appDeviceIdentity{}, err
	}

	var top map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(body)))
	dec.UseNumber()
	if err := dec.Decode(&top); err != nil {
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindRiskControl,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "抖音匿名设备注册返回了异常响应，已进入冷却",
		}
		c.ReportAutomaticError(ctx, se)
		return appDeviceIdentity{}, se
	}
	if hasNonEmptyChallengeField(top) {
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindRiskControl,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "抖音匿名设备注册触发验证码风控，已立即停止请求",
		}
		c.ReportAutomaticError(ctx, se)
		return appDeviceIdentity{}, se
	}

	deviceID := firstNonEmpty(parseJSONString(top["device_id_str"]), rawNumberOrString(top["device_id"]))
	installID := firstNonEmpty(parseJSONString(top["install_id_str"]), rawNumberOrString(top["install_id"]))
	if !isNonZeroDeviceToken(deviceID) || !isNonZeroDeviceToken(installID) {
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindRiskControl,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "抖音匿名设备注册未返回有效设备标识，已停止兜底请求",
		}
		c.ReportAutomaticError(ctx, se)
		return appDeviceIdentity{}, se
	}

	return appDeviceIdentity{
		deviceID:  deviceID,
		installID: installID,
		cdid:      cdid,
		openUDID:  openUDID,
	}, nil
}

func isNonZeroDeviceToken(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	return strings.Trim(s, "0") != ""
}

// getStory25WorkDetail fetches a Douyin Story25 (日常) work's detail from the
// cookieless App detail endpoint (api.amemv.com/aweme/v1/aweme/detail/) signed
// solely with X-Gorgon (0404) + X-Khronos. Never sends user Cookies and never
// retries on risk/rate-limit/empty responses.
func (c *Client) getStory25WorkDetail(ctx context.Context, awemeID string, opts StreamSelectOptions) (*WorkDetail, error) {
	parsedURL, err := url.Parse(strings.TrimSpace(c.endpoints.AppAwemeDetail))
	if err != nil || parsedURL.Host == "" {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindBadRequest,
			Endpoint: site.SanitizeEndpoint(c.endpoints.AppAwemeDetail),
			Message:  "无效的抖音 App 作品详情地址",
		}
	}
	if err := c.validateAppEndpointURL(parsedURL, appDetailHost); err != nil {
		return nil, err
	}
	epLabel := sanitizeEndpointLabel(parsedURL)

	if c.appFallbackCooldownRemaining() > 0 {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindRateLimited,
			Endpoint: epLabel,
			Message:  "抖音日常作品 App 详情兜底处于风控冷却期，已暂缓请求",
		}
	}

	dev, err := c.ensureAppDevice(ctx)
	if err != nil {
		return nil, err
	}

	if err := c.checkAutomaticBudget(ctx, epLabel); err != nil {
		return nil, err
	}
	release, err := c.acquireSlotAndPace(ctx)
	if err != nil {
		return nil, err
	}
	defer release()

	now := c.nowFn()
	khronos := now.Unix()
	rticket := strconv.FormatInt(now.UnixMilli(), 10)

	params := append(baseAppQueryPairs(),
		sign.Pair{Key: "aweme_id", Value: awemeID},
		sign.Pair{Key: "is_guest_mode", Value: "0"},
		sign.Pair{Key: "minor_status", Value: "0"},
		sign.Pair{Key: "device_id", Value: dev.deviceID},
		sign.Pair{Key: "iid", Value: dev.installID},
		sign.Pair{Key: "cdid", Value: dev.cdid},
		sign.Pair{Key: "openudid", Value: dev.openUDID},
		sign.Pair{Key: "ts", Value: strconv.FormatInt(khronos, 10)},
		sign.Pair{Key: "_rticket", Value: rticket},
	)
	rawQuery := encodeAppQuery(params)
	parsedURL.RawQuery = rawQuery

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return nil, &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindBadRequest,
			Endpoint: epLabel,
			Message:  "构造抖音日常作品 App 详情请求失败",
			Err:      site.UnwrapURLError(err),
		}
	}
	applyAppHeaders(req, rawQuery, "", khronos)

	resp, err := c.appHTTPClient.Do(req)
	if err != nil {
		netErr := &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindNetwork,
			Endpoint: epLabel,
			Message:  "请求抖音日常作品 App 详情失败，请检查网络连接",
			Err:      site.UnwrapURLError(err),
		}
		c.ReportAutomaticError(ctx, netErr)
		return nil, netErr
	}
	defer resp.Body.Close()

	body, err := readBoundedBody(resp.Body, c.maxBodyBytes)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			return nil, &site.Error{
				Site:       site.Douyin,
				Kind:       site.ErrKindBlocked,
				HTTPStatus: resp.StatusCode,
				Endpoint:   epLabel,
				Message:    "抖音 App 详情响应体积超出安全上限",
			}
		}
		netErr := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindNetwork,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "读取抖音日常作品 App 详情失败",
			Err:        err,
		}
		c.ReportAutomaticError(ctx, netErr)
		return nil, netErr
	}

	if err := c.classifyAppHTTPAndRiskError(ctx, epLabel, resp.StatusCode, resp.Header, body, &dev); err != nil {
		return nil, err
	}

	trimmed := bytes.TrimSpace(body)
	var top map[string]json.RawMessage
	topDec := json.NewDecoder(bytes.NewReader(trimmed))
	topDec.UseNumber()
	if err := topDec.Decode(&top); err != nil {
		c.evictAppDevice(dev)
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindSchemaChanged,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "解析抖音日常作品 App 详情 JSON 失败",
			Err:        err,
		}
		return nil, se
	}
	if hasNonEmptyChallengeField(top) {
		c.evictAppDevice(dev)
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindRiskControl,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "抖音 App 详情触发验证码挑战，已立即停止请求",
		}
		c.ReportAutomaticError(ctx, se)
		return nil, se
	}

	var env awemeDetailEnvelope
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil, &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindSchemaChanged,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "解析抖音日常作品 App 详情结构失败",
			Err:        err,
		}
	}

	switch env.StatusCode {
	case 8, 2154, 2156, 2483, 10000, 10001:
		c.evictAppDevice(dev)
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindRiskControl,
			Code:       env.StatusCode,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "抖音 App 详情触发风控拦截，已立即停止请求",
		}
		c.ReportAutomaticError(ctx, se)
		return nil, se
	case 2, 5:
		return nil, &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindBadRequest,
			Code:       env.StatusCode,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "抖音 App 详情接口拒绝了当前请求参数",
		}
	}

	if env.StatusCode != 0 || env.AwemeDetail == nil {
		return nil, &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindUnavailable,
			Code:       env.StatusCode,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "抖音日常作品暂时无法获取详情（可能已过期、仅好友可见或已删除）",
		}
	}

	if env.AwemeDetail.AwemeID != "" && env.AwemeDetail.AwemeID != awemeID {
		return nil, &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindSchemaChanged,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "抖音 App 详情返回的作品 ID 与请求不一致",
		}
	}
	if env.AwemeDetail.Status != nil && (env.AwemeDetail.Status.IsDelete || env.AwemeDetail.Status.IsProhibited) {
		return nil, &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindUnavailable,
			HTTPStatus: resp.StatusCode,
			Endpoint:   epLabel,
			Message:    "该抖音日常作品已被删除或下架",
		}
	}

	detail, pErr := parseAwemeWork(env.AwemeDetail, opts, c.allowLocalhost, true)
	if pErr != nil {
		return nil, pErr
	}
	detail.IsStory = true
	attachOriginalSourceURLs(detail, env.AwemeDetail, c.endpoints.PlayOriginal)
	return detail, nil
}

// classifyAppHTTPAndRiskError enforces zero-retry anti-risk stop rules and cooldown
// on cookieless App responses. It NEVER triggers markAuthExpired because App requests
// never carry user credentials.
func (c *Client) classifyAppHTTPAndRiskError(
	ctx context.Context,
	endpoint string,
	statusCode int,
	header http.Header,
	body []byte,
	usedDevice *appDeviceIdentity,
) error {
	trimmed := bytes.TrimSpace(body)
	diag := buildResponseDiagnostics(statusCode, header, body, false)

	switch {
	case statusCode == http.StatusForbidden:
		kind := site.ErrKindRateLimited
		msg := "抖音 App 详情请求被拒绝（HTTP 403），已停止兜底并进入冷却"
		bodyLower := strings.ToLower(string(trimmed))
		if strings.Contains(bodyLower, "verify") || strings.Contains(bodyLower, "captcha") || diag.HasBDTuringParams || diag.HasBDTuringVerify {
			if usedDevice != nil {
				c.evictAppDevice(*usedDevice)
			}
			kind = site.ErrKindRiskControl
			msg = "抖音 App 详情触发安全验证拦截（HTTP 403），已立即停止请求"
		}
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       kind,
			HTTPStatus: statusCode,
			Endpoint:   endpoint,
			Message:    msg,
		}
		attachResponseDiag(se, diag)
		c.ReportAutomaticError(ctx, se)
		return se

	case statusCode == http.StatusTooManyRequests || statusCode == 444:
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindRateLimited,
			HTTPStatus: statusCode,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("抖音 App 详情请求受限（HTTP %d），已停止兜底并进入冷却", statusCode),
		}
		attachResponseDiag(se, diag)
		c.ReportAutomaticError(ctx, se)
		return se

	case statusCode >= 300 && statusCode < 400:
		if usedDevice != nil {
			c.evictAppDevice(*usedDevice)
		}
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindRiskControl,
			HTTPStatus: statusCode,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("抖音 App 接口返回异常跳转（HTTP %d），已停止请求", statusCode),
		}
		attachResponseDiag(se, diag)
		c.ReportAutomaticError(ctx, se)
		return se

	case statusCode >= 500 || statusCode != http.StatusOK:
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindNetwork,
			HTTPStatus: statusCode,
			Endpoint:   endpoint,
			Message:    fmt.Sprintf("抖音 App 接口暂时不可用（HTTP %d）", statusCode),
		}
		attachResponseDiag(se, diag)
		c.ReportAutomaticError(ctx, se)
		return se
	}

	if diag.HasBDTuringParams || diag.HasBDTuringVerify {
		if usedDevice != nil {
			c.evictAppDevice(*usedDevice)
		}
		c.enterAppFallbackCooldown()
		msg := "抖音 App 接口触发动态校验拦截（bdturing-verify），已立即停止请求"
		if diag.HasBDTuringParams {
			msg = "抖音 App 接口触发动态校验拦截（x-vc-bdturing-parameters），已立即停止请求"
		}
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindRiskControl,
			HTTPStatus: statusCode,
			Endpoint:   endpoint,
			Message:    msg,
		}
		attachResponseDiag(se, diag)
		c.ReportAutomaticError(ctx, se)
		return se
	}

	if len(trimmed) == 0 {
		if usedDevice != nil {
			c.evictAppDevice(*usedDevice)
		}
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindRiskControl,
			HTTPStatus: statusCode,
			Endpoint:   endpoint,
			Message:    "抖音 App 接口返回空响应，疑似触发签名或风控拦截，已停止并进入冷却",
		}
		attachResponseDiag(se, diag)
		c.ReportAutomaticError(ctx, se)
		return se
	}

	if trimmed[0] != '{' && trimmed[0] != '[' {
		if usedDevice != nil {
			c.evictAppDevice(*usedDevice)
		}
		c.enterAppFallbackCooldown()
		se := &site.Error{
			Site:       site.Douyin,
			Kind:       site.ErrKindRiskControl,
			HTTPStatus: statusCode,
			Endpoint:   endpoint,
			Message:    "抖音 App 接口返回了非 JSON 验证页面，已立即停止请求",
		}
		attachResponseDiag(se, diag)
		c.ReportAutomaticError(ctx, se)
		return se
	}

	return nil
}
