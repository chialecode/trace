package main

import (
	"strings"
	"testing"
)

func TestDependencyDirectionRulesSynthetic(t *testing.T) {
	cases := []struct {
		name      string
		record    string
		wantError string
	}{
		// Rule 1: MyGo UI boundary (INV-05)
		{
			name:   "mygo allowed in internal/ui",
			record: "github.com/chialecode/trace/internal/ui|github.com/egoist/mygo,github.com/chialecode/trace/internal/service",
		},
		{
			name:      "mygo rejected in internal/service",
			record:    "github.com/chialecode/trace/internal/service|github.com/egoist/mygo",
			wantError: "INV-05 violation",
		},
		{
			name:      "mygo rejected in internal/companion",
			record:    "github.com/chialecode/trace/internal/companion|github.com/egoist/mygo/ui",
			wantError: "INV-05 violation",
		},

		// Rule 2: internal/site stdlib-only
		{
			name:   "internal/site stdlib only accepted",
			record: "github.com/chialecode/trace/internal/site|context,crypto/sha256,encoding/hex,errors,fmt,net/http,net/url,regexp,strconv,strings,sync,unicode|context,crypto/internal/entropy/v1.0.0,vendor/golang.org/x/net/idna",
		},
		{
			name:      "internal/site importing internal package rejected",
			record:    "github.com/chialecode/trace/internal/site|context,github.com/chialecode/trace/internal/credential",
			wantError: "site stdlib-only violation",
		},
		{
			name:      "internal/site importing external module rejected",
			record:    "github.com/chialecode/trace/internal/site|context,golang.org/x/net/html",
			wantError: "site stdlib-only violation",
		},
		{
			name:   "internal/companionapi stdlib only accepted",
			record: "github.com/chialecode/trace/internal/companionapi|crypto/sha256,encoding/base64,encoding/hex,encoding/json,errors,fmt,net,net/url,strings,time",
		},
		{
			name:      "internal/companionapi importing internal package rejected",
			record:    "github.com/chialecode/trace/internal/companionapi|encoding/json,github.com/chialecode/trace/internal/service",
			wantError: "companionapi stdlib-only violation",
		},
		{
			name:      "internal/companionapi importing external module rejected",
			record:    "github.com/chialecode/trace/internal/companionapi|encoding/json,github.com/egoist/mygo",
			wantError: "INV-05 violation",
		},

		// Rule 3: internal/site/bilibili forbidden upper layers & cross-site douyin
		{
			name:   "internal/site/bilibili allowed deps accepted",
			record: "github.com/chialecode/trace/internal/site/bilibili|context,net/http,github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/credential",
		},
		{
			name:      "internal/site/bilibili depending on storage rejected",
			record:    "github.com/chialecode/trace/internal/site/bilibili|github.com/chialecode/trace/internal/storage",
			wantError: "layer violation",
		},
		{
			name:      "internal/site/bilibili depending on douyin rejected",
			record:    "github.com/chialecode/trace/internal/site/bilibili|github.com/chialecode/trace/internal/site/douyin",
			wantError: "cross-site violation",
		},

		// Rule 4: internal/site/douyin forbidden upper layers & cross-site bilibili
		{
			name:   "internal/site/douyin allowed deps accepted",
			record: "github.com/chialecode/trace/internal/site/douyin|context,net/http,github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/credential,github.com/chialecode/trace/internal/site/douyin/sign",
		},
		{
			name:      "internal/site/douyin depending on download rejected",
			record:    "github.com/chialecode/trace/internal/site/douyin|github.com/chialecode/trace/internal/download",
			wantError: "layer violation",
		},
		{
			name:      "internal/site/douyin depending on bilibili rejected",
			record:    "github.com/chialecode/trace/internal/site/douyin|github.com/chialecode/trace/internal/site/bilibili",
			wantError: "cross-site violation",
		},

		// Rule 5: internal/site/douyin/sign pure computation (no credential, no net/http, no bilibili/upper)
		{
			name:   "internal/site/douyin/sign pure stdlib accepted",
			record: "github.com/chialecode/trace/internal/site/douyin/sign|bytes,crypto/rc4,encoding/binary,fmt,math/rand,strings,time",
		},
		{
			name:      "internal/site/douyin/sign depending on credential rejected",
			record:    "github.com/chialecode/trace/internal/site/douyin/sign|bytes,github.com/chialecode/trace/internal/credential",
			wantError: "sign purity violation",
		},
		{
			name:      "internal/site/douyin/sign depending on net/http rejected",
			record:    "github.com/chialecode/trace/internal/site/douyin/sign|bytes,net/http",
			wantError: "sign purity violation",
		},
		{
			name:   "internal/site/douyin/guard pure stdlib accepted",
			record: "github.com/chialecode/trace/internal/site/douyin/guard|crypto/ecdh,crypto/ecdsa,crypto/elliptic,crypto/rand,crypto/sha256,crypto/x509,encoding/base64,encoding/json,strings,time",
		},
		{
			name:      "internal/site/douyin/guard depending on credential rejected",
			record:    "github.com/chialecode/trace/internal/site/douyin/guard|crypto/ecdsa,github.com/chialecode/trace/internal/credential",
			wantError: "sign purity violation",
		},
		{
			name:      "internal/site/douyin/guard depending on net/http rejected",
			record:    "github.com/chialecode/trace/internal/site/douyin/guard|crypto/ecdsa,net/http",
			wantError: "sign purity violation",
		},

		// Rule 6: download/live/subscription/library/storage/settings/uistate cannot depend on douyin;
		// existing bilibili importers allowed, new bilibili importers rejected.
		{
			name:   "internal/download using internal/site and legacy bilibili accepted",
			record: "github.com/chialecode/trace/internal/download|github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/site/bilibili|github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/site/bilibili",
		},
		{
			name:      "internal/download depending on douyin rejected",
			record:    "github.com/chialecode/trace/internal/download|github.com/chialecode/trace/internal/site/douyin",
			wantError: "decoupling violation",
		},
		{
			name:      "internal/live depending on douyin rejected",
			record:    "github.com/chialecode/trace/internal/live|github.com/chialecode/trace/internal/site/douyin",
			wantError: "decoupling violation",
		},
		{
			name:      "internal/subscription depending on douyin rejected",
			record:    "github.com/chialecode/trace/internal/subscription|github.com/chialecode/trace/internal/site/douyin",
			wantError: "decoupling violation",
		},
		{
			name:      "internal/library depending on douyin rejected",
			record:    "github.com/chialecode/trace/internal/library|github.com/chialecode/trace/internal/site/douyin",
			wantError: "decoupling violation",
		},
		{
			name:   "internal/storage using internal/site accepted",
			record: "github.com/chialecode/trace/internal/storage|database/sql,github.com/chialecode/trace/internal/site",
		},
		{
			name:      "internal/storage adding bilibili dependency rejected",
			record:    "github.com/chialecode/trace/internal/storage|database/sql,github.com/chialecode/trace/internal/site/bilibili",
			wantError: "bilibili",
		},
		{
			name:      "internal/settings adding bilibili dependency rejected",
			record:    "github.com/chialecode/trace/internal/settings|github.com/chialecode/trace/internal/site/bilibili",
			wantError: "bilibili",
		},
		{
			name:      "internal/uistate adding douyin dependency rejected",
			record:    "github.com/chialecode/trace/internal/uistate|github.com/chialecode/trace/internal/site/douyin",
			wantError: "decoupling violation",
		},
		{
			name:      "new subpackage importing bilibili rejected",
			record:    "github.com/chialecode/trace/internal/player|github.com/chialecode/trace/internal/site/bilibili|github.com/chialecode/trace/internal/site/bilibili",
			wantError: "locked bilibili-importer violation",
		},

		// Rule 7: internal/ui cannot directly import internal/site/douyin or sign,
		// while transitive dependency via internal/service is allowed.
		{
			name:   "internal/ui using internal/service (which transitively uses douyin) accepted",
			record: "github.com/chialecode/trace/internal/ui|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/bilibili|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/bilibili,github.com/chialecode/trace/internal/site/douyin,github.com/chialecode/trace/internal/site/douyin/sign",
		},
		{
			name:      "internal/ui directly importing internal/site/douyin rejected",
			record:    "github.com/chialecode/trace/internal/ui|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/douyin|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/douyin",
			wantError: "ui decoupling violation",
		},
		{
			name:      "internal/ui directly importing internal/site/douyin/sign rejected",
			record:    "github.com/chialecode/trace/internal/ui|github.com/chialecode/trace/internal/site/douyin/sign|github.com/chialecode/trace/internal/site/douyin/sign",
			wantError: "ui decoupling violation",
		},

		// Rule 9: trace-server links no window, player or shell code.
		{
			name:   "trace-server with service and remoteserver accepted",
			record: "github.com/chialecode/trace/cmd/trace-server|github.com/chialecode/trace/internal/remoteserver|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/uistate",
		},
		{
			name:      "trace-server depending on MyGo rejected",
			record:    "github.com/chialecode/trace/cmd/trace-server|github.com/chialecode/trace/internal/remoteserver|github.com/egoist/mygo/ui",
			wantError: "INV-05 violation",
		},
		{
			name:      "trace-server depending on the player rejected",
			record:    "github.com/chialecode/trace/cmd/trace-server|github.com/chialecode/trace/internal/remoteserver|github.com/chialecode/trace/internal/player",
			wantError: "server size violation",
		},
		{
			name:      "trace-server depending on companion rejected",
			record:    "github.com/chialecode/trace/cmd/trace-server|github.com/chialecode/trace/internal/remoteserver|github.com/chialecode/trace/internal/companion",
			wantError: "server size violation",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDependencyOutput(tc.record)
			if tc.wantError == "" {
				if err != nil {
					t.Fatalf("expected record to pass, got error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantError)
			}
			if !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantError)
			}
		})
	}
}

func TestCheckDependencyDirectionTargetsAndLinuxOnlyViolation(t *testing.T) {
	if got := strings.Join(dependencyCheckTargets("windows"), ","); got != "windows,linux" {
		t.Fatalf("dependencyCheckTargets(windows) = %q, want windows,linux", got)
	}
	if got := strings.Join(dependencyCheckTargets("linux"), ","); got != "linux" {
		t.Fatalf("dependencyCheckTargets(linux) = %q, want linux", got)
	}

	var checked []string
	err := checkDependencyDirectionWith(dependencyCheckTargets("windows"), func(goos string) (string, error) {
		checked = append(checked, goos)
		if goos == "windows" {
			return "github.com/chialecode/trace/internal/site|context,strings|context,strings\n", nil
		}
		// Forbidden import present only under GOOS=linux (e.g. *_linux.go / *_other.go).
		return "github.com/chialecode/trace/internal/site|context,github.com/chialecode/trace/internal/credential|context,github.com/chialecode/trace/internal/credential\n", nil
	})
	if strings.Join(checked, ",") != "windows,linux" {
		t.Fatalf("checked GOOS list = %v, want [windows linux]", checked)
	}
	if err == nil || !strings.Contains(err.Error(), "GOOS=linux") || !strings.Contains(err.Error(), "site stdlib-only violation") {
		t.Fatalf("expected GOOS=linux violation, got %v", err)
	}
}

func TestWeiboDependencyDirectionRules(t *testing.T) {
	cases := []struct {
		name      string
		record    string
		wantError string
	}{
		// internal/site/weibo allowed vs upper-layer & cross-site violations
		{
			name:   "weibo allowed stdlib site and credential deps",
			record: "github.com/chialecode/trace/internal/site/weibo|context,net/http,github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/credential",
		},
		{
			name:      "weibo depending on storage rejected",
			record:    "github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/storage",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on library rejected",
			record:    "github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/library",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on download rejected",
			record:    "github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/download",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on subscription rejected",
			record:    "github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/subscription",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on live rejected",
			record:    "github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/live",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on service rejected",
			record:    "github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/service",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on ui rejected",
			record:    "github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/ui",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on bilibili rejected",
			record:    "github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/site/bilibili",
			wantError: "cross-site violation",
		},
		{
			name:      "weibo depending on douyin rejected",
			record:    "github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/site/douyin",
			wantError: "cross-site violation",
		},

		// existing site packages must not depend on internal/site/weibo
		{
			name:   "bilibili without weibo accepted",
			record: "github.com/chialecode/trace/internal/site/bilibili|context,github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/credential",
		},
		{
			name:      "bilibili depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/site/bilibili|github.com/chialecode/trace/internal/site/weibo",
			wantError: "cross-site violation",
		},
		{
			name:   "douyin without weibo accepted",
			record: "github.com/chialecode/trace/internal/site/douyin|context,github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/credential",
		},
		{
			name:      "douyin depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/site/douyin|github.com/chialecode/trace/internal/site/weibo",
			wantError: "cross-site violation",
		},

		// core packages may use internal/site but must not depend on internal/site/weibo
		{
			name:   "download using internal/site accepted",
			record: "github.com/chialecode/trace/internal/download|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "download depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/download|github.com/chialecode/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "live using internal/site accepted",
			record: "github.com/chialecode/trace/internal/live|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "live depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/live|github.com/chialecode/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "subscription using internal/site accepted",
			record: "github.com/chialecode/trace/internal/subscription|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "subscription depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/subscription|github.com/chialecode/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "library using internal/site accepted",
			record: "github.com/chialecode/trace/internal/library|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "library depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/library|github.com/chialecode/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "storage using internal/site accepted",
			record: "github.com/chialecode/trace/internal/storage|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "storage depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/storage|github.com/chialecode/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "settings using internal/site accepted",
			record: "github.com/chialecode/trace/internal/settings|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "settings depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/settings|github.com/chialecode/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "uistate using internal/site accepted",
			record: "github.com/chialecode/trace/internal/uistate|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "uistate depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/uistate|github.com/chialecode/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},

		// internal/ui must not directly import internal/site/weibo (transitive via service is allowed)
		{
			name:   "ui transitively depending on weibo via service accepted",
			record: "github.com/chialecode/trace/internal/ui|github.com/chialecode/trace/internal/service|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/weibo",
		},
		{
			name:      "ui directly importing weibo rejected",
			record:    "github.com/chialecode/trace/internal/ui|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/weibo",
			wantError: "ui decoupling violation",
		},

		// cmd/trace-server remains free of MyGo/UI even with weibo wired via service
		{
			name:   "trace-server with service and weibo accepted",
			record: "github.com/chialecode/trace/cmd/trace-server|github.com/chialecode/trace/internal/remoteserver|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/weibo",
		},
		{
			name:      "trace-server depending on ui rejected",
			record:    "github.com/chialecode/trace/cmd/trace-server|github.com/chialecode/trace/internal/remoteserver|github.com/chialecode/trace/internal/ui",
			wantError: "server size violation",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDependencyOutput(tc.record)
			if tc.wantError == "" {
				if err != nil {
					t.Fatalf("expected record to pass, got error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantError)
			}
			if !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantError)
			}
		})
	}
}

func TestXDependencyDirectionRules(t *testing.T) {
	cases := []struct {
		name      string
		record    string
		wantError string
	}{
		// internal/site/x allowed vs upper-layer & cross-site violations
		{
			name:   "x allowed stdlib site and credential deps",
			record: "github.com/chialecode/trace/internal/site/x|context,net/http,github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/credential",
		},
		{
			name:      "x depending on storage rejected",
			record:    "github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/storage",
			wantError: "layer violation",
		},
		{
			name:      "x depending on library rejected",
			record:    "github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/library",
			wantError: "layer violation",
		},
		{
			name:      "x depending on download rejected",
			record:    "github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/download",
			wantError: "layer violation",
		},
		{
			name:      "x depending on subscription rejected",
			record:    "github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/subscription",
			wantError: "layer violation",
		},
		{
			name:      "x depending on live rejected",
			record:    "github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/live",
			wantError: "layer violation",
		},
		{
			name:      "x depending on service rejected",
			record:    "github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/service",
			wantError: "layer violation",
		},
		{
			name:      "x depending on ui rejected",
			record:    "github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/ui",
			wantError: "layer violation",
		},
		{
			name:      "x depending on bilibili rejected",
			record:    "github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/site/bilibili",
			wantError: "cross-site violation",
		},
		{
			name:      "x depending on douyin rejected",
			record:    "github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/site/douyin",
			wantError: "cross-site violation",
		},
		{
			name:      "x depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/site/weibo",
			wantError: "cross-site violation",
		},
		{
			name:      "x subpackage depending on weibo rejected",
			record:    "github.com/chialecode/trace/internal/site/x/txid|github.com/chialecode/trace/internal/site/weibo",
			wantError: "cross-site violation",
		},

		// existing site packages must not depend on internal/site/x
		{
			name:   "bilibili without x accepted",
			record: "github.com/chialecode/trace/internal/site/bilibili|context,github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/credential",
		},
		{
			name:      "bilibili depending on x rejected",
			record:    "github.com/chialecode/trace/internal/site/bilibili|github.com/chialecode/trace/internal/site/x",
			wantError: "cross-site violation",
		},
		{
			name:   "douyin without x accepted",
			record: "github.com/chialecode/trace/internal/site/douyin|context,github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/credential",
		},
		{
			name:      "douyin depending on x rejected",
			record:    "github.com/chialecode/trace/internal/site/douyin|github.com/chialecode/trace/internal/site/x",
			wantError: "cross-site violation",
		},
		{
			name:   "weibo without x accepted",
			record: "github.com/chialecode/trace/internal/site/weibo|context,github.com/chialecode/trace/internal/site,github.com/chialecode/trace/internal/credential",
		},
		{
			name:      "weibo depending on x rejected",
			record:    "github.com/chialecode/trace/internal/site/weibo|github.com/chialecode/trace/internal/site/x",
			wantError: "cross-site violation",
		},

		// core packages may use internal/site but must not depend on internal/site/x
		{
			name:   "download using internal/site accepted",
			record: "github.com/chialecode/trace/internal/download|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "download depending on x rejected",
			record:    "github.com/chialecode/trace/internal/download|github.com/chialecode/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "live using internal/site accepted",
			record: "github.com/chialecode/trace/internal/live|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "live depending on x rejected",
			record:    "github.com/chialecode/trace/internal/live|github.com/chialecode/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "subscription using internal/site accepted",
			record: "github.com/chialecode/trace/internal/subscription|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "subscription depending on x rejected",
			record:    "github.com/chialecode/trace/internal/subscription|github.com/chialecode/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "library using internal/site accepted",
			record: "github.com/chialecode/trace/internal/library|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "library depending on x rejected",
			record:    "github.com/chialecode/trace/internal/library|github.com/chialecode/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "storage using internal/site accepted",
			record: "github.com/chialecode/trace/internal/storage|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "storage depending on x rejected",
			record:    "github.com/chialecode/trace/internal/storage|github.com/chialecode/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "settings using internal/site accepted",
			record: "github.com/chialecode/trace/internal/settings|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "settings depending on x rejected",
			record:    "github.com/chialecode/trace/internal/settings|github.com/chialecode/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "uistate using internal/site accepted",
			record: "github.com/chialecode/trace/internal/uistate|github.com/chialecode/trace/internal/site|github.com/chialecode/trace/internal/site",
		},
		{
			name:      "uistate depending on x rejected",
			record:    "github.com/chialecode/trace/internal/uistate|github.com/chialecode/trace/internal/site/x",
			wantError: "decoupling violation",
		},

		// internal/ui must not directly import internal/site/x (transitive via service is allowed)
		{
			name:   "ui transitively depending on x via service accepted",
			record: "github.com/chialecode/trace/internal/ui|github.com/chialecode/trace/internal/service|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/x",
		},
		{
			name:      "ui directly importing x rejected",
			record:    "github.com/chialecode/trace/internal/ui|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/x|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/x",
			wantError: "ui decoupling violation",
		},
		{
			name:      "ui directly importing x subpackage rejected",
			record:    "github.com/chialecode/trace/internal/ui|github.com/chialecode/trace/internal/site/x/txid|github.com/chialecode/trace/internal/site/x/txid",
			wantError: "ui decoupling violation",
		},

		// cmd/trace-server remains free of MyGo/UI even with x wired via service
		{
			name:   "trace-server with service and x accepted",
			record: "github.com/chialecode/trace/cmd/trace-server|github.com/chialecode/trace/internal/remoteserver|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/x",
		},
		{
			name:      "trace-server depending on ui rejected with x",
			record:    "github.com/chialecode/trace/cmd/trace-server|github.com/chialecode/trace/internal/remoteserver|github.com/chialecode/trace/internal/service,github.com/chialecode/trace/internal/site/x,github.com/chialecode/trace/internal/ui",
			wantError: "server size violation",
		},
		{
			name:      "trace-server depending on mygo rejected with x",
			record:    "github.com/chialecode/trace/cmd/trace-server|github.com/chialecode/trace/internal/remoteserver|github.com/chialecode/trace/internal/site/x,github.com/egoist/mygo/ui",
			wantError: "INV-05 violation",
		},

		// cmd/trace-mobile and internal/companionclient boundary (design §7.1, INV-05)
		{
			name:   "trace-mobile using mygo and companionclient accepted",
			record: "github.com/chialecode/trace/cmd/trace-mobile|github.com/egoist/mygo,github.com/chialecode/trace/internal/companionclient|github.com/egoist/mygo,github.com/chialecode/trace/internal/companionclient",
		},
		{
			name:      "companionclient depending on mygo rejected",
			record:    "github.com/chialecode/trace/internal/companionclient|github.com/egoist/mygo",
			wantError: "INV-05 violation",
		},
		{
			name:      "trace-mobile depending on site rejected",
			record:    "github.com/chialecode/trace/cmd/trace-mobile|github.com/chialecode/trace/internal/site/bilibili",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile subpackage depending on service rejected",
			record:    "github.com/chialecode/trace/cmd/trace-mobile/internal/app|github.com/chialecode/trace/internal/service",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on credential rejected",
			record:    "github.com/chialecode/trace/cmd/trace-mobile|github.com/chialecode/trace/internal/credential",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on download rejected",
			record:    "github.com/chialecode/trace/cmd/trace-mobile|github.com/chialecode/trace/internal/download",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on live rejected",
			record:    "github.com/chialecode/trace/cmd/trace-mobile|github.com/chialecode/trace/internal/live",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on subscription rejected",
			record:    "github.com/chialecode/trace/cmd/trace-mobile|github.com/chialecode/trace/internal/subscription",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on library rejected",
			record:    "github.com/chialecode/trace/cmd/trace-mobile|github.com/chialecode/trace/internal/library",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on companion server rejected",
			record:    "github.com/chialecode/trace/cmd/trace-mobile|github.com/chialecode/trace/internal/companion",
			wantError: "mobile boundary violation",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateDependencyOutput(tc.record)
			if tc.wantError == "" {
				if err != nil {
					t.Fatalf("expected record to pass, got error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantError)
			}
			if !strings.Contains(err.Error(), tc.wantError) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantError)
			}
		})
	}
}

func TestGoTestParallelism(t *testing.T) {
	if got := goTestParallelism(false, 20); got != 10 {
		t.Fatalf("local 20 CPUs = %d, want 10", got)
	}
	if got := goTestParallelism(false, 1); got != 1 {
		t.Fatalf("local 1 CPU = %d, want 1", got)
	}
	if got := goTestParallelism(true, 4); got != 4 {
		t.Fatalf("CI 4 CPUs = %d, want 4", got)
	}
	if got := goTestParallelism(true, 2); got != 2 {
		t.Fatalf("CI 2 CPUs = %d, want 2", got)
	}
}
