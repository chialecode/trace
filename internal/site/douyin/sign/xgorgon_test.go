package sign

import (
	"crypto/md5"
	"encoding/hex"
	"strings"
	"testing"
)

func TestXGorgonFixedVectors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		query   string
		body    string
		cookie  string
		khronos int64
		want    string
	}{
		{
			name:    "empty_query_still_hashed",
			query:   "",
			body:    "",
			cookie:  "",
			khronos: 1764300000,
			want:    "0404d0e4000140561b1d1704a5760372721ccf34c46291da3767",
		},
		{
			name:    "register_post_with_body",
			query:   "aid=1128&app_name=aweme",
			body:    `{"magic_tag":"ss_app_log","header":{"aid":1128}}`,
			cookie:  "",
			khronos: 1764300123,
			want:    "0404d0e40001f39731638b4558bd0372721ccf34c462915ae277",
		},
		{
			name:    "synthetic_story25_detail_get",
			query:   "aweme_id=7300000000000000001&aid=1128&device_id=1",
			body:    "",
			cookie:  "",
			khronos: 1764300000,
			want:    "0404d0e4000128c163c61704a5760372721ccf34c46291da3771",
		},
		{
			name:    "synthetic_query_with_cookie",
			query:   "a=1&b=2",
			body:    "",
			cookie:  "synthetic_ck=val01",
			khronos: 1700000001,
			want:    "0404d0e40001117d92271704a51c38c809c8cf34c452cc98ca95",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := XGorgon(tc.query, tc.body, tc.cookie, tc.khronos)
			if len(got) != 52 {
				t.Fatalf("len(XGorgon) = %d, want 52 (%q)", len(got), got)
			}
			if !strings.HasPrefix(got, "0404d0e40001") {
				t.Fatalf("XGorgon prefix mismatch: %q", got)
			}
			if _, err := hex.DecodeString(got); err != nil {
				t.Fatalf("XGorgon not valid lowercase hex: %q (%v)", got, err)
			}
			if got != strings.ToLower(got) {
				t.Fatalf("XGorgon must be lowercase hex: %q", got)
			}
			if tc.want != "" && got != tc.want {
				t.Fatalf("XGorgon(%q, %q, %q, %d) = %q, want %q", tc.query, tc.body, tc.cookie, tc.khronos, got, tc.want)
			}
		})
	}
}

func TestXGorgonInputSensitivityAndStructure(t *testing.T) {
	t.Parallel()

	base := XGorgon("aweme_id=7300000000000000001&aid=1128", "", "", 1764300000)
	if base != XGorgon("aweme_id=7300000000000000001&aid=1128", "", "", 1764300000) {
		t.Fatal("XGorgon is not deterministic")
	}
	if XGorgon("aweme_id=7300000000000000002&aid=1128", "", "", 1764300000) == base {
		t.Fatal("XGorgon did not change when query changed")
	}
	if XGorgon("aweme_id=7300000000000000001&aid=1128", `{"k":"v"}`, "", 1764300000) == base {
		t.Fatal("XGorgon did not change when body changed")
	}
	if XGorgon("aweme_id=7300000000000000001&aid=1128", "", "synthetic=1", 1764300000) == base {
		t.Fatal("XGorgon did not change when cookie changed")
	}
	if XGorgon("aweme_id=7300000000000000001&aid=1128", "", "", 1764300001) == base {
		t.Fatal("XGorgon did not change when khronos changed")
	}
	// Verify empty query differs from zero-filled first 4 bytes (empty string MD5 is d41d8cd9...).
	emptyQ := XGorgon("", "", "", 1764300000)
	if emptyQ == base {
		t.Fatal("empty query unexpectedly matched non-empty query")
	}
}

func TestXSSStub(t *testing.T) {
	t.Parallel()

	if got := XSSStub(""); got != "" {
		t.Fatalf("XSSStub(empty) = %q, want empty", got)
	}
	body := `{"magic_tag":"ss_app_log","header":{"aid":1128}}`
	sum := md5.Sum([]byte(body))
	want := strings.ToUpper(hex.EncodeToString(sum[:]))
	if got := XSSStub(body); got != want {
		t.Fatalf("XSSStub = %q, want %q", got, want)
	}
}
