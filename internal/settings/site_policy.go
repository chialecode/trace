package settings

import (
	"fmt"
	"strings"

	"github.com/chialecode/trace/internal/site"
)

// Per-site request policy preset identifiers.
const (
	SitePolicyPresetConservative = "conservative"
	SitePolicyPresetBalanced     = "balanced"
	SitePolicyPresetFast         = "fast"
	SitePolicyPresetCustom       = "custom"
)

// Per-site risk-control / rate-limit backoff strategies.
const (
	// BackoffStrategyExponential doubles the subscription check interval per failure level up to 24h.
	BackoffStrategyExponential = "exponential"
	// BackoffStrategyGentle uses a decoupled ladder (15m -> 30m -> 1h -> 2h -> 6h, 6h quiet decay, auto-success reset; DEC-089).
	BackoffStrategyGentle = "gentle"
	// BackoffStrategyShort uses a compact decoupled ladder (15m -> 30m -> 1h cap, 3h quiet decay, auto-success reset).
	BackoffStrategyShort = "short"
)

// Validation bounds for configurable per-site request quotas and pacing.
const (
	MinSiteHourlyQuota           = 10
	MaxSiteHourlyQuota           = 2000
	MinSiteRoundAccountCap       = 1
	MaxSiteRoundAccountCap       = 200
	MinSiteAccountIntervalMs     = 200
	MaxSiteAccountIntervalMs     = 60000
	MinSiteAPIMinIntervalMs      = 200
	MaxSiteAPIMinIntervalMs      = 30000
	MaxSiteAPIJitterMaxMs        = 15000
	MinSiteQueueItemSec          = 2
	MaxSiteQueueItemMinSec       = 600
	MaxSiteQueueItemMaxSec       = 900
	MaxSiteQueueZeroAPIMinSec    = 300
	MaxSiteQueueZeroAPIMaxSec    = 600
	MinSiteQueueLongRestItems    = 5
	MaxSiteQueueLongRestMinItems = 500
	MaxSiteQueueLongRestMaxItems = 1000
	MinSiteQueueLongRestMin      = 1
	MaxSiteQueueLongRestMinMin   = 120
	MaxSiteQueueLongRestMaxMin   = 240
	MinSiteBackoffCoolSec        = 15
	MaxSiteBackoffCoolMinSec     = 3600
	MaxSiteBackoffCoolMaxSec     = 7200
)

// SiteRequestPolicy configures a single site's automatic request hourly quota,
// scheduled check pacing, API serial spacing, risk-control backoff strategy,
// and background cache queue pacing.
//
// Zero-valued fields inherit the site's base preset defaults during Normalize,
// keeping settings.json v1 backward compatible with existing user files.
type SiteRequestPolicy struct {
	Preset                string `json:"preset,omitempty"`
	HourlyQuota           int    `json:"hourlyQuota,omitempty"`
	RoundAccountCap       int    `json:"roundAccountCap,omitempty"`
	AccountIntervalMs     int    `json:"accountIntervalMs,omitempty"`
	APIMinIntervalMs      int    `json:"apiMinIntervalMs,omitempty"`
	APIJitterMaxMs        int    `json:"apiJitterMaxMs"`
	BackoffStrategy       string `json:"backoffStrategy,omitempty"`
	QueueItemMinSec       int    `json:"queueItemMinSec,omitempty"`
	QueueItemMaxSec       int    `json:"queueItemMaxSec,omitempty"`
	QueueZeroAPIMinSec    int    `json:"queueZeroApiMinSec"`
	QueueZeroAPIMaxSec    int    `json:"queueZeroApiMaxSec"`
	QueueLongRestMinItems int    `json:"queueLongRestMinItems,omitempty"`
	QueueLongRestMaxItems int    `json:"queueLongRestMaxItems,omitempty"`
	QueueLongRestMinMin   int    `json:"queueLongRestMinMin,omitempty"`
	QueueLongRestMaxMin   int    `json:"queueLongRestMaxMin,omitempty"`
	BackoffCoolMinSec     int    `json:"backoffCoolMinSec,omitempty"`
	BackoffCoolMaxSec     int    `json:"backoffCoolMaxSec,omitempty"`
}

// DefaultSiteRequestPolicy returns the default ("balanced") request policy for siteID.
// Unknown sites return a zero value.
func DefaultSiteRequestPolicy(siteID site.ID) SiteRequestPolicy {
	return SiteRequestPolicyForPreset(siteID, SitePolicyPresetBalanced)
}

// DefaultSitePolicies returns the default ("balanced") request policies for all supported sites.
func DefaultSitePolicies() map[string]SiteRequestPolicy {
	all := site.All()
	out := make(map[string]SiteRequestPolicy, len(all))
	for _, sid := range all {
		out[string(sid)] = DefaultSiteRequestPolicy(sid)
	}
	return out
}

// SiteRequestPolicyForPreset returns the concrete request policy for siteID and preset
// ("conservative", "balanced", or "fast"). Any other preset falls back to "balanced".
func SiteRequestPolicyForPreset(siteID site.ID, preset string) SiteRequestPolicy {
	p := strings.ToLower(strings.TrimSpace(preset))
	if p != SitePolicyPresetConservative && p != SitePolicyPresetFast {
		p = SitePolicyPresetBalanced
	}

	switch siteID {
	case site.Bilibili:
		switch p {
		case SitePolicyPresetConservative:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetConservative,
				HourlyQuota:           120,
				RoundAccountCap:       20,
				AccountIntervalMs:     3000,
				APIMinIntervalMs:      1000,
				APIJitterMaxMs:        300,
				BackoffStrategy:       BackoffStrategyExponential,
				QueueItemMinSec:       60,
				QueueItemMaxSec:       180,
				QueueZeroAPIMinSec:    10,
				QueueZeroAPIMaxSec:    25,
				QueueLongRestMinItems: 10,
				QueueLongRestMaxItems: 20,
				QueueLongRestMinMin:   15,
				QueueLongRestMaxMin:   30,
				BackoffCoolMinSec:     900,
				BackoffCoolMaxSec:     2400,
			}
		case SitePolicyPresetFast:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetFast,
				HourlyQuota:           360,
				RoundAccountCap:       50,
				AccountIntervalMs:     1000,
				APIMinIntervalMs:      350,
				APIJitterMaxMs:        200,
				BackoffStrategy:       BackoffStrategyGentle,
				QueueItemMinSec:       10,
				QueueItemMaxSec:       25,
				QueueZeroAPIMinSec:    3,
				QueueZeroAPIMaxSec:    8,
				QueueLongRestMinItems: 35,
				QueueLongRestMaxItems: 60,
				QueueLongRestMinMin:   2,
				QueueLongRestMaxMin:   5,
				BackoffCoolMinSec:     120,
				BackoffCoolMaxSec:     300,
			}
		default:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetBalanced,
				HourlyQuota:           200,
				RoundAccountCap:       30,
				AccountIntervalMs:     2000,
				APIMinIntervalMs:      500,
				APIJitterMaxMs:        250,
				BackoffStrategy:       BackoffStrategyExponential,
				QueueItemMinSec:       20,
				QueueItemMaxSec:       50,
				QueueZeroAPIMinSec:    6,
				QueueZeroAPIMaxSec:    15,
				QueueLongRestMinItems: 25,
				QueueLongRestMaxItems: 45,
				QueueLongRestMinMin:   3,
				QueueLongRestMaxMin:   8,
				BackoffCoolMinSec:     600,
				BackoffCoolMaxSec:     1800,
			}
		}

	case site.Douyin:
		switch p {
		case SitePolicyPresetConservative:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetConservative,
				HourlyQuota:           80,
				RoundAccountCap:       12,
				AccountIntervalMs:     4000,
				APIMinIntervalMs:      1500,
				APIJitterMaxMs:        500,
				BackoffStrategy:       BackoffStrategyExponential,
				QueueItemMinSec:       60,
				QueueItemMaxSec:       180,
				QueueZeroAPIMinSec:    12,
				QueueZeroAPIMaxSec:    28,
				QueueLongRestMinItems: 10,
				QueueLongRestMaxItems: 18,
				QueueLongRestMinMin:   15,
				QueueLongRestMaxMin:   30,
				BackoffCoolMinSec:     900,
				BackoffCoolMaxSec:     2400,
			}
		case SitePolicyPresetFast:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetFast,
				HourlyQuota:           240,
				RoundAccountCap:       35,
				AccountIntervalMs:     1500,
				APIMinIntervalMs:      700,
				APIJitterMaxMs:        200,
				BackoffStrategy:       BackoffStrategyGentle,
				QueueItemMinSec:       15,
				QueueItemMaxSec:       45,
				QueueZeroAPIMinSec:    3,
				QueueZeroAPIMaxSec:    8,
				QueueLongRestMinItems: 30,
				QueueLongRestMaxItems: 50,
				QueueLongRestMinMin:   3,
				QueueLongRestMaxMin:   8,
				BackoffCoolMinSec:     120,
				BackoffCoolMaxSec:     300,
			}
		default:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetBalanced,
				HourlyQuota:           120,
				RoundAccountCap:       20,
				AccountIntervalMs:     2500,
				APIMinIntervalMs:      1000,
				APIJitterMaxMs:        300,
				BackoffStrategy:       BackoffStrategyExponential,
				QueueItemMinSec:       40,
				QueueItemMaxSec:       150,
				QueueZeroAPIMinSec:    6,
				QueueZeroAPIMaxSec:    15,
				QueueLongRestMinItems: 15,
				QueueLongRestMaxItems: 25,
				QueueLongRestMinMin:   10,
				QueueLongRestMaxMin:   25,
				BackoffCoolMinSec:     600,
				BackoffCoolMaxSec:     1800,
			}
		}

	case site.Weibo:
		switch p {
		case SitePolicyPresetConservative:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetConservative,
				HourlyQuota:           100,
				RoundAccountCap:       15,
				AccountIntervalMs:     3000,
				APIMinIntervalMs:      1200,
				APIJitterMaxMs:        400,
				BackoffStrategy:       BackoffStrategyExponential,
				QueueItemMinSec:       40,
				QueueItemMaxSec:       120,
				QueueZeroAPIMinSec:    15,
				QueueZeroAPIMaxSec:    35,
				QueueLongRestMinItems: 15,
				QueueLongRestMaxItems: 25,
				QueueLongRestMinMin:   10,
				QueueLongRestMaxMin:   20,
				BackoffCoolMinSec:     600,
				BackoffCoolMaxSec:     1800,
			}
		case SitePolicyPresetFast:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetFast,
				HourlyQuota:           300,
				RoundAccountCap:       40,
				AccountIntervalMs:     1000,
				APIMinIntervalMs:      500,
				APIJitterMaxMs:        200,
				BackoffStrategy:       BackoffStrategyShort,
				QueueItemMinSec:       10,
				QueueItemMaxSec:       25,
				QueueZeroAPIMinSec:    4,
				QueueZeroAPIMaxSec:    10,
				QueueLongRestMinItems: 50,
				QueueLongRestMaxItems: 80,
				QueueLongRestMinMin:   2,
				QueueLongRestMaxMin:   5,
				BackoffCoolMinSec:     60,
				BackoffCoolMaxSec:     180,
			}
		default:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetBalanced,
				HourlyQuota:           180,
				RoundAccountCap:       25,
				AccountIntervalMs:     1500,
				APIMinIntervalMs:      800,
				APIJitterMaxMs:        300,
				BackoffStrategy:       BackoffStrategyGentle,
				QueueItemMinSec:       20,
				QueueItemMaxSec:       45,
				QueueZeroAPIMinSec:    8,
				QueueZeroAPIMaxSec:    20,
				QueueLongRestMinItems: 30,
				QueueLongRestMaxItems: 50,
				QueueLongRestMinMin:   3,
				QueueLongRestMaxMin:   8,
				BackoffCoolMinSec:     120,
				BackoffCoolMaxSec:     300,
			}
		}

	case site.X:
		switch p {
		case SitePolicyPresetConservative:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetConservative,
				HourlyQuota:           60,
				RoundAccountCap:       10,
				AccountIntervalMs:     6000,
				APIMinIntervalMs:      5000,
				APIJitterMaxMs:        3000,
				BackoffStrategy:       BackoffStrategyExponential,
				QueueItemMinSec:       60,
				QueueItemMaxSec:       180,
				QueueZeroAPIMinSec:    12,
				QueueZeroAPIMaxSec:    28,
				QueueLongRestMinItems: 10,
				QueueLongRestMaxItems: 20,
				QueueLongRestMinMin:   15,
				QueueLongRestMaxMin:   30,
				BackoffCoolMinSec:     900,
				BackoffCoolMaxSec:     2400,
			}
		case SitePolicyPresetFast:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetFast,
				HourlyQuota:           240,
				RoundAccountCap:       30,
				AccountIntervalMs:     2500,
				APIMinIntervalMs:      2000,
				APIJitterMaxMs:        1000,
				BackoffStrategy:       BackoffStrategyGentle,
				QueueItemMinSec:       15,
				QueueItemMaxSec:       45,
				QueueZeroAPIMinSec:    4,
				QueueZeroAPIMaxSec:    10,
				QueueLongRestMinItems: 30,
				QueueLongRestMaxItems: 50,
				QueueLongRestMinMin:   3,
				QueueLongRestMaxMin:   8,
				BackoffCoolMinSec:     120,
				BackoffCoolMaxSec:     300,
			}
		default:
			return SiteRequestPolicy{
				Preset:                SitePolicyPresetBalanced,
				HourlyQuota:           150,
				RoundAccountCap:       15,
				AccountIntervalMs:     5000,
				APIMinIntervalMs:      4000,
				APIJitterMaxMs:        2000,
				BackoffStrategy:       BackoffStrategyExponential,
				QueueItemMinSec:       40,
				QueueItemMaxSec:       150,
				QueueZeroAPIMinSec:    6,
				QueueZeroAPIMaxSec:    15,
				QueueLongRestMinItems: 15,
				QueueLongRestMaxItems: 25,
				QueueLongRestMinMin:   10,
				QueueLongRestMaxMin:   25,
				BackoffCoolMinSec:     600,
				BackoffCoolMaxSec:     1800,
			}
		}

	default:
		return SiteRequestPolicy{}
	}
}

func sitePolicyValuesEqual(a, b SiteRequestPolicy) bool {
	return a.HourlyQuota == b.HourlyQuota &&
		a.RoundAccountCap == b.RoundAccountCap &&
		a.AccountIntervalMs == b.AccountIntervalMs &&
		a.APIMinIntervalMs == b.APIMinIntervalMs &&
		a.APIJitterMaxMs == b.APIJitterMaxMs &&
		strings.EqualFold(strings.TrimSpace(a.BackoffStrategy), strings.TrimSpace(b.BackoffStrategy)) &&
		a.QueueItemMinSec == b.QueueItemMinSec &&
		a.QueueItemMaxSec == b.QueueItemMaxSec &&
		a.QueueZeroAPIMinSec == b.QueueZeroAPIMinSec &&
		a.QueueZeroAPIMaxSec == b.QueueZeroAPIMaxSec &&
		a.QueueLongRestMinItems == b.QueueLongRestMinItems &&
		a.QueueLongRestMaxItems == b.QueueLongRestMaxItems &&
		a.QueueLongRestMinMin == b.QueueLongRestMinMin &&
		a.QueueLongRestMaxMin == b.QueueLongRestMaxMin &&
		a.BackoffCoolMinSec == b.BackoffCoolMinSec &&
		a.BackoffCoolMaxSec == b.BackoffCoolMaxSec
}

// DetectSitePolicyPreset returns the named preset matching p's concrete values for siteID,
// or SitePolicyPresetCustom when any parameter diverges from all named presets.
func DetectSitePolicyPreset(siteID site.ID, p SiteRequestPolicy) string {
	for _, preset := range []string{SitePolicyPresetBalanced, SitePolicyPresetConservative, SitePolicyPresetFast} {
		if sitePolicyValuesEqual(p, SiteRequestPolicyForPreset(siteID, preset)) {
			return preset
		}
	}
	return SitePolicyPresetCustom
}

// NormalizeSiteRequestPolicy fills omitted fields from the site's base preset,
// validates all safety bounds, and recomputes the canonical Preset label.
func NormalizeSiteRequestPolicy(siteID site.ID, in SiteRequestPolicy) (SiteRequestPolicy, error) {
	if !siteID.Valid() {
		return SiteRequestPolicy{}, fmt.Errorf("settings: unsupported site policy key %q", siteID)
	}
	preset := strings.ToLower(strings.TrimSpace(in.Preset))
	switch preset {
	case "", SitePolicyPresetBalanced, SitePolicyPresetConservative, SitePolicyPresetFast, SitePolicyPresetCustom:
	default:
		return SiteRequestPolicy{}, fmt.Errorf("settings: invalid %s request policy preset %q", siteID, in.Preset)
	}
	basePreset := preset
	if basePreset == "" || basePreset == SitePolicyPresetCustom {
		basePreset = SitePolicyPresetBalanced
	}
	base := SiteRequestPolicyForPreset(siteID, basePreset)

	p := in
	if p.HourlyQuota == 0 {
		p.HourlyQuota = base.HourlyQuota
	}
	if p.RoundAccountCap == 0 {
		p.RoundAccountCap = base.RoundAccountCap
	}
	if p.AccountIntervalMs == 0 {
		p.AccountIntervalMs = base.AccountIntervalMs
	}
	if p.APIMinIntervalMs == 0 {
		p.APIMinIntervalMs = base.APIMinIntervalMs
		if p.APIJitterMaxMs == 0 {
			p.APIJitterMaxMs = base.APIJitterMaxMs
		}
	}
	p.BackoffStrategy = strings.ToLower(strings.TrimSpace(p.BackoffStrategy))
	if p.BackoffStrategy == "" {
		p.BackoffStrategy = base.BackoffStrategy
	}
	if p.QueueItemMinSec == 0 && p.QueueItemMaxSec == 0 {
		p.QueueItemMinSec = base.QueueItemMinSec
		p.QueueItemMaxSec = base.QueueItemMaxSec
		if p.QueueZeroAPIMinSec == 0 && p.QueueZeroAPIMaxSec == 0 {
			p.QueueZeroAPIMinSec = base.QueueZeroAPIMinSec
			p.QueueZeroAPIMaxSec = base.QueueZeroAPIMaxSec
		}
	} else {
		if p.QueueItemMinSec == 0 {
			p.QueueItemMinSec = base.QueueItemMinSec
		}
		if p.QueueItemMaxSec == 0 {
			p.QueueItemMaxSec = max(base.QueueItemMaxSec, p.QueueItemMinSec)
		}
	}
	if p.QueueLongRestMinItems == 0 {
		p.QueueLongRestMinItems = base.QueueLongRestMinItems
	}
	if p.QueueLongRestMaxItems == 0 {
		p.QueueLongRestMaxItems = max(base.QueueLongRestMaxItems, p.QueueLongRestMinItems)
	}
	if p.QueueLongRestMinMin == 0 {
		p.QueueLongRestMinMin = base.QueueLongRestMinMin
	}
	if p.QueueLongRestMaxMin == 0 {
		p.QueueLongRestMaxMin = max(base.QueueLongRestMaxMin, p.QueueLongRestMinMin)
	}
	if p.BackoffCoolMinSec == 0 {
		p.BackoffCoolMinSec = base.BackoffCoolMinSec
	}
	if p.BackoffCoolMaxSec == 0 {
		p.BackoffCoolMaxSec = max(base.BackoffCoolMaxSec, p.BackoffCoolMinSec)
	}

	siteLabel := siteID.DisplayName()
	if p.HourlyQuota < MinSiteHourlyQuota || p.HourlyQuota > MaxSiteHourlyQuota {
		return SiteRequestPolicy{}, fmt.Errorf("%s每小时自动请求额度须在 %d 到 %d 之间", siteLabel, MinSiteHourlyQuota, MaxSiteHourlyQuota)
	}
	if p.RoundAccountCap < MinSiteRoundAccountCap || p.RoundAccountCap > MaxSiteRoundAccountCap {
		return SiteRequestPolicy{}, fmt.Errorf("%s单轮定时检查上限须在 %d 到 %d 之间", siteLabel, MinSiteRoundAccountCap, MaxSiteRoundAccountCap)
	}
	if p.AccountIntervalMs < MinSiteAccountIntervalMs || p.AccountIntervalMs > MaxSiteAccountIntervalMs {
		return SiteRequestPolicy{}, fmt.Errorf("%s定时检查账号间隔须在 %d 到 %d 毫秒之间", siteLabel, MinSiteAccountIntervalMs, MaxSiteAccountIntervalMs)
	}
	if p.APIMinIntervalMs < MinSiteAPIMinIntervalMs || p.APIMinIntervalMs > MaxSiteAPIMinIntervalMs {
		return SiteRequestPolicy{}, fmt.Errorf("%s API 最小间隔须在 %d 到 %d 毫秒之间", siteLabel, MinSiteAPIMinIntervalMs, MaxSiteAPIMinIntervalMs)
	}
	if p.APIJitterMaxMs < 0 || p.APIJitterMaxMs > MaxSiteAPIJitterMaxMs {
		return SiteRequestPolicy{}, fmt.Errorf("%s API 随机抖动上限须在 0 到 %d 毫秒之间", siteLabel, MaxSiteAPIJitterMaxMs)
	}
	switch p.BackoffStrategy {
	case BackoffStrategyExponential, BackoffStrategyGentle, BackoffStrategyShort:
	default:
		return SiteRequestPolicy{}, fmt.Errorf("settings: invalid %s backoffStrategy %q", siteID, p.BackoffStrategy)
	}
	if p.QueueItemMinSec < MinSiteQueueItemSec || p.QueueItemMinSec > MaxSiteQueueItemMinSec {
		return SiteRequestPolicy{}, fmt.Errorf("%s缓存队列条目最小间隔须在 %d 到 %d 秒之间", siteLabel, MinSiteQueueItemSec, MaxSiteQueueItemMinSec)
	}
	if p.QueueItemMaxSec < p.QueueItemMinSec || p.QueueItemMaxSec > MaxSiteQueueItemMaxSec {
		return SiteRequestPolicy{}, fmt.Errorf("%s缓存队列条目最大间隔须不小于最小间隔且不超过 %d 秒", siteLabel, MaxSiteQueueItemMaxSec)
	}
	if p.QueueZeroAPIMinSec != 0 || p.QueueZeroAPIMaxSec != 0 {
		if p.QueueZeroAPIMinSec < MinSiteQueueItemSec || p.QueueZeroAPIMinSec > MaxSiteQueueZeroAPIMinSec {
			return SiteRequestPolicy{}, fmt.Errorf("%s缓存队列 0-API 最小间隔须为 0 或在 %d 到 %d 秒之间", siteLabel, MinSiteQueueItemSec, MaxSiteQueueZeroAPIMinSec)
		}
		if p.QueueZeroAPIMaxSec < p.QueueZeroAPIMinSec || p.QueueZeroAPIMaxSec > MaxSiteQueueZeroAPIMaxSec {
			return SiteRequestPolicy{}, fmt.Errorf("%s缓存队列 0-API 最大间隔须不小于最小间隔且不超过 %d 秒", siteLabel, MaxSiteQueueZeroAPIMaxSec)
		}
	}
	if p.QueueLongRestMinItems < MinSiteQueueLongRestItems || p.QueueLongRestMinItems > MaxSiteQueueLongRestMinItems {
		return SiteRequestPolicy{}, fmt.Errorf("%s缓存队列长歇最小条数须在 %d 到 %d 之间", siteLabel, MinSiteQueueLongRestItems, MaxSiteQueueLongRestMinItems)
	}
	if p.QueueLongRestMaxItems < p.QueueLongRestMinItems || p.QueueLongRestMaxItems > MaxSiteQueueLongRestMaxItems {
		return SiteRequestPolicy{}, fmt.Errorf("%s缓存队列长歇最大条数须不小于最小条数且不超过 %d", siteLabel, MaxSiteQueueLongRestMaxItems)
	}
	if p.QueueLongRestMinMin < MinSiteQueueLongRestMin || p.QueueLongRestMinMin > MaxSiteQueueLongRestMinMin {
		return SiteRequestPolicy{}, fmt.Errorf("%s缓存队列长歇最小时长须在 %d 到 %d 分钟之间", siteLabel, MinSiteQueueLongRestMin, MaxSiteQueueLongRestMinMin)
	}
	if p.QueueLongRestMaxMin < p.QueueLongRestMinMin || p.QueueLongRestMaxMin > MaxSiteQueueLongRestMaxMin {
		return SiteRequestPolicy{}, fmt.Errorf("%s缓存队列长歇最大时长须不小于最小时长且不超过 %d 分钟", siteLabel, MaxSiteQueueLongRestMaxMin)
	}
	if p.BackoffCoolMinSec < MinSiteBackoffCoolSec || p.BackoffCoolMinSec > MaxSiteBackoffCoolMinSec {
		return SiteRequestPolicy{}, fmt.Errorf("%s退避后最小冷却时长须在 %d 到 %d 秒之间", siteLabel, MinSiteBackoffCoolSec, MaxSiteBackoffCoolMinSec)
	}
	if p.BackoffCoolMaxSec < p.BackoffCoolMinSec || p.BackoffCoolMaxSec > MaxSiteBackoffCoolMaxSec {
		return SiteRequestPolicy{}, fmt.Errorf("%s退避后最大冷却时长须不小于最小冷却时长且不超过 %d 秒", siteLabel, MaxSiteBackoffCoolMaxSec)
	}

	p.Preset = DetectSitePolicyPreset(siteID, p)
	return p, nil
}

// NormalizeSitePolicies normalizes a per-site request policy map for all supported sites.
// Unknown site keys are silently ignored for forward compatibility on settings.json v1.
func NormalizeSitePolicies(in map[string]SiteRequestPolicy) (map[string]SiteRequestPolicy, error) {
	all := site.All()
	out := make(map[string]SiteRequestPolicy, len(all))
	for _, sid := range all {
		key := string(sid)
		raw, ok := in[key]
		if !ok {
			out[key] = DefaultSiteRequestPolicy(sid)
			continue
		}
		norm, err := NormalizeSiteRequestPolicy(sid, raw)
		if err != nil {
			return nil, err
		}
		out[key] = norm
	}
	return out, nil
}

// CloneSitePolicies returns a deep copy of policies.
func CloneSitePolicies(in map[string]SiteRequestPolicy) map[string]SiteRequestPolicy {
	if in == nil {
		return nil
	}
	out := make(map[string]SiteRequestPolicy, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// SitePolicy returns the configured (or default balanced) request policy for siteID.
func (s Settings) SitePolicy(siteID site.ID) SiteRequestPolicy {
	if !siteID.Valid() {
		return SiteRequestPolicy{}
	}
	if s.SitePolicies != nil {
		if p, ok := s.SitePolicies[string(siteID)]; ok {
			if norm, err := NormalizeSiteRequestPolicy(siteID, p); err == nil {
				return norm
			}
		}
	}
	return DefaultSiteRequestPolicy(siteID)
}

// AllSitePoliciesDefault reports whether all supported sites currently use the default balanced policy.
func (s Settings) AllSitePoliciesDefault() bool {
	for _, sid := range site.All() {
		if s.SitePolicy(sid).Preset != SitePolicyPresetBalanced {
			return false
		}
	}
	return true
}
