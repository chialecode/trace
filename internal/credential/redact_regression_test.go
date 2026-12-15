package credential

import (
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

func TestShortAndNonSecretCookiesDoNotCorruptOrdinaryLogs(t *testing.T) {
	t.Parallel()
	credDir := filepath.Join(t.TempDir(), "credentials")
	mgr, _, err := OpenManager(credDir)
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}

	// Bilibili store with real-shaped sensitive cookies plus a short 4-digit early DedeUserID.
	const (
		biliSess  = "a1b2c3d4e5f60718a1b2c3d4e5f60718%2C1799999999%2C1a2b3*a1**b2"
		biliCSRF  = "9f8e7d6c5b4a3210fedcba9876543210"
		biliCkMd5 = "0123456789abcdef"
		biliSID   = "ab12cd34"
		biliBuv3  = "SYNTH-BUVID3-99887766infoc"
		biliBuv4  = "SYNTH-BUVID4-55443322-tok"
		biliBNut  = "1799887766"
		biliRT    = "synth_bili_refresh_token_001"
	)
	if _, err := mgr.Bilibili().SaveManual(strings.Join([]string{
		"SESSDATA=" + biliSess,
		"bili_jct=" + biliCSRF,
		"DedeUserID=8888",
		"DedeUserID__ckMd5=" + biliCkMd5,
		"sid=" + biliSID,
		"buvid3=" + biliBuv3,
		"buvid4=" + biliBuv4,
		"b_nut=" + biliBNut,
	}, "; "), biliRT); err != nil {
		t.Fatalf("SaveManual(bilibili): %v", err)
	}

	// Douyin store with real-shaped auth/context cookies, known non-secret hardware/UI
	// cookies, unclassified short/UI/preference cookies, and unknown opaque token cookies.
	const (
		dySess        = "synthdy0123456789abcdef012345678"
		dyTTWID       = "1%7CSynthTtwidPart01234567%7C1760000001%7Cabcdef0123456789abcdef0123456789"
		dyUIFID       = "SYNTH_DY_UIFID_VAL_001"
		dyMSToken     = "SynthMsTokenValue_0123456789abcdef=="
		dyFutureHex   = "9f8e7d6c5b4a3210"
		dyFutureB64   = "AbCdEfGhIjKlMnOpQrSt"
		dyFutureShort = "7d6d" // 4-char unknown AB/UI hex fragment: must NOT poison task IDs
	)
	dyRaw := strings.Join([]string{
		"sessionid=" + dySess,
		"sessionid_ss=" + dySess,
		"ttwid=" + dyTTWID,
		"UIFID=" + dyUIFID,
		"msToken=" + dyMSToken,
		// Known non-secret hardware/UI/preference cookies (must remain stored for WithCookieHardware):
		"dy_swidth=1920",
		"dy_sheight=1080",
		"device_web_cpu_core=16",
		"device_web_memory_size=32",
		"xg_device_score=7.85",
		"is_staff_user=false",
		"login_time=1765000000",
		"IsDouyinActive=true",
		"live_use_vvc=%22false%22",
		"home_can_add_dy_2_desktop=%221%22",
		"download_guide=%223%2F20261201%2F0%22",
		"volume_info=%7B%22isUserMute%22%3Afalse%2C%22volume%22%3A0.5%7D",
		"stream_recommend_feed_params=%7B%22screen_width%22%3A1920%2C%22screen_height%22%3A1080%7D",
		"store-region=cn-sh",
		"ForceUpdateFromVersion=29.1.0",
		"pwa2=%220%7C0%7C3%7C0%22",
		"passport_fe_beating_status=false",
		// Unclassified arbitrary browser UI/viewport/preference cookies:
		"viewport_w=2560",
		"viewport_h=1440",
		"ab_bucket=4096",
		"ui_scale=1.25",
		"ab_hex4=" + dyFutureShort,
		"ui_theme=dark",
		"ui_lang=zh-CN",
		"tab_state=completed",
		"layout_dim=1920x1080",
		"banner_flag=%221%22",
		"opt_bool=%22false%22",
		"last_seen_ts=1765123456",
		"ui_updated=2026-12-13T14:24:35Z",
		"custom_prefs=%7B%22muted%22%3Afalse%7D",
		// Unclassified opaque tokens that MUST still be redacted:
		"x_future_gw_token=" + dyFutureHex,
		"x_future_b64_tok=" + dyFutureB64,
		// Self-collision guard: literal REDACTED substring must never break idempotence:
		"weird_marker=REDACTED",
	}, "; ")
	if _, err := mgr.Douyin().SaveDouyinManual(dyRaw); err != nil {
		t.Fatalf("SaveDouyinManual: %v", err)
	}

	// Verify hardware alignment cookies are still preserved in outbound Douyin CookieHeader.
	dyHdr := mgr.Douyin().CookieHeader()
	for _, wantPair := range []string{"dy_swidth=1920", "dy_sheight=1080", "device_web_cpu_core=16", "device_web_memory_size=32"} {
		if !strings.Contains(dyHdr, wantPair) {
			t.Fatalf("Douyin CookieHeader missing hardware cookie %q: %s", wantPair, dyHdr)
		}
	}

	// Weibo & X stores populated simultaneously to test full 4-site Manager redaction.
	if _, err := mgr.Weibo().SaveVerifiedWeiboManual(map[string]string{
		"SUB":           "_2A25synthWbSubVal001==",
		"SUBP":          "0033synthWbSubpVal002",
		"ALF":           "1799999304",
		"SSOLoginState": "1760000307",
		"XSRF-TOKEN":    "synthWbXsrfVal003",
		"MLOGIN":        "1",
	}, WeiboProfile{UID: "1000000001", Uname: "合成微博用户"}); err != nil {
		t.Fatalf("SaveVerifiedWeiboManual: %v", err)
	}
	if _, err := mgr.X().SaveVerifiedXManual(map[string]string{
		"auth_token": "0123456789abcdef0123456789abcdef01234567",
		"ct0":        "ABCDEF0123456789synthXCt0Val001",
		"twid":       "u%3D1000000000000000403",
		"guest_id":   "v1%3A170000000000000404",
		"kdt":        "synthXKdtVal001abcdef",
	}, XProfile{RestID: "1000000000000000403", ScreenName: "example_user"}); err != nil {
		t.Fatalf("SaveVerifiedXManual: %v", err)
	}

	ordinaryLogs := []string{
		"download task dl-10597d6d1440 (bilibili) -> completed",
		"download task dl-abcd88881920 (douyin) -> running",
		"cache_queue tick site=weibo cached=1440 skipped=1080 total=2560 failed=0",
		"parse ok site=weibo post=4843751216144007 items=1920",
		"parse ok site=x post=1111192091303346176 aweme=7300000000008888001",
		"live hls rollover: site=bilibili room=10804096 part=part-001.mp4 reason=seq_gap from_seq=123414407 to_seq=123414415",
		`diag video=1920x1080 ver=29.1.0 score=7.85 scale=1.25 theme=dark lang=zh-CN region=cn-sh state=completed ok=false active=true at=1765000000 ts=1765123456 updated=2026-12-13T14:24:35Z json={"muted":false,"n":"1"}`,
		`already scrubbed token=[REDACTED] status=completed`,
	}
	for _, line := range ordinaryLogs {
		for label, fn := range map[string]func(string) string{
			"manager":  mgr.RedactString,
			"douyin":   mgr.Douyin().RedactString,
			"bilibili": mgr.Bilibili().RedactString,
		} {
			got := fn(line)
			if got != line {
				t.Fatalf("%s RedactString corrupted ordinary log:\ngot:  %q\nwant: %q", label, got, line)
			}
		}
	}

	// Unclassified opaque extended cookies must still be scrubbed when leaked bare.
	opaqueLeak := fmt.Sprintf("bare_hex=%s bare_b64=%s", dyFutureHex, dyFutureB64)
	redactedOpaque := mgr.RedactString(opaqueLeak)
	for _, sec := range []string{dyFutureHex, dyFutureB64} {
		if strings.Contains(redactedOpaque, sec) {
			t.Fatalf("Manager.RedactString leaked unclassified opaque token %q in %q", sec, redactedOpaque)
		}
	}
	if again := mgr.RedactString(redactedOpaque); again != redactedOpaque {
		t.Fatalf("Manager.RedactString not idempotent on opaque leak:\nfirst:  %q\nsecond: %q", redactedOpaque, again)
	}

	// Short Bilibili DedeUserID=8888 must not corrupt bare "8888", yet named DedeUserID=8888 MUST be redacted.
	namedDede := `Cookie: DedeUserID=8888; json={"DedeUserID":"8888"} enc=DedeUserID%3D8888`
	redactedDede := mgr.RedactString(namedDede)
	if strings.Contains(redactedDede, "8888") {
		t.Fatalf("named DedeUserID=8888 leaked in %q", redactedDede)
	}
	if again := mgr.RedactString(redactedDede); again != redactedDede {
		t.Fatalf("named DedeUserID redaction not idempotent:\nfirst:  %q\nsecond: %q", redactedDede, again)
	}
}

func TestCompositeCookieSubTokensRedactedAcrossSites(t *testing.T) {
	t.Parallel()
	credDir := filepath.Join(t.TempDir(), "credentials")
	mgr, _, err := OpenManager(credDir)
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}

	const (
		biliSessHead = "a1b2c3d4e5f60718a1b2c3d4e5f60718"
		biliSessTS   = "1799999999"
		biliSessTail = "1a2b3*a1**b2"
		biliSessRaw  = biliSessHead + "%2C" + biliSessTS + "%2C" + biliSessTail

		ucpSubPlus = "synthUcpSubTok2602+plus=="
		ucpRaw     = "1.0.0-" + ucpSubPlus
		ssidUcpSub = "synthSsidUcpSubTok2603"
		ssidUcpRaw = "1.0.0-" + ssidUcpSub

		guardSubTok = "synthGuardSubTok01234567"
		guardTS     = "1760000000"
		guardTTL    = "5184000"
		guardGMT    = "Sun, 01-Feb-2027 00:00:00 GMT"
		guardRaw    = guardSubTok + "%7C" + guardTS + "%7C" + guardTTL + "%7C" + "Sun%2C%2001-Feb-2027%2000%3A00%3A00%20GMT"

		ttwidSub1 = "SynthTtwidSubTok01234567"
		ttwidTS   = "1760000001"
		ttwidSub2 = "0123456789abcdef0123456789abcdef"
		ttwidRaw  = "1%7C" + ttwidSub1 + "%7C" + ttwidTS + "%7C" + ttwidSub2

		authStat1   = "fedcba9876543210fedcba9876543210"
		authStat2   = "1122334455667788aabbccddeeff0011"
		authStatRaw = authStat1 + "%2C" + authStat2
	)

	if _, err := mgr.Bilibili().SaveManual("SESSDATA="+biliSessRaw+"; bili_jct=synth_bili_jct_composite", ""); err != nil {
		t.Fatalf("SaveManual(bilibili): %v", err)
	}
	if _, err := mgr.Douyin().SaveDouyinManual(strings.Join([]string{
		"sessionid=synth_dy_sess_composite_01",
		"sid_ucp_v1=" + ucpRaw,
		"ssid_ucp_v1=" + ssidUcpRaw,
		"sid_guard=" + guardRaw,
		"ttwid=" + ttwidRaw,
		"passport_auth_status=" + authStatRaw,
	}, "; ")); err != nil {
		t.Fatalf("SaveDouyinManual: %v", err)
	}

	// Truncated composite sub-tokens (both bare and URL-encoded) must be redacted.
	leaked := strings.Join([]string{
		"bili_head=" + biliSessHead + " bili_tail=" + biliSessTail,
		"ucp_sub=" + ucpSubPlus + " ucp_enc=" + url.QueryEscape(ucpSubPlus),
		"ssid_ucp_sub=" + ssidUcpSub,
		"guard_sub=" + guardSubTok,
		"ttwid_1=" + ttwidSub1 + " ttwid_2=" + ttwidSub2,
		"auth_1=" + authStat1 + " auth_2=" + authStat2,
	}, "\n")
	redacted := mgr.RedactString(leaked)
	for _, sec := range []string{
		biliSessHead, biliSessTail,
		ucpSubPlus, url.QueryEscape(ucpSubPlus),
		ssidUcpSub,
		guardSubTok,
		ttwidSub1, ttwidSub2,
		authStat1, authStat2,
	} {
		if strings.Contains(redacted, sec) {
			t.Fatalf("Manager.RedactString leaked composite sub-token %q in:\n%s", sec, redacted)
		}
	}
	if again := mgr.RedactString(redacted); again != redacted {
		t.Fatalf("Manager.RedactString not idempotent on composite leak:\nfirst:  %q\nsecond: %q", redacted, again)
	}

	// Non-secret timestamps, TTLs, and GMT dates inside composite cookies must NOT corrupt logs.
	benign := fmt.Sprintf("ts=%s ttl=%s ttwid_ts=%s bili_ts=%s date=%s count=1",
		guardTS, guardTTL, ttwidTS, biliSessTS, guardGMT)
	if got := mgr.RedactString(benign); got != benign {
		t.Fatalf("composite numeric/date segments corrupted benign log:\ngot:  %q\nwant: %q", got, benign)
	}
}

func TestAllFourSitesTransientNamedFieldRedactionAndIdempotence(t *testing.T) {
	t.Parallel()
	credDir := filepath.Join(t.TempDir(), "credentials")
	mgr, _, err := OpenManager(credDir)
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}

	// All 4 stores are logged out: named-key regex redaction must still scrub transient
	// secrets across raw KV, quoted KV, JSON, URL-encoded KV, and headers.
	cases := []struct {
		name    string
		in      string
		secrets []string
		target  func(string) string
	}{
		{
			name: "bilibili_named_kv_json_enc",
			in: strings.Join([]string{
				`Cookie: SESSDATA=bili_tr_sess_1; bili_jct="bili_tr_jct_2"; DedeUserID__ckMd5=bili_tr_md5_3; DedeUserID=8888; buvid3=bili_tr_b3_4; buvid4=bili_tr_b4_5; b_nut=1799000001; ac_time_value=bili_tr_act_6; refresh_token=bili_tr_rt_7`,
				`json={"SESSDATA":"bili_j_sess","bili_jct":"bili_j_jct","DedeUserID__ckMd5":"bili_j_md5","DedeUserID":"9999","ac_time_value":"bili_j_act","refresh_token":"bili_j_rt"}`,
				url.QueryEscape("SESSDATA=bili_e_sess&bili_jct=bili_e_jct&DedeUserID__ckMd5=bili_e_md5&ac_time_value=bili_e_act&refresh_token=bili_e_rt"),
			}, "\n"),
			secrets: []string{
				"bili_tr_sess_1", "bili_tr_jct_2", "bili_tr_md5_3", "8888",
				"bili_tr_b3_4", "bili_tr_b4_5", "1799000001", "bili_tr_act_6", "bili_tr_rt_7",
				"bili_j_sess", "bili_j_jct", "bili_j_md5", "9999", "bili_j_act", "bili_j_rt",
				"bili_e_sess", "bili_e_jct", "bili_e_md5", "bili_e_act", "bili_e_rt",
			},
			target: mgr.Bilibili().RedactString,
		},
		{
			name: "douyin_named_kv_json_enc_headers",
			in: strings.Join([]string{
				`Cookie: sessionid=dy_tr_sess_1; sessionid_ss="dy_tr_sess_ss_2"; sid_tt=dy_tr_sidtt_3; uid_tt=dy_tr_uidtt_4; uid_tt_ss=dy_tr_uidttss_5; sid_guard=dy_tr_guard_6; odin_tt=dy_tr_odin_7; passport_csrf_token=dy_tr_csrf_8; passport_csrf_token_default=dy_tr_csrfdef_9; sid_ucp_v1=1.0.0-dy_tr_ucp_10; ssid_ucp_v1=1.0.0-dy_tr_ssucp_11; sso_uid_tt=dy_tr_ssouid_12; sso_uid_tt_ss=dy_tr_ssouidss_13; passport_auth_status=dy_tr_pauth_14; n_mh=dy_tr_nmh_15; ttwid=dy_tr_ttwid_16; UIFID=dy_tr_uifid_17; UIFID_TEMP=dy_tr_uifidtemp_18; uifidtemp=dy_tr_uifidlow_19; msToken=dy_tr_mstok_20; s_v_web_id=verify_dy_tr_21; __ac_nonce=dy_tr_nonce_22; __ac_signature=dy_tr_acsig_23; d_ticket=dy_tr_dtkt_24; x-web-secsdk-uid=dy_tr_secuid_25; _waftokenid=dy_tr_waf_26; ttcid=dy_tr_ttcid_27; tt_scid=dy_tr_ttscid_28; bd_ticket_guard_client_data=dy_tr_guarddata_29; _bd_ticket_crypt_cookie=dy_tr_crypt_30; x_tt_token=dy_tr_xtt_31; a_bogus=dy_tr_abogus_32`,
				`json={"sessionid":"dy_j_sess","ttwid":"dy_j_ttwid","UIFID":"dy_j_uifid","msToken":"dy_j_ms","sid_ucp_v1":"1.0.0-dy_j_ucp","x-secsdk-web-signature":"dy_j_secsig","a_bogus":"dy_j_abogus"}`,
				url.QueryEscape("Cookie: sessionid=dy_e_sess; sid_guard=dy_e_guard; ttwid=dy_e_ttwid; msToken=dy_e_ms; a_bogus=dy_e_abogus"),
				`headers: (uifid: dy_h_uifid; x-secsdk-web-signature: "dy_h_secsig"; X-Secsdk-Csrf-Token: dy_h_seccsrf)`,
				url.QueryEscape("x-secsdk-web-signature: dy_he_secsig"),
			}, "\n"),
			secrets: []string{
				"dy_tr_sess_1", "dy_tr_sess_ss_2", "dy_tr_sidtt_3", "dy_tr_uidtt_4", "dy_tr_uidttss_5",
				"dy_tr_guard_6", "dy_tr_odin_7", "dy_tr_csrf_8", "dy_tr_csrfdef_9", "dy_tr_ucp_10",
				"dy_tr_ssucp_11", "dy_tr_ssouid_12", "dy_tr_ssouidss_13", "dy_tr_pauth_14", "dy_tr_nmh_15",
				"dy_tr_ttwid_16", "dy_tr_uifid_17", "dy_tr_uifidtemp_18", "dy_tr_uifidlow_19", "dy_tr_mstok_20",
				"verify_dy_tr_21", "dy_tr_nonce_22", "dy_tr_acsig_23", "dy_tr_dtkt_24", "dy_tr_secuid_25",
				"dy_tr_waf_26", "dy_tr_ttcid_27", "dy_tr_ttscid_28", "dy_tr_guarddata_29", "dy_tr_crypt_30",
				"dy_tr_xtt_31", "dy_tr_abogus_32",
				"dy_j_sess", "dy_j_ttwid", "dy_j_uifid", "dy_j_ms", "dy_j_ucp", "dy_j_secsig", "dy_j_abogus",
				"dy_e_sess", "dy_e_guard", "dy_e_ttwid", "dy_e_ms", "dy_e_abogus",
				"dy_h_uifid", "dy_h_secsig", "dy_h_seccsrf", "dy_he_secsig",
			},
			target: mgr.Douyin().RedactString,
		},
		{
			name: "weibo_named_kv_json_enc",
			in: strings.Join([]string{
				`Cookie: SUB=wb_tr_sub_1; SUBP=wb_tr_subp_2; WBPSESS=wb_tr_wbp_3; XSRF-TOKEN=wb_tr_xsrf_4; qrid=wb_tr_qrid_5`,
				`X-XSRF-TOKEN: wb_h_xsrf_6`,
			}, "\n"),
			secrets: []string{"wb_tr_sub_1", "wb_tr_subp_2", "wb_tr_wbp_3", "wb_tr_xsrf_4", "wb_tr_qrid_5", "wb_h_xsrf_6"},
			target:  mgr.Weibo().RedactString,
		},
		{
			name: "x_named_kv_header_bearer",
			in: strings.Join([]string{
				`Cookie: auth_token=x_tr_auth_1; ct0=x_tr_ct0_2; kdt=x_tr_kdt_3`,
				`x-csrf-token: x_h_ct0_4 Authorization: Bearer x_h_bearer_5`,
			}, "\n"),
			secrets: []string{"x_tr_auth_1", "x_tr_ct0_2", "x_tr_kdt_3", "x_h_ct0_4", "x_h_bearer_5"},
			target:  mgr.X().RedactString,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for label, fn := range map[string]func(string) string{
				"site-store": tc.target,
				"manager":    mgr.RedactString,
			} {
				got := fn(tc.in)
				for _, sec := range tc.secrets {
					if strings.Contains(got, sec) {
						t.Fatalf("%s RedactString(%s) leaked %q in:\n%s", label, tc.name, sec, got)
					}
				}
				if again := fn(got); again != got {
					t.Fatalf("%s RedactString(%s) not idempotent:\nfirst:  %q\nsecond: %q", label, tc.name, got, again)
				}
			}
		})
	}

	// Nil Store receiver must still scrub Bilibili, Douyin, and X named fields safely.
	var nilStore *Store
	nilIn := "SESSDATA=nil_bili_1; sessionid=nil_dy_2; auth_token=nil_x_3"
	nilOut := nilStore.RedactString(nilIn)
	for _, sec := range []string{"nil_bili_1", "nil_dy_2", "nil_x_3"} {
		if strings.Contains(nilOut, sec) {
			t.Fatalf("nil Store.RedactString leaked %q in %q", sec, nilOut)
		}
	}
	if again := nilStore.RedactString(nilOut); again != nilOut {
		t.Fatalf("nil Store.RedactString not idempotent: %q -> %q", nilOut, again)
	}
}
