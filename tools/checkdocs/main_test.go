package main

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckdocsPositiveAndNegativeCases(t *testing.T) {
	// 1. Clean synthetic repo + synthetic reference index
	repoDir := t.TempDir()
	refDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(refDir, "README.md"), []byte("# Ref\n\n### ExampleOrg/SecretReferenceRepo\n"), 0o600); err != nil {
		t.Fatalf("write ref README: %v", err)
	}

	targetMD := "# Target Doc\n\n<a id=\"custom-anchor\"></a>\n## Section One\nText mentioning `sessionid=`, `Set-Cookie: msToken=...`, `&a_bogus=<百分号编码>`, and `x-signature=<签名>` as placeholders.\n"
	if err := os.WriteFile(filepath.Join(repoDir, "target.md"), []byte(targetMD), 0o600); err != nil {
		t.Fatalf("write target.md: %v", err)
	}
	validMD := "# Main\n\nSee [sec](target.md#section-one) and [custom](target.md#custom-anchor).\n"
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte(validMD), 0o600); err != nil {
		t.Fatalf("write README.md: %v", err)
	}

	findings, msg, err := Run(repoDir, refDir)
	if err != nil {
		t.Fatalf("Run valid repo: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected 0 findings on valid repo, got %v", findings)
	}
	if !strings.Contains(msg, "loaded 2 reference terms") {
		t.Fatalf("unexpected msg: %q", msg)
	}

	// 2. Missing reference index should skip gracefully (CI behavior)
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)
	findings, msg, err = Run(filepath.Join(t.TempDir()), emptyRefDir)
	if err != nil || len(findings) != 0 {
		t.Fatalf("Run without ref index failed: findings=%v err=%v", findings, err)
	}
	if !strings.Contains(msg, "skipping reference-name check") {
		t.Fatalf("expected skip message when ref index missing, got %q", msg)
	}

	// 3. Negative cases: broken link, missing anchor, local path, cookie leak, reference project name
	badMD := strings.Join([]string{
		"# Bad Doc",
		"- Broken file: [missing](does-not-exist.md)",
		"- Broken anchor: [bad anchor](target.md#no-such-anchor)",
		"- Local path: C:\\Users\\alice\\secret.txt",
		"- Cookie leak: SESSDATA=abcdef1234567890",
		"- Reference leak: borrowed from SecretReferenceRepo",
	}, "\n")
	if err := os.WriteFile(filepath.Join(repoDir, "BAD.md"), []byte(badMD), 0o600); err != nil {
		t.Fatalf("write BAD.md: %v", err)
	}

	findings, _, err = Run(repoDir, refDir)
	if err != nil {
		t.Fatalf("Run bad repo: %v", err)
	}
	wantSubstrings := []string{
		"broken link target \"does-not-exist.md\"",
		"missing anchor #no-such-anchor",
		"contains local Windows absolute path",
		"contains Cookie/token value",
		"contains reference project name \"SecretReferenceRepo\"",
	}
	joined := strings.Join(findings, "\n")
	for _, want := range wantSubstrings {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected finding containing %q, got:\n%s", want, joined)
		}
	}

	// 4. Douyin secret/sentinel & trace-remote token leak detection + redaction
	secretLeaks := []struct {
		name      string
		line      string
		want      string
		rawSecret string
	}{
		{"sessionid", "Cookie: sessionid=0123456789abcdef0123456789abcdef", "contains Cookie/token value", "0123456789abcdef0123456789abcdef"},
		{"sessionid_ss", "Cookie: sessionid_ss=fedcba9876543210fedcba9876543210", "contains Cookie/token value", "fedcba9876543210fedcba9876543210"},
		{"sid_guard", "Cookie: sid_guard=tok123%7C1760000000%7C5184000", "contains Cookie/token value", "tok123%7C1760000000%7C5184000"},
		{"msToken", "Cookie: msToken=AbCdEfGhIjKlMnOp123456", "contains Cookie/token value", "AbCdEfGhIjKlMnOp123456"},
		{"UIFID", "Cookie: UIFID=synth_uifid_secret_001", "contains Cookie/token value", "synth_uifid_secret_001"},
		{"ttwid", "Cookie: ttwid=1%7Csynth_ttwid_secret_002", "contains Cookie/token value", "synth_ttwid_secret_002"},
		{"odin_tt", "Cookie: odin_tt=synth_odin_secret_003", "contains Cookie/token value", "synth_odin_secret_003"},
		{"sid_tt", "Cookie: sid_tt=synth_sid_tt_secret_004", "contains Cookie/token value", "synth_sid_tt_secret_004"},
		{"uid_tt", "Cookie: uid_tt=synth_uid_tt_secret_005", "contains Cookie/token value", "synth_uid_tt_secret_005"},
		{"ac_signature", "Cookie: __ac_signature=_02B4Z6wo00f01synthsig", "contains Cookie/token value", "_02B4Z6wo00f01synthsig"},
		{"trace_remote", "Code: trace-remote:1:eyJ0b2tlbiI6InN5bnRoX3NlY3JldCJ9", "contains Cookie/token value", "eyJ0b2tlbiI6InN5bnRoX3NlY3JldCJ9"},
		{"a_bogus_url", "URL: https://www.douyin.com/aweme/v1/web/aweme/detail/?aweme_id=7300000000000000001&a_bogus=dJUnkqSiQoWb", "contains signed URL", "dJUnkqSiQoWb"},
		{"x_signature_url", "CDN: https://v3-web.douyinvod.com/video/tos/cn/1/?x-expires=1763003600&x-signature=9f8e7d6c5b4a", "contains signed URL", "9f8e7d6c5b4a"},
		{"x_signature_path_url", "CDN: https://v3-web.douyinvod.com/video/x-signature/7a6b5c4d3e2f/clip.mp4", "contains signed URL", "7a6b5c4d3e2f"},
	}
	for _, tc := range secretLeaks {
		t.Run(tc.name, func(t *testing.T) {
			caseDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(caseDir, "LEAK.md"), []byte("# Leak\n\n"+tc.line+"\n"), 0o600); err != nil {
				t.Fatalf("write LEAK.md (%s): %v", tc.name, err)
			}
			gotFindings, _, err := Run(caseDir, emptyRefDir)
			if err != nil {
				t.Fatalf("Run(%s): %v", tc.name, err)
			}
			joinedGot := strings.Join(gotFindings, "\n")
			if !strings.Contains(joinedGot, tc.want) {
				t.Fatalf("%s: expected finding %q, got: %v", tc.name, tc.want, gotFindings)
			}
			if strings.Contains(joinedGot, tc.rawSecret) {
				t.Fatalf("%s: raw secret %q leaked into finding output: %s", tc.name, tc.rawSecret, joinedGot)
			}
			if !strings.Contains(joinedGot, "<redacted>") {
				t.Fatalf("%s: expected <redacted> in finding output: %s", tc.name, joinedGot)
			}
		})
	}
}

func TestCheckdocsBroadenedPathsAndPlaceholders(t *testing.T) {
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)

	t.Run("non-CD Windows drives and /home/<user>/ detected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			line string
			want string
		}{
			{"E drive", `Path: E:\Projects\trace`, "contains local Windows absolute path"},
			{"z drive lowercase", `Path: z:\work\file.txt`, "contains local Windows absolute path"},
			{"unix home user", `Path: /home/alice/notes.md`, "contains local Unix home path"},
			{"unix home runner", `Path: /home/runner/work/trace`, "contains local Unix home path"},
			{"macOS Users", `Path: /Users/devuser/trace`, "contains local Unix home path"},
		} {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "DOC.md"), []byte("# Doc\n\n"+tc.line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			findings, _, err := Run(dir, emptyRefDir)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if !strings.Contains(strings.Join(findings, "\n"), tc.want) {
				t.Fatalf("%s: expected %q, got %v", tc.name, tc.want, findings)
			}
		}
	})

	t.Run("UI route /home and placeholder trace-remote:1: are allowed", func(t *testing.T) {
		dir := t.TempDir()
		doc := "# Safe Doc\n\nRoute `/home` and prefix `trace-remote:1:` are placeholders.\n"
		if err := os.WriteFile(filepath.Join(dir, "SAFE.md"), []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		findings, _, err := Run(dir, emptyRefDir)
		if err != nil || len(findings) != 0 {
			t.Fatalf("unexpected findings for safe placeholders: %v err=%v", findings, err)
		}
	})
}

func TestCheckdocsNestedFencesAndCodeBlockHeadings(t *testing.T) {
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)

	dir := t.TempDir()
	// Target has a real heading and a # comment inside both 3-backtick and 4-backtick fences.
	target := strings.Join([]string{
		"# Real Title",
		"",
		"```bash",
		"# comment-in-code-block",
		"```",
		"",
		"````markdown",
		"```bash",
		"# comment-in-nested-fence",
		"```",
		"[fake-link-in-nested-fence](does-not-exist.md)",
		"````",
		"",
		"## Real Section",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "target.md"), []byte(target), 0o600); err != nil {
		t.Fatal(err)
	}
	index := strings.Join([]string{
		"# Index",
		"- Valid: [real](target.md#real-section)",
		"- Bad code comment anchor: [bad1](target.md#comment-in-code-block)",
		"- Bad nested comment anchor: [bad2](target.md#comment-in-nested-fence)",
		"",
		"````markdown",
		"```",
		"[ignored](missing-inside-4-fence.md)",
		"```",
		"````",
		"- Real broken link after 4-fence: [real-broken](missing-after-4-fence.md)",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(index), 0o600); err != nil {
		t.Fatal(err)
	}

	findings, _, err := Run(dir, emptyRefDir)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(findings, "\n")
	for _, want := range []string{
		"missing anchor #comment-in-code-block",
		"missing anchor #comment-in-nested-fence",
		`broken link target "missing-after-4-fence.md"`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected finding %q, got:\n%s", want, joined)
		}
	}
	for _, forbid := range []string{
		"does-not-exist.md",
		"missing-inside-4-fence.md",
		"#real-section",
	} {
		if strings.Contains(joined, forbid) {
			t.Fatalf("unexpected finding mentioning %q:\n%s", forbid, joined)
		}
	}
}

func TestCheckdocsWeiboSecretsAndPlaceholders(t *testing.T) {
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)

	leaks := []struct {
		name      string
		line      string
		want      string
		rawSecret string
	}{
		{"weibo_sub", "Cookie: SUB=_2A25SynthSubToken0001abcdef", "contains Cookie/token value", "_2A25SynthSubToken0001abcdef"},
		{"weibo_subp", "Cookie: SUBP=0033WrSXqPxfM725Ws9jqgMF55529P9D", "contains Cookie/token value", "0033WrSXqPxfM725Ws9jqgMF55529P9D"},
		{"weibo_xsrf_token", "Cookie: XSRF-TOKEN=AbCdEfGh123456_7890-XyZ", "contains Cookie/token value", "AbCdEfGh123456_7890-XyZ"},
		{"weibo_wbpsess", "Cookie: WBPSESS=Dt2hbAUaXSynthWbpsess0123==", "contains Cookie/token value", "Dt2hbAUaXSynthWbpsess0123=="},
		{"weibo_scf", "Cookie: SCF=AlSynthScfToken0123456789._-", "contains Cookie/token value", "AlSynthScfToken0123456789._-"},
		{"weibo_alf", "Cookie: ALF=1795000000", "contains Cookie/token value", "1795000000"},
		{"weibo_sso_login_state", "Cookie: SSOLoginState=1763700000", "contains Cookie/token value", "1763700000"},
		{"weibo_suhb", "Cookie: SUHB=02M_SynthSuhb001", "contains Cookie/token value", "02M_SynthSuhb001"},
		{"weibo_pc_token", "Cookie: PC_TOKEN=0123456789abcdef0123456789abcdef", "contains Cookie/token value", "0123456789abcdef0123456789abcdef"},
		{"weibo_t_wm", "Cookie: _T_WM=fedcba9876543210fedcba9876543210", "contains Cookie/token value", "fedcba9876543210fedcba9876543210"},
		{"weibo_video_signed_url", "CDN: https://f.video.weibocdn.com/o0/synth01.mp4?Expires=1763700000&ssig=AbCdEf%2B12%3D&KID=unistore,video", "contains signed URL", "AbCdEf%2B12%3D"},
		{"weibo_livephoto_signed_url", "CDN: https://livephoto.us.sinaimg.cn/001synth.mov?ssig=9f8e7d6c5b&Expires=1763700000&KID=unistore,video", "contains signed URL", "9f8e7d6c5b"},
		{"weibo_expires_kid_url", "CDN: https://f.video.weibocdn.com/o0/synth02.mp4?Expires=1763700000&KID=unistore,video", "contains signed URL", "1763700000"},
		{"weibo_kid_expires_url", "CDN: https://f.video.weibocdn.com/o0/synth03.mp4?KID=unistore,video&Expires=1763700000", "contains signed URL", "1763700000"},
		{"weibo_bare_signed_query", "Query: Expires=1763700000&ssig=SynthSig9876&KID=unistore,video", "contains signed URL", "SynthSig9876"},
		{"weibo_qmarkless_amp_url", "CDN: https://f.video.weibocdn.com/o0/synth01.mp4&ssig=SecretSig1234", "contains signed URL", "SecretSig1234"},
		{"weibo_qmarkless_json_amp_url", `CDN: https://f.video.weibocdn.com/o0/synth01.mp4\u0026ssig=SecretJsonSig5678`, "contains signed URL", "SecretJsonSig5678"},
		{"weibo_livephoto_encoded_url", "CDN: https://video.weibo.com/media/play?livephoto=https%3A%2F%2Flivephoto.us.sinaimg.cn%2F001synth.mov%3FExpires%3D1763700000%26ssig%3DEncLiveSig1234%26KID%3Dunistore%2Cvideo", "contains signed URL", "EncLiveSig1234"},
		{"weibo_livephoto_encoded_exp_kid", "CDN: https://video.weibo.com/media/play?livephoto=https%3A%2F%2Flivephoto.us.sinaimg.cn%2F001synth.mov%3FExpires%3D1763700001%26KID%3Dunistore%2Cvideo", "contains signed URL", "1763700001"},
		{"weibo_livephoto_encoded_bare", "Encoded: https%3A%2F%2Flivephoto.us.sinaimg.cn%2F001synth.mov%3FExpires%3D1763700002%26ssig%3DBareEncSig9999%26KID%3Dunistore%2Cvideo", "contains signed URL", "BareEncSig9999"},
	}
	for _, tc := range leaks {
		t.Run(tc.name, func(t *testing.T) {
			caseDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(caseDir, "LEAK.md"), []byte("# Leak\n\n"+tc.line+"\n"), 0o600); err != nil {
				t.Fatalf("write LEAK.md (%s): %v", tc.name, err)
			}
			gotFindings, _, err := Run(caseDir, emptyRefDir)
			if err != nil {
				t.Fatalf("Run(%s): %v", tc.name, err)
			}
			joinedGot := strings.Join(gotFindings, "\n")
			if !strings.Contains(joinedGot, tc.want) {
				t.Fatalf("%s: expected finding %q, got: %v", tc.name, tc.want, gotFindings)
			}
			if strings.Contains(joinedGot, tc.rawSecret) {
				t.Fatalf("%s: raw secret %q leaked into finding output: %s", tc.name, tc.rawSecret, joinedGot)
			}
			if !strings.Contains(joinedGot, "<redacted>") {
				t.Fatalf("%s: expected <redacted> in finding output: %s", tc.name, joinedGot)
			}
		})
	}

	t.Run("placeholders and public URLs allowed", func(t *testing.T) {
		dir := t.TempDir()
		safeDoc := strings.Join([]string{
			"# Weibo Safe Placeholders",
			"",
			"- Cookie placeholders: `SUB=<合成占位>`, `SUB=<synthetic>`, `XSRF-TOKEN=<合成占位>`, `WBPSESS=<synthetic>`, `SUBP=<placeholder>`, `SCF=<placeholder>`, `ALF=<Unix秒>`, `SSOLoginState=<Unix秒>`.",
			"- Bare key mentions: `SUB=` / `SUBP=` / `XSRF-TOKEN=` / `WBPSESS=` / `SUB=...` / `SUB=[REDACTED]`.",
			"- Lowercase query parameter: `/library?type=&sub=subscription_0001&mid=`.",
			"- Signed URL placeholders: `Expires=<Unix秒>&ssig=<合成签名>&KID=unistore,video`.",
			"- Full URL placeholders: `https://f.video.weibocdn.com/o0/demo.mp4?Expires=<Unix秒>&ssig=<合成签名>&KID=unistore,video`.",
			"- Reordered URL placeholder: `https://f.video.weibocdn.com/o0/demo.mp4?KID=unistore,video&Expires=<Unix秒>&ssig=<合成签名>`.",
			"- Encoded LivePhoto placeholder: `https://video.weibo.com/media/play?livephoto=https%3A%2F%2Flivephoto.us.sinaimg.cn%2F001synth.mov%3FExpires%3D<Unix秒>%26ssig%3D<合成签名>%26KID%3Dunistore%2Cvideo`.",
			"- Public image URL: `https://wx1.sinaimg.cn/large/001SynThPic01ly1synthetic00001.jpg`.",
		}, "\n")
		if err := os.WriteFile(filepath.Join(dir, "SAFE.md"), []byte(safeDoc), 0o600); err != nil {
			t.Fatal(err)
		}
		findings, _, err := Run(dir, emptyRefDir)
		if err != nil || len(findings) != 0 {
			t.Fatalf("unexpected findings for Weibo placeholders: %v (err=%v)", findings, err)
		}
	})

	t.Run("actual docs/research/weibo.md has no secret false positives", func(t *testing.T) {
		weiboDocPath := filepath.Join("..", "..", "docs", "research", "weibo.md")
		raw, err := os.ReadFile(weiboDocPath)
		if err != nil {
			t.Fatalf("read %s: %v", weiboDocPath, err)
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "weibo.md"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		findings, _, err := Run(dir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run on weibo.md copy: %v", err)
		}
		for _, f := range findings {
			if strings.Contains(f, "Cookie/token") || strings.Contains(f, "signed URL") {
				t.Fatalf("false positive on docs/research/weibo.md: %s", f)
			}
		}
	})
}

func TestCheckdocsXSecretsAndPlaceholders(t *testing.T) {
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)

	synthAuth := "0123456789abcdef0123456789abcdef01234567"
	synthCT0 := "abcdef0123456789abcdef0123456789"
	synthKDT := "synthKdtDeviceToken000123456789"
	synthWebBearer := "AAAAAAAAAAAAAAAAAAAAASynthWebBearer0001%3D%3D"

	leaks := []struct {
		name      string
		line      string
		want      string
		rawSecret string
	}{
		{"x_auth_token", "Cookie: auth_token=" + synthAuth, "contains Cookie/token value", synthAuth},
		{"x_auth_token_quoted", `Cookie: auth_token="` + synthAuth + `"`, "contains Cookie/token value", synthAuth},
		{"x_auth_token_encoded", "Encoded: auth_token%3D" + synthAuth, "contains Cookie/token value", synthAuth},
		{"x_auth_token_query_escaped", "Query: " + url.QueryEscape("Cookie: auth_token="+synthAuth+"; ct0="+synthCT0+"; kdt="+synthKDT), "contains Cookie/token value", synthAuth},
		{"x_auth_token_json", `JSON: {"auth_token":"` + synthAuth + `"}`, "contains Cookie/token value", synthAuth},
		{"x_ct0", "Cookie: ct0=" + synthCT0, "contains Cookie/token value", synthCT0},
		{"x_ct0_encoded", "Encoded: ct0%3d" + synthCT0, "contains Cookie/token value", synthCT0},
		{"x_ct0_json", `JSON: {"ct0":"` + synthCT0 + `"}`, "contains Cookie/token value", synthCT0},
		{"x_kdt", "Cookie: kdt=" + synthKDT, "contains Cookie/token value", synthKDT},
		{"x_kdt_encoded", "Encoded: kdt%3D" + synthKDT, "contains Cookie/token value", synthKDT},
		{"x_kdt_json", `JSON: {"kdt":"` + synthKDT + `"}`, "contains Cookie/token value", synthKDT},
		{"x_csrf_header", "x-csrf-token: " + synthCT0, "contains Cookie/token value", synthCT0},
		{"x_csrf_header_upper_quoted", `X-CSRF-Token: "` + synthCT0 + `"`, "contains Cookie/token value", synthCT0},
		{"x_csrf_kv", "x-csrf-token=" + synthCT0, "contains Cookie/token value", synthCT0},
		{"x_csrf_kv_encoded", "x-csrf-token%3D" + synthCT0, "contains Cookie/token value", synthCT0},
		{"x_csrf_query_escaped", url.QueryEscape("x-csrf-token: " + synthCT0), "contains Cookie/token value", synthCT0},
		{"x_csrf_path_escaped", url.PathEscape("x-csrf-token: " + synthCT0), "contains Cookie/token value", synthCT0},
		{"x_csrf_json", `JSON: {"x-csrf-token":"` + synthCT0 + `"}`, "contains Cookie/token value", synthCT0},
		{"x_bearer_header", "Authorization: Bearer " + synthWebBearer, "contains Cookie/token value", synthWebBearer},
		{"x_bearer_json", `JSON: {"Authorization":"Bearer AAAAAAAAAAAAAAAAAAAAASynthJsonBearer0002%2F%3D"}`, "contains Cookie/token value", "AAAAAAAAAAAAAAAAAAAAASynthJsonBearer0002%2F%3D"},
		{"x_bearer_query_escaped", url.QueryEscape("Authorization: Bearer SYNTH_BEARER_ENC_507"), "contains Cookie/token value", "SYNTH_BEARER_ENC_507"},
		{"x_bearer_path_escaped", url.PathEscape("Authorization: Bearer SYNTH_BEARER_PATH_508"), "contains Cookie/token value", "SYNTH_BEARER_PATH_508"},
		{"x_bearer_bare", "Token: `Bearer AAAAAAAAAAAAAAAAAAAAASynthBareBearer0003`", "contains Cookie/token value", "AAAAAAAAAAAAAAAAAAAAASynthBareBearer0003"},
		{"x_bearer_raw_literal", "Literal: `AAAAAAAAAAAAAAAAAAAAASynthRawWebBearer0005%3D%3D`", "contains Cookie/token value", "AAAAAAAAAAAAAAAAAAAAASynthRawWebBearer0005%3D%3D"},
		{"x_signed_hls_token", "HLS: https://video.twimg.com/ext_tw_video/1000000000000000009/pu/pl/synth.m3u8?tag=12&token=synth_hls_sig_01234567", "contains signed URL", "synth_hls_sig_01234567"},
		{"x_signed_hls_json_amp", `HLS: https://video.twimg.com/ext_tw_video/1000000000000000009/pu/pl/synth.m3u8?tag=12\u0026token=synth_hls_json_01234567`, "contains signed URL", "synth_hls_json_01234567"},
		{"x_signed_cloudfront_mp4", "CDN: https://video.twimg.com/amplify_video/1000000000000000009/vid/synth.mp4?Expires=1763700000&Signature=AbCdEfGh12345678&Key-Pair-Id=APKASYNTH0001", "contains signed URL", "AbCdEfGh12345678"},
		{"x_signed_hdnts_mp4", "CDN: https://video-s.twimg.com/ext_tw_video/1000000000000000009/pu/vid/synth.mp4?hdnts=exp=1763700000~acl=/ext_tw_video/*~hmac=0123456789abcdef0123456789abcdef", "contains signed URL", "0123456789abcdef0123456789abcdef"},
		{"x_signed_encoded_url", "Encoded: https%3A%2F%2Fvideo.twimg.com%2Fext_tw_video%2F1000000000000000009%2Fpu%2Fpl%2Fsynth.m3u8%3Ftag%3D12%26token%3Dsynth_enc_sig_01234567", "contains signed URL", "synth_enc_sig_01234567"},
		{"x_signed_pscp_live", "Live: https://prod-fastly-us.video.pscp.tv/Transcoding/v1/hls/synth/playlist.m3u8?token=synth_pscp_sig_01234567", "contains signed URL", "synth_pscp_sig_01234567"},
		{"x_private_ton_x", "DM: https://ton.x.com/i/ton/data/dm/1000000000000000009/synth_private_dm.jpg", "contains signed URL", "synth_private_dm.jpg"},
		{"x_private_ton_twitter", "DM: https://ton.twitter.com/i/ton/data/dm/1000000000000000009/synth_private_dm2.jpg", "contains signed URL", "synth_private_dm2.jpg"},
	}

	for _, tc := range leaks {
		t.Run(tc.name, func(t *testing.T) {
			caseDir := t.TempDir()
			if err := os.WriteFile(filepath.Join(caseDir, "LEAK.md"), []byte("# Leak\n\n"+tc.line+"\n"), 0o600); err != nil {
				t.Fatalf("write LEAK.md (%s): %v", tc.name, err)
			}
			gotFindings, _, err := Run(caseDir, emptyRefDir)
			if err != nil {
				t.Fatalf("Run(%s): %v", tc.name, err)
			}
			joinedGot := strings.Join(gotFindings, "\n")
			if !strings.Contains(joinedGot, tc.want) {
				t.Fatalf("%s: expected finding %q, got: %v", tc.name, tc.want, gotFindings)
			}
			if strings.Contains(joinedGot, tc.rawSecret) {
				t.Fatalf("%s: raw secret %q leaked into finding output: %s", tc.name, tc.rawSecret, joinedGot)
			}
			if !strings.Contains(joinedGot, "<redacted>") {
				t.Fatalf("%s: expected <redacted> in finding output: %s", tc.name, joinedGot)
			}
		})
	}

	t.Run("placeholders and public URLs allowed", func(t *testing.T) {
		dir := t.TempDir()
		safeDoc := strings.Join([]string{
			"# X Safe Placeholders",
			"",
			"- Cookie placeholders: `auth_token=<合成占位>`, `ct0=<合成占位>`, `kdt=<合成占位>`, `twid=<合成占位>`, `guest_id=<合成占位>`.",
			"- English placeholders: `auth_token=<synthetic>`, `ct0=<synthetic>`, `kdt=<synthetic>`, `x-csrf-token: <ct0>`.",
			"- Bare key mentions: `auth_token=` / `ct0=` / `kdt=` / `Set-Cookie: ct0=...` / `auth_token=[REDACTED]` / `x-csrf-token: [REDACTED]`.",
			"- Bearer placeholders: `Bearer <公开网页端固定 Bearer 令牌>`, `Authorization: Bearer <令牌>`, `Authorization: Bearer [REDACTED]`, App-Only Bearer Token, Bearer authentication-mechanism.",
			"- Public image & avatar URLs: `https://pbs.twimg.com/media/Synthetic01?format=jpg&name=orig`, `https://pbs.twimg.com/profile_images/1000000000000000001/synth_400x400.jpg`.",
			"- Public GIF & progressive MP4 URLs: `https://video.twimg.com/tweet_video/SyntheticGif01.mp4`, `https://video.twimg.com/ext_tw_video/1000000000000000009/pu/vid/avc1/1280x720/synth.mp4?tag=12`.",
			"- Public static script URL: `https://abs.twimg.com/responsive-web/client-web/ondemand.s.<hash>a.js`.",
			"- Signed/private URL placeholders: `https://video.twimg.com/ext_tw_video/1000000000000000009/pu/pl/synth.m3u8?tag=12&token=<合成签名>`, `https://cdn.syndication.twimg.com/tweet-result?id=<id>&token=<token>`, `https://ton.x.com/i/ton/data/<合成路径>`.",
		}, "\n")
		if err := os.WriteFile(filepath.Join(dir, "SAFE.md"), []byte(safeDoc), 0o600); err != nil {
			t.Fatal(err)
		}
		findings, _, err := Run(dir, emptyRefDir)
		if err != nil || len(findings) != 0 {
			t.Fatalf("unexpected findings for X placeholders: %v (err=%v)", findings, err)
		}
	})

	t.Run("actual docs/research/x.md has no secret false positives", func(t *testing.T) {
		xDocPath := filepath.Join("..", "..", "docs", "research", "x.md")
		raw, err := os.ReadFile(xDocPath)
		if err != nil {
			t.Fatalf("read %s: %v", xDocPath, err)
		}
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "x.md"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		findings, _, err := Run(dir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run on x.md copy: %v", err)
		}
		for _, f := range findings {
			if strings.Contains(f, "Cookie/token") || strings.Contains(f, "signed URL") {
				t.Fatalf("false positive on docs/research/x.md: %s", f)
			}
		}
	})
}

func TestCheckdocsDynamicSiblingRepoLeakGuard(t *testing.T) {
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)

	t.Run("parent directory sibling discovery flags md and source leaks without false positives", func(t *testing.T) {
		parent := t.TempDir()
		repoDir := filepath.Join(parent, "current")
		alphaDir := filepath.Join(parent, "alpha")
		betaDir := filepath.Join(parent, "beta-tool")
		nonGitDir := filepath.Join(parent, "scratch")
		for _, d := range []string{
			repoDir,
			filepath.Join(alphaDir, ".git"),
			filepath.Join(betaDir, ".git"),
			nonGitDir,
		} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		// Clean repo: ordinary English usage of "alpha" and self-name "current" must NOT trigger.
		safeMD := "# Current\n\nAlpha blending and alpha channel values are computed in current repo.\n"
		if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte(safeMD), 0o600); err != nil {
			t.Fatal(err)
		}
		safeGo := "package demo\n\n// alphaValue computes blending alpha for current.\nconst alphaValue = 0.5\n"
		if err := os.WriteFile(filepath.Join(repoDir, "demo.go"), []byte(safeGo), 0o600); err != nil {
			t.Fatal(err)
		}

		findings, msg, err := Run(repoDir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run clean repo: %v", err)
		}
		if len(findings) != 0 {
			t.Fatalf("unexpected false positives on clean repo: %v", findings)
		}
		if !strings.Contains(msg, "loaded 2 sibling-repo terms") {
			t.Fatalf("expected sibling count in info msg, got %q", msg)
		}

		// Negative cases across Markdown and tracked source files.
		leakMD := strings.Join([]string{
			"# Leak",
			"- Context mention: 参考同级仓库 alpha 的实现",
			"- Compound name mention: see beta-tool for details",
			"- Non-git sibling ignored: scratch project",
		}, "\n")
		if err := os.WriteFile(filepath.Join(repoDir, "LEAK.md"), []byte(leakMD), 0o600); err != nil {
			t.Fatal(err)
		}
		leakGo := "package demo\n\n// Copied from sibling repo alpha (../alpha/main.go)\n"
		if err := os.WriteFile(filepath.Join(repoDir, "leak.go"), []byte(leakGo), 0o600); err != nil {
			t.Fatal(err)
		}

		findings, _, err = Run(repoDir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run leaky repo: %v", err)
		}
		joined := strings.Join(findings, "\n")
		for _, want := range []string{
			`LEAK.md: contains sibling repository mention "alpha"`,
			`LEAK.md: contains sibling repository mention "beta-tool"`,
			`leak.go: contains sibling repository mention "alpha"`,
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected finding %q, got:\n%s", want, joined)
			}
		}
		if strings.Contains(joined, "scratch") || strings.Contains(joined, "current") {
			t.Fatalf("non-git or self directory unexpectedly flagged:\n%s", joined)
		}
	})

	t.Run("worktree resolves git-common-dir parent for sibling discovery and tracked files", func(t *testing.T) {
		workspace := t.TempDir()
		mainRepo := filepath.Join(workspace, "mainrepo")
		siblingRepo := filepath.Join(workspace, "gamma")
		wtParent := t.TempDir()
		wtDir := filepath.Join(wtParent, "mainrepo")

		for _, d := range []string{mainRepo, filepath.Join(siblingRepo, ".git")} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		gitExec := func(dir string, args ...string) {
			t.Helper()
			out, err := runGitQuiet(dir, args...)
			if err != nil {
				t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
			}
		}
		gitExec(mainRepo, "init")
		gitExec(mainRepo, "config", "user.name", "Test")
		gitExec(mainRepo, "config", "user.email", "test@example.com")
		if err := os.WriteFile(filepath.Join(mainRepo, "README.md"), []byte("# Main\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mainRepo, "code.go"), []byte("package p\n// gamma correction factor\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitExec(mainRepo, "add", "README.md", "code.go")
		gitExec(mainRepo, "commit", "-m", "init")
		gitExec(mainRepo, "worktree", "add", "-b", "wt-test", wtDir)

		// Clean worktree: gamma discovered via git-common-dir parent, ordinary "gamma correction" allowed.
		findings, msg, err := Run(wtDir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run clean worktree: %v", err)
		}
		if len(findings) != 0 {
			t.Fatalf("unexpected findings on clean worktree: %v", findings)
		}
		if !strings.Contains(msg, "loaded 1 sibling-repo terms") {
			t.Fatalf("expected 1 sibling discovered via git-common-dir, got %q", msg)
		}

		// Add leak in tracked Go file inside worktree.
		if err := os.WriteFile(filepath.Join(wtDir, "code.go"), []byte("package p\n// see example-owner/gamma for implementation\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		findings, _, err = Run(wtDir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run leaky worktree: %v", err)
		}
		joined := strings.Join(findings, "\n")
		if !strings.Contains(joined, `code.go: contains sibling repository mention "gamma"`) {
			t.Fatalf("expected tracked code.go leak in worktree, got:\n%s", joined)
		}
	})
}

func writeTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", rel, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", rel, err)
	}
}

func seedCleanFreshnessRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeTestFile(t, dir, "go.mod", strings.Join([]string{
		"module github.com/example/demo",
		"",
		"go 1.27.4",
		"",
		"require (",
		"\tgithub.com/Eyevinn/mp4ff v0.64.0",
		"\tgithub.com/egoist/mygo v0.10.0",
		"\tmodernc.org/sqlite v1.63.0",
		")",
		"",
		"tool github.com/egoist/mygo/cmd/mygo",
		"",
	}, "\n"))
	writeTestFile(t, dir, "internal/library/schema.go", "package library\n\nconst CurrentSchemaVersion = 2\n")
	writeTestFile(t, dir, "docs/assets/hero.png", "png-stub")
	writeTestFile(t, dir, "docs/assets/detail.png", "png-stub")
	writeTestFile(t, dir, "docs/guides/quick-start.md", "# 快速上手\n")
	writeTestFile(t, dir, "cmd/trace-server/deploy/README.md", "# 远程部署\n")
	writeTestFile(t, dir, "docs/design/data-and-cache.md", strings.Join([]string{
		"# 数据设计",
		"",
		`<a id="schema-v5"></a>`,
		"订阅结构见 [版本 5](#schema-v5)。",
		"本地库 `library.db`（v2）使用 SQLite Schema v2 存储。",
		"",
	}, "\n"))
	writeTestFile(t, dir, "docs/dev-rules/engineering.md", strings.Join([]string{
		"# 工程规则",
		"",
		"依赖：`modernc.org/sqlite v1.63.0`、`github.com/Eyevinn/mp4ff v0.64.0`。",
		"",
	}, "\n"))
	writeTestFile(t, dir, "README.md", strings.Join([]string{
		"# DEMO",
		"",
		"### 零 WebView 纯 Go 原生套件",
		"",
		"采用纯 Go 与 MyGo，不依赖系统 WebView2 与 Node.js，使用 SQLite WAL。",
		"[![Go](https://img.shields.io/badge/Go-1.27.4%20%2B%20MyGo%20v0.10-111111)](#架构)",
		"**简体中文** · [English](README.en.md)",
		"",
		`<img src="docs/assets/hero.png" alt="hero">`,
		"",
		"## 架构",
		"前置条件：Go `1.27.4`，无需 Node.js、CGO 或 WebView2。Schema v2。",
		"",
		"## 导航",
		`<img src="docs/assets/detail.png" alt="detail">`,
		"- [上手指南](docs/guides/quick-start.md)",
		"- [`cmd/trace-server/deploy/README.md`](cmd/trace-server/deploy/README.md)",
		"",
	}, "\n"))
	writeTestFile(t, dir, "README.en.md", strings.Join([]string{
		"# DEMO",
		"",
		"### Zero-WebView Pure-Go Native Suite",
		"",
		"Built with pure Go and MyGo without system WebView2 or Node.js, using SQLite WAL.",
		"[![Go](https://img.shields.io/badge/Go-1.27.4%20%2B%20MyGo%20v0.10-111111)](#architecture)",
		"[简体中文](README.md) · **English**",
		"",
		`<img src="docs/assets/hero.png" alt="hero">`,
		"",
		"## Architecture",
		"Requires Go `1.27.4`; no Node.js, CGO, or WebView2 required. Schema v2.",
		"",
		"## Documentation",
		`<img src="docs/assets/detail.png" alt="detail">`,
		"- [Quick Start (zh-CN)](docs/guides/quick-start.md)",
		"- [`cmd/trace-server/deploy/README.md` (zh-CN)](cmd/trace-server/deploy/README.md)",
		"",
	}, "\n"))
	return dir
}

func TestCheckdocsFreshnessToolchainLockfileParity(t *testing.T) {
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)

	t.Run("clean repo passes all freshness guards", func(t *testing.T) {
		dir := seedCleanFreshnessRepo(t)
		findings, _, err := Run(dir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run clean repo: %v", err)
		}
		if len(findings) != 0 {
			t.Fatalf("expected 0 findings on clean repo, got:\n%s", strings.Join(findings, "\n"))
		}
	})

	t.Run("drifted Go version in README and dep versions in engineering.md are flagged", func(t *testing.T) {
		dir := seedCleanFreshnessRepo(t)
		writeTestFile(t, dir, "README.md", strings.Join([]string{
			"# DEMO",
			"[![Go](https://img.shields.io/badge/Go-1.26.1%20%2B%20MyGo%20v0.9-111111)](#架构)",
			"**简体中文** · [English](README.en.md)",
			`<img src="docs/assets/hero.png" alt="hero">`,
			"## 架构",
			"Go `1.26.1`",
			"## 导航",
			`<img src="docs/assets/detail.png" alt="detail">`,
		}, "\n"))
		writeTestFile(t, dir, "README.en.md", strings.Join([]string{
			"# DEMO",
			"[简体中文](README.md) · **English**",
			`<img src="docs/assets/hero.png" alt="hero">`,
			"## Architecture",
			"No version listed here.",
			"## Documentation",
			`<img src="docs/assets/detail.png" alt="detail">`,
		}, "\n"))
		writeTestFile(t, dir, "docs/dev-rules/engineering.md", "依赖：`modernc.org/sqlite v1.62.0`、`mp4ff v0.63.0`。\n")

		findings, _, err := Run(dir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		joined := strings.Join(findings, "\n")
		for _, want := range []string{
			`README.md: Go version "1.26" does not match go.mod locked Go 1.27`,
			`README.md: MyGo version v0.9 does not match go.mod v0.10`,
			`README.en.md: missing Go version matching go.mod (expected Go 1.27)`,
			`docs/dev-rules/engineering.md: modernc.org/sqlite version v1.62 does not match go.mod v1.63`,
			`docs/dev-rules/engineering.md: github.com/Eyevinn/mp4ff version v0.63 does not match go.mod v0.64`,
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected finding %q, got:\n%s", want, joined)
			}
		}
	})
}

func TestCheckdocsFreshnessDBSchemaVersionGuard(t *testing.T) {
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)

	t.Run("drifted Schema vN and library.db vN are flagged while #schema-v5 anchors pass", func(t *testing.T) {
		dir := seedCleanFreshnessRepo(t)
		writeTestFile(t, dir, "docs/design/data-and-cache.md", strings.Join([]string{
			"# 数据设计",
			`<a id="schema-v5"></a>`,
			"订阅结构见 [版本 5](#schema-v5)。",
			"旧文档误写为 SQLite Schema v3 以及 `library.db`（v1）。",
		}, "\n"))
		writeTestFile(t, dir, "README.en.md", strings.Join([]string{
			"# DEMO",
			"Go `1.27.4`",
			"[简体中文](README.md) · **English**",
			`<img src="docs/assets/hero.png" alt="hero">`,
			"## Architecture",
			"Uses SQLite Schema v4.",
			"## Documentation",
			`<img src="docs/assets/detail.png" alt="detail">`,
		}, "\n"))

		findings, _, err := Run(dir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		joined := strings.Join(findings, "\n")
		for _, want := range []string{
			`docs/design/data-and-cache.md: cites Schema v3, expected Schema v2`,
			`docs/design/data-and-cache.md: cites library.db v1, expected v2`,
			`README.en.md: cites Schema v4, expected Schema v2`,
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected finding %q, got:\n%s", want, joined)
			}
		}
		if strings.Contains(joined, "v5") {
			t.Fatalf("unexpected false positive on #schema-v5 anchor:\n%s", joined)
		}
	})
}

func TestCheckdocsFreshnessActiveStackAndAntiGhostDepGuard(t *testing.T) {
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)

	t.Run("missing go.mod module and retired deps claimed as active are flagged", func(t *testing.T) {
		dir := seedCleanFreshnessRepo(t)
		// Drop modernc.org/sqlite from go.mod while README still claims SQLite.
		writeTestFile(t, dir, "go.mod", strings.Join([]string{
			"module github.com/example/demo",
			"go 1.27.4",
			"require github.com/egoist/mygo v0.10.0",
			"",
		}, "\n"))
		writeTestFile(t, dir, "README.md", strings.Join([]string{
			"# DEMO",
			"Go `1.27.4`",
			"**简体中文** · [English](README.en.md)",
			`<img src="docs/assets/hero.png" alt="hero">`,
			"## 架构",
			"采用 SQLite、github.com/ghost/missingpkg 与 WebView2 渲染。",
			"不依赖 Node.js，采用 React 构建界面。",
			"## 导航",
			`<img src="docs/assets/detail.png" alt="detail">`,
		}, "\n"))
		writeTestFile(t, dir, "README.en.md", strings.Join([]string{
			"# DEMO",
			"Go `1.27.4`",
			"[简体中文](README.md) · **English**",
			`<img src="docs/assets/hero.png" alt="hero">`,
			"## Architecture",
			"Zero telemetry, uses Electron and Wails.",
			"No WebView2 or Node.js required; does not require TypeScript.",
			"## Documentation",
			`<img src="docs/assets/detail.png" alt="detail">`,
		}, "\n"))

		findings, _, err := Run(dir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		joined := strings.Join(findings, "\n")
		for _, want := range []string{
			`README.md: active stack mentions SQLite (modernc.org/sqlite), which is absent from go.mod`,
			`README.md: mentions Go module "github.com/ghost/missingpkg" in active stack, which is not in go.mod`,
			`README.md: claims retired/non-active dependency "WebView2/WebView" as active`,
			`README.md: claims retired/non-active dependency "React" as active`,
			`README.en.md: claims retired/non-active dependency "Electron" as active`,
			`README.en.md: claims retired/non-active dependency "Wails" as active`,
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected finding %q, got:\n%s", want, joined)
			}
		}
		// Negated Node.js / WebView2 / TypeScript in README.en.md must NOT be flagged.
		for _, forbid := range []string{
			`README.en.md: claims retired/non-active dependency "WebView2/WebView"`,
			`README.en.md: claims retired/non-active dependency "Node.js"`,
			`README.en.md: claims retired/non-active dependency "TypeScript"`,
			`README.md: claims retired/non-active dependency "Node.js"`,
		} {
			if strings.Contains(joined, forbid) {
				t.Fatalf("unexpected false positive %q in:\n%s", forbid, joined)
			}
		}
	})

	t.Run("non-regex Go module scanner handles known hosts and ignores spoofed host prefixes", func(t *testing.T) {
		line := "采用 github.com/ghost/pkg、golang.org/x/ghost、google.golang.org/ghost/sub 和 `modernc.org/ghost`；忽略 evil-github.com/foo/bar 与 github.com/onlyowner。"
		got := findGoModuleCitations(line)
		want := []string{
			"github.com/ghost/pkg",
			"golang.org/x/ghost",
			"google.golang.org/ghost/sub",
			"modernc.org/ghost",
		}
		if len(got) != len(want) {
			t.Fatalf("findGoModuleCitations got %+v, want %v", got, want)
		}
		for i, w := range want {
			if got[i].path != w {
				t.Fatalf("citation[%d] = %q, want %q", i, got[i].path, w)
			}
			if !strings.HasPrefix(line[got[i].start:], w) {
				t.Fatalf("citation[%d] start %d does not point to %q in %q", i, got[i].start, w, line)
			}
		}
	})
}

func TestCheckdocsFreshnessBilingualReadmeParityGuard(t *testing.T) {
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)

	t.Run("detects H2 mismatch, missing switchers, asset drift, and unlabeled Chinese doc links", func(t *testing.T) {
		dir := seedCleanFreshnessRepo(t)
		writeTestFile(t, dir, "docs/assets/extra.png", "png-stub")
		writeTestFile(t, dir, "README.md", strings.Join([]string{
			"# DEMO",
			"Go `1.27.4`",
			`<img src="docs/assets/hero.png" alt="hero">`,
			"## 一",
			`<img src="docs/assets/detail.png" alt="detail">`,
			"## 二",
			"内容",
		}, "\n"))
		writeTestFile(t, dir, "README.en.md", strings.Join([]string{
			"# DEMO",
			"Go `1.27.4`",
			`<img src="docs/assets/hero.png" alt="hero">`,
			`<img src="docs/assets/extra.png" alt="extra">`,
			`<img src="docs/assets/missing-on-disk.png" alt="missing">`,
			"## Only One Section",
			"- [Quick Start](docs/guides/quick-start.md)",
			"- [`cmd/trace-server/deploy/README.md`](cmd/trace-server/deploy/README.md)",
		}, "\n"))

		findings, _, err := Run(dir, emptyRefDir)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		joined := strings.Join(findings, "\n")
		for _, want := range []string{
			`README.en.md: H2 heading count mismatch with README.md (README.md=2, README.en.md=1)`,
			`README.md: missing language switcher link to README.en.md`,
			`README.en.md: missing language switcher link to README.md`,
			`README.en.md: missing docs/assets image "docs/assets/detail.png" present in README.md`,
			`README.en.md: extra docs/assets image "docs/assets/extra.png" absent from README.md`,
			`README.en.md: docs/assets image "docs/assets/missing-on-disk.png" does not exist on disk`,
			`README.en.md: link "Quick Start" to Chinese-only doc "docs/guides/quick-start.md" must carry "(zh-CN)"`,
			`README.en.md: link "` + "`cmd/trace-server/deploy/README.md`" + `" to Chinese-only doc "cmd/trace-server/deploy/README.md" must carry "(zh-CN)"`,
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("expected finding %q, got:\n%s", want, joined)
			}
		}
	})
}

func TestCheckdocsGitIndexDualSnapshot(t *testing.T) {
	emptyRefDir := filepath.Join(t.TempDir(), "nonexistent")
	t.Setenv("TRACE_REFERENCE_DIR", emptyRefDir)

	workspace := t.TempDir()
	repoDir := filepath.Join(workspace, "current")
	siblingDir := filepath.Join(workspace, "omega")
	for _, d := range []string{repoDir, filepath.Join(siblingDir, ".git")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	gitExec := func(args ...string) {
		t.Helper()
		out, err := runGitQuiet(repoDir, args...)
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	gitExec("init")
	gitExec("config", "user.name", "Test")
	gitExec("config", "user.email", "test@example.com")

	// Stage leaky Markdown, Go source, and .env.local into the Git index.
	writeTestFile(t, repoDir, "README.md", "# Demo\nLocal path C:\\Users\\alice\\secret.txt\nCookie SESSDATA=abc123456789\nSibling repo omega reference\n")
	writeTestFile(t, repoDir, "main.go", "package main\n// see example-owner/omega for details\n")
	writeTestFile(t, repoDir, ".env.local", "SECRET=1\n")
	gitExec("add", "-f", "README.md", "main.go", ".env.local")

	// Clean all working tree files WITHOUT re-staging so leaks exist ONLY in the Git index.
	writeTestFile(t, repoDir, "README.md", "# Demo\nClean working tree.\n")
	writeTestFile(t, repoDir, "main.go", "package main\n// clean working tree\n")
	if err := os.Remove(filepath.Join(repoDir, ".env.local")); err != nil {
		t.Fatal(err)
	}

	findings, _, err := Run(repoDir, emptyRefDir)
	if err != nil {
		t.Fatalf("Run dual-snapshot repo: %v", err)
	}
	joined := strings.Join(findings, "\n")
	for _, want := range []string{
		`README.md (staged): contains local Windows absolute path`,
		`README.md (staged): contains Cookie/token value "SESSDATA=<redacted>"`,
		`README.md (staged): contains sibling repository mention "omega"`,
		`main.go (staged): contains sibling repository mention "omega"`,
		`.env.local (staged): forbidden local/secret file staged in git index`,
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected staged finding %q, got:\n%s", want, joined)
		}
	}

	// Re-stage clean files (including .env.example template) and unstage .env.local -> 0 findings.
	writeTestFile(t, repoDir, ".env.example", "TRACE_DATA_DIR=\n")
	gitExec("rm", "--cached", ".env.local")
	gitExec("add", "README.md", "main.go", ".env.example")
	findings, _, err = Run(repoDir, emptyRefDir)
	if err != nil {
		t.Fatalf("Run clean staged repo: %v", err)
	}
	if len(findings) != 0 {
		t.Fatalf("expected 0 findings after cleaning index, got:\n%s", strings.Join(findings, "\n"))
	}
}
