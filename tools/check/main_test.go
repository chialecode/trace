package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"trace.invalid/trace/internal/testutil"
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
			record: "trace.invalid/trace/internal/ui|github.com/egoist/mygo,trace.invalid/trace/internal/service",
		},
		{
			name:      "mygo rejected in internal/service",
			record:    "trace.invalid/trace/internal/service|github.com/egoist/mygo",
			wantError: "INV-05 violation",
		},
		{
			name:      "mygo rejected in internal/companion",
			record:    "trace.invalid/trace/internal/companion|github.com/egoist/mygo/ui",
			wantError: "INV-05 violation",
		},

		// Rule 2: internal/site stdlib-only
		{
			name:   "internal/site stdlib only accepted",
			record: "trace.invalid/trace/internal/site|context,crypto/sha256,encoding/hex,errors,fmt,net/http,net/url,regexp,strconv,strings,sync,unicode|context,crypto/internal/entropy/v1.0.0,vendor/golang.org/x/net/idna",
		},
		{
			name:      "internal/site importing internal package rejected",
			record:    "trace.invalid/trace/internal/site|context,trace.invalid/trace/internal/credential",
			wantError: "site stdlib-only violation",
		},
		{
			name:      "internal/site importing external module rejected",
			record:    "trace.invalid/trace/internal/site|context,golang.org/x/net/html",
			wantError: "site stdlib-only violation",
		},
		{
			name:   "internal/companionapi stdlib only accepted",
			record: "trace.invalid/trace/internal/companionapi|crypto/sha256,encoding/base64,encoding/hex,encoding/json,errors,fmt,net,net/url,strings,time",
		},
		{
			name:      "internal/companionapi importing internal package rejected",
			record:    "trace.invalid/trace/internal/companionapi|encoding/json,trace.invalid/trace/internal/service",
			wantError: "companionapi stdlib-only violation",
		},
		{
			name:      "internal/companionapi importing external module rejected",
			record:    "trace.invalid/trace/internal/companionapi|encoding/json,github.com/egoist/mygo",
			wantError: "INV-05 violation",
		},

		// Rule 3: internal/site/bilibili forbidden upper layers & cross-site douyin
		{
			name:   "internal/site/bilibili allowed deps accepted",
			record: "trace.invalid/trace/internal/site/bilibili|context,net/http,trace.invalid/trace/internal/site,trace.invalid/trace/internal/credential",
		},
		{
			name:      "internal/site/bilibili depending on storage rejected",
			record:    "trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/storage",
			wantError: "layer violation",
		},
		{
			name:      "internal/site/bilibili depending on douyin rejected",
			record:    "trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/site/douyin",
			wantError: "cross-site violation",
		},

		// Rule 4: internal/site/douyin forbidden upper layers & cross-site bilibili
		{
			name:   "internal/site/douyin allowed deps accepted",
			record: "trace.invalid/trace/internal/site/douyin|context,net/http,trace.invalid/trace/internal/site,trace.invalid/trace/internal/credential,trace.invalid/trace/internal/site/douyin/sign",
		},
		{
			name:      "internal/site/douyin depending on download rejected",
			record:    "trace.invalid/trace/internal/site/douyin|trace.invalid/trace/internal/download",
			wantError: "layer violation",
		},
		{
			name:      "internal/site/douyin depending on bilibili rejected",
			record:    "trace.invalid/trace/internal/site/douyin|trace.invalid/trace/internal/site/bilibili",
			wantError: "cross-site violation",
		},

		// Rule 5: internal/site/douyin/sign pure computation (no credential, no net/http, no bilibili/upper)
		{
			name:   "internal/site/douyin/sign pure stdlib accepted",
			record: "trace.invalid/trace/internal/site/douyin/sign|bytes,crypto/rc4,encoding/binary,fmt,math/rand,strings,time",
		},
		{
			name:      "internal/site/douyin/sign depending on credential rejected",
			record:    "trace.invalid/trace/internal/site/douyin/sign|bytes,trace.invalid/trace/internal/credential",
			wantError: "sign purity violation",
		},
		{
			name:      "internal/site/douyin/sign depending on net/http rejected",
			record:    "trace.invalid/trace/internal/site/douyin/sign|bytes,net/http",
			wantError: "sign purity violation",
		},
		{
			name:   "internal/site/douyin/guard pure stdlib accepted",
			record: "trace.invalid/trace/internal/site/douyin/guard|crypto/ecdh,crypto/ecdsa,crypto/elliptic,crypto/rand,crypto/sha256,crypto/x509,encoding/base64,encoding/json,strings,time",
		},
		{
			name:      "internal/site/douyin/guard depending on credential rejected",
			record:    "trace.invalid/trace/internal/site/douyin/guard|crypto/ecdsa,trace.invalid/trace/internal/credential",
			wantError: "sign purity violation",
		},
		{
			name:      "internal/site/douyin/guard depending on net/http rejected",
			record:    "trace.invalid/trace/internal/site/douyin/guard|crypto/ecdsa,net/http",
			wantError: "sign purity violation",
		},

		// Rule 6 & 7: download/live/subscription/library/storage/settings/uistate cannot depend on
		// bilibili, douyin, weibo, or x (in production or tests); only legacy service/ui may directly import bilibili.
		{
			name:   "internal/download using internal/site accepted",
			record: "trace.invalid/trace/internal/download|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site|",
		},
		{
			name:   "internal/service legacy bilibili importer accepted",
			record: "trace.invalid/trace/internal/service|trace.invalid/trace/internal/site,trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/site,trace.invalid/trace/internal/site/bilibili",
		},
		{
			name:      "internal/download directly importing bilibili rejected",
			record:    "trace.invalid/trace/internal/download|trace.invalid/trace/internal/site,trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/site,trace.invalid/trace/internal/site/bilibili",
			wantError: "locked bilibili-importer violation",
		},
		{
			name:      "internal/download transitively depending on bilibili rejected",
			record:    "trace.invalid/trace/internal/download|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site,trace.invalid/trace/internal/site/bilibili",
			wantError: "locked bilibili-dependency violation",
		},
		{
			name:      "internal/download test importing bilibili rejected",
			record:    "trace.invalid/trace/internal/download|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site/bilibili|",
			wantError: "locked bilibili-dependency violation (test)",
		},
		{
			name:      "internal/live directly importing bilibili rejected",
			record:    "trace.invalid/trace/internal/live|trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/site/bilibili",
			wantError: "locked bilibili-importer violation",
		},
		{
			name:      "internal/live xtest importing bilibili rejected",
			record:    "trace.invalid/trace/internal/live|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site||trace.invalid/trace/internal/site/bilibili",
			wantError: "locked bilibili-dependency violation (test)",
		},
		{
			name:      "internal/subscription directly importing bilibili rejected",
			record:    "trace.invalid/trace/internal/subscription|trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/site/bilibili",
			wantError: "locked bilibili-importer violation",
		},
		{
			name:      "internal/subscription test importing bilibili rejected",
			record:    "trace.invalid/trace/internal/subscription|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site/bilibili|",
			wantError: "locked bilibili-dependency violation (test)",
		},
		{
			name:      "internal/library directly importing bilibili rejected",
			record:    "trace.invalid/trace/internal/library|trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/site/bilibili",
			wantError: "locked bilibili-importer violation",
		},
		{
			name:      "internal/library transitively depending on bilibili rejected",
			record:    "trace.invalid/trace/internal/library|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site,trace.invalid/trace/internal/site/bilibili",
			wantError: "locked bilibili-dependency violation",
		},
		{
			name:      "internal/library test importing bilibili rejected",
			record:    "trace.invalid/trace/internal/library|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site/bilibili|",
			wantError: "locked bilibili-dependency violation (test)",
		},
		{
			name:      "internal/download test importing douyin rejected",
			record:    "trace.invalid/trace/internal/download|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site/douyin|",
			wantError: "decoupling violation (test)",
		},
		{
			name:      "internal/download depending on douyin rejected",
			record:    "trace.invalid/trace/internal/download|trace.invalid/trace/internal/site/douyin",
			wantError: "decoupling violation",
		},
		{
			name:      "internal/live depending on douyin rejected",
			record:    "trace.invalid/trace/internal/live|trace.invalid/trace/internal/site/douyin",
			wantError: "decoupling violation",
		},
		{
			name:      "internal/subscription depending on douyin rejected",
			record:    "trace.invalid/trace/internal/subscription|trace.invalid/trace/internal/site/douyin",
			wantError: "decoupling violation",
		},
		{
			name:      "internal/library depending on douyin rejected",
			record:    "trace.invalid/trace/internal/library|trace.invalid/trace/internal/site/douyin",
			wantError: "decoupling violation",
		},
		{
			name:   "internal/storage using internal/site accepted",
			record: "trace.invalid/trace/internal/storage|database/sql,trace.invalid/trace/internal/site",
		},
		{
			name:      "internal/storage adding bilibili dependency rejected",
			record:    "trace.invalid/trace/internal/storage|database/sql,trace.invalid/trace/internal/site/bilibili",
			wantError: "bilibili",
		},
		{
			name:      "internal/settings adding bilibili dependency rejected",
			record:    "trace.invalid/trace/internal/settings|trace.invalid/trace/internal/site/bilibili",
			wantError: "bilibili",
		},
		{
			name:      "internal/uistate adding douyin dependency rejected",
			record:    "trace.invalid/trace/internal/uistate|trace.invalid/trace/internal/site/douyin",
			wantError: "decoupling violation",
		},
		{
			name:      "new subpackage importing bilibili rejected",
			record:    "trace.invalid/trace/internal/player|trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/site/bilibili",
			wantError: "locked bilibili-importer violation",
		},

		// Rule 7: internal/ui cannot directly import internal/site/douyin or sign,
		// while transitive dependency via internal/service is allowed.
		{
			name:   "internal/ui using internal/service (which transitively uses douyin) accepted",
			record: "trace.invalid/trace/internal/ui|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/bilibili,trace.invalid/trace/internal/site/douyin,trace.invalid/trace/internal/site/douyin/sign",
		},
		{
			name:      "internal/ui directly importing internal/site/douyin rejected",
			record:    "trace.invalid/trace/internal/ui|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/douyin|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/douyin",
			wantError: "ui decoupling violation",
		},
		{
			name:      "internal/ui directly importing internal/site/douyin/sign rejected",
			record:    "trace.invalid/trace/internal/ui|trace.invalid/trace/internal/site/douyin/sign|trace.invalid/trace/internal/site/douyin/sign",
			wantError: "ui decoupling violation",
		},

		// Rule 9: trace-server links no window, player or shell code.
		{
			name:   "trace-server with service and remoteserver accepted",
			record: "trace.invalid/trace/cmd/trace-server|trace.invalid/trace/internal/remoteserver|trace.invalid/trace/internal/service,trace.invalid/trace/internal/uistate",
		},
		{
			name:      "trace-server depending on MyGo rejected",
			record:    "trace.invalid/trace/cmd/trace-server|trace.invalid/trace/internal/remoteserver|github.com/egoist/mygo/ui",
			wantError: "INV-05 violation",
		},
		{
			name:      "trace-server depending on the player rejected",
			record:    "trace.invalid/trace/cmd/trace-server|trace.invalid/trace/internal/remoteserver|trace.invalid/trace/internal/player",
			wantError: "server size violation",
		},
		{
			name:      "trace-server depending on companion rejected",
			record:    "trace.invalid/trace/cmd/trace-server|trace.invalid/trace/internal/remoteserver|trace.invalid/trace/internal/companion",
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
			return "trace.invalid/trace/internal/site|context,strings|context,strings\n", nil
		}
		// Forbidden import present only under GOOS=linux (e.g. *_linux.go / *_other.go).
		return "trace.invalid/trace/internal/site|context,trace.invalid/trace/internal/credential|context,trace.invalid/trace/internal/credential\n", nil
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
			record: "trace.invalid/trace/internal/site/weibo|context,net/http,trace.invalid/trace/internal/site,trace.invalid/trace/internal/credential",
		},
		{
			name:      "weibo depending on storage rejected",
			record:    "trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/storage",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on library rejected",
			record:    "trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/library",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on download rejected",
			record:    "trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/download",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on subscription rejected",
			record:    "trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/subscription",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on live rejected",
			record:    "trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/live",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on service rejected",
			record:    "trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/service",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on ui rejected",
			record:    "trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/ui",
			wantError: "layer violation",
		},
		{
			name:      "weibo depending on bilibili rejected",
			record:    "trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/site/bilibili",
			wantError: "cross-site violation",
		},
		{
			name:      "weibo depending on douyin rejected",
			record:    "trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/site/douyin",
			wantError: "cross-site violation",
		},

		// existing site packages must not depend on internal/site/weibo
		{
			name:   "bilibili without weibo accepted",
			record: "trace.invalid/trace/internal/site/bilibili|context,trace.invalid/trace/internal/site,trace.invalid/trace/internal/credential",
		},
		{
			name:      "bilibili depending on weibo rejected",
			record:    "trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/site/weibo",
			wantError: "cross-site violation",
		},
		{
			name:   "douyin without weibo accepted",
			record: "trace.invalid/trace/internal/site/douyin|context,trace.invalid/trace/internal/site,trace.invalid/trace/internal/credential",
		},
		{
			name:      "douyin depending on weibo rejected",
			record:    "trace.invalid/trace/internal/site/douyin|trace.invalid/trace/internal/site/weibo",
			wantError: "cross-site violation",
		},

		// core packages may use internal/site but must not depend on internal/site/weibo
		{
			name:   "download using internal/site accepted",
			record: "trace.invalid/trace/internal/download|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "download depending on weibo rejected",
			record:    "trace.invalid/trace/internal/download|trace.invalid/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "live using internal/site accepted",
			record: "trace.invalid/trace/internal/live|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "live depending on weibo rejected",
			record:    "trace.invalid/trace/internal/live|trace.invalid/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "subscription using internal/site accepted",
			record: "trace.invalid/trace/internal/subscription|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "subscription depending on weibo rejected",
			record:    "trace.invalid/trace/internal/subscription|trace.invalid/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "library using internal/site accepted",
			record: "trace.invalid/trace/internal/library|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "library depending on weibo rejected",
			record:    "trace.invalid/trace/internal/library|trace.invalid/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "storage using internal/site accepted",
			record: "trace.invalid/trace/internal/storage|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "storage depending on weibo rejected",
			record:    "trace.invalid/trace/internal/storage|trace.invalid/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "settings using internal/site accepted",
			record: "trace.invalid/trace/internal/settings|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "settings depending on weibo rejected",
			record:    "trace.invalid/trace/internal/settings|trace.invalid/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},
		{
			name:   "uistate using internal/site accepted",
			record: "trace.invalid/trace/internal/uistate|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "uistate depending on weibo rejected",
			record:    "trace.invalid/trace/internal/uistate|trace.invalid/trace/internal/site/weibo",
			wantError: "decoupling violation",
		},

		// internal/ui must not directly import internal/site/weibo (transitive via service is allowed)
		{
			name:   "ui transitively depending on weibo via service accepted",
			record: "trace.invalid/trace/internal/ui|trace.invalid/trace/internal/service|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/weibo",
		},
		{
			name:      "ui directly importing weibo rejected",
			record:    "trace.invalid/trace/internal/ui|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/weibo",
			wantError: "ui decoupling violation",
		},

		// cmd/trace-server remains free of MyGo/UI even with weibo wired via service
		{
			name:   "trace-server with service and weibo accepted",
			record: "trace.invalid/trace/cmd/trace-server|trace.invalid/trace/internal/remoteserver|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/weibo",
		},
		{
			name:      "trace-server depending on ui rejected",
			record:    "trace.invalid/trace/cmd/trace-server|trace.invalid/trace/internal/remoteserver|trace.invalid/trace/internal/ui",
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
			record: "trace.invalid/trace/internal/site/x|context,net/http,trace.invalid/trace/internal/site,trace.invalid/trace/internal/credential",
		},
		{
			name:      "x depending on storage rejected",
			record:    "trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/storage",
			wantError: "layer violation",
		},
		{
			name:      "x depending on library rejected",
			record:    "trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/library",
			wantError: "layer violation",
		},
		{
			name:      "x depending on download rejected",
			record:    "trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/download",
			wantError: "layer violation",
		},
		{
			name:      "x depending on subscription rejected",
			record:    "trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/subscription",
			wantError: "layer violation",
		},
		{
			name:      "x depending on live rejected",
			record:    "trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/live",
			wantError: "layer violation",
		},
		{
			name:      "x depending on service rejected",
			record:    "trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/service",
			wantError: "layer violation",
		},
		{
			name:      "x depending on ui rejected",
			record:    "trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/ui",
			wantError: "layer violation",
		},
		{
			name:      "x depending on bilibili rejected",
			record:    "trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/site/bilibili",
			wantError: "cross-site violation",
		},
		{
			name:      "x depending on douyin rejected",
			record:    "trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/site/douyin",
			wantError: "cross-site violation",
		},
		{
			name:      "x depending on weibo rejected",
			record:    "trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/site/weibo",
			wantError: "cross-site violation",
		},
		{
			name:      "x subpackage depending on weibo rejected",
			record:    "trace.invalid/trace/internal/site/x/txid|trace.invalid/trace/internal/site/weibo",
			wantError: "cross-site violation",
		},

		// existing site packages must not depend on internal/site/x
		{
			name:   "bilibili without x accepted",
			record: "trace.invalid/trace/internal/site/bilibili|context,trace.invalid/trace/internal/site,trace.invalid/trace/internal/credential",
		},
		{
			name:      "bilibili depending on x rejected",
			record:    "trace.invalid/trace/internal/site/bilibili|trace.invalid/trace/internal/site/x",
			wantError: "cross-site violation",
		},
		{
			name:   "douyin without x accepted",
			record: "trace.invalid/trace/internal/site/douyin|context,trace.invalid/trace/internal/site,trace.invalid/trace/internal/credential",
		},
		{
			name:      "douyin depending on x rejected",
			record:    "trace.invalid/trace/internal/site/douyin|trace.invalid/trace/internal/site/x",
			wantError: "cross-site violation",
		},
		{
			name:   "weibo without x accepted",
			record: "trace.invalid/trace/internal/site/weibo|context,trace.invalid/trace/internal/site,trace.invalid/trace/internal/credential",
		},
		{
			name:      "weibo depending on x rejected",
			record:    "trace.invalid/trace/internal/site/weibo|trace.invalid/trace/internal/site/x",
			wantError: "cross-site violation",
		},

		// core packages may use internal/site but must not depend on internal/site/x
		{
			name:   "download using internal/site accepted",
			record: "trace.invalid/trace/internal/download|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "download depending on x rejected",
			record:    "trace.invalid/trace/internal/download|trace.invalid/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "live using internal/site accepted",
			record: "trace.invalid/trace/internal/live|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "live depending on x rejected",
			record:    "trace.invalid/trace/internal/live|trace.invalid/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "subscription using internal/site accepted",
			record: "trace.invalid/trace/internal/subscription|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "subscription depending on x rejected",
			record:    "trace.invalid/trace/internal/subscription|trace.invalid/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "library using internal/site accepted",
			record: "trace.invalid/trace/internal/library|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "library depending on x rejected",
			record:    "trace.invalid/trace/internal/library|trace.invalid/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "storage using internal/site accepted",
			record: "trace.invalid/trace/internal/storage|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "storage depending on x rejected",
			record:    "trace.invalid/trace/internal/storage|trace.invalid/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "settings using internal/site accepted",
			record: "trace.invalid/trace/internal/settings|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "settings depending on x rejected",
			record:    "trace.invalid/trace/internal/settings|trace.invalid/trace/internal/site/x",
			wantError: "decoupling violation",
		},
		{
			name:   "uistate using internal/site accepted",
			record: "trace.invalid/trace/internal/uistate|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site",
		},
		{
			name:      "uistate depending on x rejected",
			record:    "trace.invalid/trace/internal/uistate|trace.invalid/trace/internal/site/x",
			wantError: "decoupling violation",
		},

		// internal/ui must not directly import internal/site/x (transitive via service is allowed)
		{
			name:   "ui transitively depending on x via service accepted",
			record: "trace.invalid/trace/internal/ui|trace.invalid/trace/internal/service|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/x",
		},
		{
			name:      "ui directly importing x rejected",
			record:    "trace.invalid/trace/internal/ui|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/x|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/x",
			wantError: "ui decoupling violation",
		},
		{
			name:      "ui directly importing x subpackage rejected",
			record:    "trace.invalid/trace/internal/ui|trace.invalid/trace/internal/site/x/txid|trace.invalid/trace/internal/site/x/txid",
			wantError: "ui decoupling violation",
		},

		// cmd/trace-server remains free of MyGo/UI even with x wired via service
		{
			name:   "trace-server with service and x accepted",
			record: "trace.invalid/trace/cmd/trace-server|trace.invalid/trace/internal/remoteserver|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/x",
		},
		{
			name:      "trace-server depending on ui rejected with x",
			record:    "trace.invalid/trace/cmd/trace-server|trace.invalid/trace/internal/remoteserver|trace.invalid/trace/internal/service,trace.invalid/trace/internal/site/x,trace.invalid/trace/internal/ui",
			wantError: "server size violation",
		},
		{
			name:      "trace-server depending on mygo rejected with x",
			record:    "trace.invalid/trace/cmd/trace-server|trace.invalid/trace/internal/remoteserver|trace.invalid/trace/internal/site/x,github.com/egoist/mygo/ui",
			wantError: "INV-05 violation",
		},

		// cmd/trace-mobile and internal/companionclient boundary (design §7.1, INV-05)
		{
			name:   "trace-mobile using mygo and companionclient accepted",
			record: "trace.invalid/trace/cmd/trace-mobile|github.com/egoist/mygo,trace.invalid/trace/internal/companionclient|github.com/egoist/mygo,trace.invalid/trace/internal/companionclient",
		},
		{
			name:      "companionclient depending on mygo rejected",
			record:    "trace.invalid/trace/internal/companionclient|github.com/egoist/mygo",
			wantError: "INV-05 violation",
		},
		{
			name:      "trace-mobile depending on site rejected",
			record:    "trace.invalid/trace/cmd/trace-mobile|trace.invalid/trace/internal/site/bilibili",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile subpackage depending on service rejected",
			record:    "trace.invalid/trace/cmd/trace-mobile/internal/app|trace.invalid/trace/internal/service",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on credential rejected",
			record:    "trace.invalid/trace/cmd/trace-mobile|trace.invalid/trace/internal/credential",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on download rejected",
			record:    "trace.invalid/trace/cmd/trace-mobile|trace.invalid/trace/internal/download",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on live rejected",
			record:    "trace.invalid/trace/cmd/trace-mobile|trace.invalid/trace/internal/live",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on subscription rejected",
			record:    "trace.invalid/trace/cmd/trace-mobile|trace.invalid/trace/internal/subscription",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on library rejected",
			record:    "trace.invalid/trace/cmd/trace-mobile|trace.invalid/trace/internal/library",
			wantError: "mobile boundary violation",
		},
		{
			name:      "trace-mobile depending on companion server rejected",
			record:    "trace.invalid/trace/cmd/trace-mobile|trace.invalid/trace/internal/companion",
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
	if got := goTestPerPackageParallel(false, 20); got != 6 {
		t.Fatalf("local per-pkg 20 CPUs = %d, want 6", got)
	}
	if got := goTestPerPackageParallel(false, 1); got != 1 {
		t.Fatalf("local per-pkg 1 CPU = %d, want 1", got)
	}
	if got := goTestPerPackageParallel(true, 4); got != 4 {
		t.Fatalf("CI per-pkg 4 CPUs = %d, want 4", got)
	}
}

func TestIsDocsOnlyFile(t *testing.T) {
	docsFiles := []string{
		"README.md",
		"docs/dev-rules/workflow.md",
		"docs/assets/trace-home.png",
		"docs/assets/architecture.svg",
		"CHANGELOG.md",
		"LESSONS.md",
	}
	for _, f := range docsFiles {
		if !isDocsOnlyFile(f) {
			t.Fatalf("isDocsOnlyFile(%q) = false, want true", f)
		}
	}
	nonDocs := []string{
		".github/PULL_REQUEST_TEMPLATE.md",
		".github/workflows/ci.yml",
		".github/actions-policy.json",
		"LICENSE",
		"THIRD-PARTY-NOTICES.txt",
		"assets/icon.png",
		"docs/assets/nested/file.png",
		"go.mod",
		"internal/service/backend.go",
		".githooks/pre-push",
	}
	for _, f := range nonDocs {
		if isDocsOnlyFile(f) {
			t.Fatalf("isDocsOnlyFile(%q) = true, want false", f)
		}
	}
}

func TestClassifyFastChanges(t *testing.T) {
	if p := classifyFastChanges([]string{"internal/ui/app.go", "cmd/trace-mobile/mygo.json"}, false); !p.fullShort {
		t.Fatal("unknown inputs mixed with Go changes must run the full suite")
	}

	if p := classifyFastChanges([]string{"README.md", "docs/dev-rules/engineering.md"}, false); !p.docsOnly {
		t.Fatalf("expected docsOnly=true, got %+v", p)
	}
	if p := classifyFastChanges(nil, false); !p.fullShort || !p.needServerBuild {
		t.Fatalf("empty diff must fail open to fullShort+needServerBuild, got %+v", p)
	}
	if p := classifyFastChanges([]string{"internal/site/douyin/sign/abogus.go"}, false); p.docsOnly || p.fullShort || p.needServerBuild || p.needNSISFullTest {
		t.Fatalf("leaf package edit should stay scoped, got %+v", p)
	}
	if p := classifyFastChanges([]string{"assets/installer/shortcuts.nsh"}, false); !p.needNSISFullTest || strings.Join(p.extraPackages, ",") != "./tools/internal/build" {
		t.Fatalf("installer script edit must trigger full NSIS test on tools/internal/build, got %+v", p)
	}
	if p := classifyFastChanges([]string{".github/PULL_REQUEST_TEMPLATE.md"}, false); p.docsOnly || p.fullShort || strings.Join(p.extraPackages, ",") != "./tools/release" {
		t.Fatalf(".github edit must not be docsOnly and must test tools/release, got %+v", p)
	}
	if p := classifyFastChanges([]string{"go.mod"}, false); !p.fullShort || !p.needServerBuild {
		t.Fatalf("go.mod change must trigger fullShort+needServerBuild, got %+v", p)
	}
	if p := classifyFastChanges([]string{"internal/library/paths_other.go"}, false); !p.needServerBuild {
		t.Fatalf("*_other.go change must trigger needServerBuild, got %+v", p)
	}
	if p := classifyFastChanges([]string{"internal/library/old.go"}, true); !p.fullShort || !p.needServerBuild {
		t.Fatalf("deleted .go file must fail open to fullShort+needServerBuild, got %+v", p)
	}
}

func TestExpandReverseDepPackages(t *testing.T) {
	graph := strings.Join([]string{
		"trace.invalid/trace/internal/site|fmt||",
		"trace.invalid/trace/internal/service|trace.invalid/trace/internal/site||",
		"trace.invalid/trace/internal/ui|trace.invalid/trace/internal/service||",
		"trace.invalid/trace/cmd/trace-server|trace.invalid/trace/internal/service||",
		"trace.invalid/trace/tools/uishots|trace.invalid/trace/internal/ui||",
		"trace.invalid/trace/tools/actcheck|fmt|trace.invalid/trace/internal/service|",
		"trace.invalid/trace/tools/checkdocs|fmt||",
	}, "\n")

	targets, touchesServer, fellOpen := expandReverseDepPackages([]string{"internal/service"}, nil, graph)
	if fellOpen {
		t.Fatal("unexpected fail-open")
	}
	if !touchesServer {
		t.Fatal("expected cmd/trace-server dependency to set touchesServer=true")
	}
	got := strings.Join(targets, ",")
	want := "./cmd/trace-server,./internal/service,./internal/ui,./tools/actcheck,./tools/uishots"
	if got != want {
		t.Fatalf("targets = %q, want %q", got, want)
	}

	leafTargets, leafServer, leafOpen := expandReverseDepPackages([]string{"tools/checkdocs"}, nil, graph)
	if leafOpen || leafServer || strings.Join(leafTargets, ",") != "./tools/checkdocs" {
		t.Fatalf("leaf checkdocs = targets=%v server=%v open=%v", leafTargets, leafServer, leafOpen)
	}

	openTargets, openServer, fellOpen2 := expandReverseDepPackages([]string{"internal/linuxonly"}, nil, graph)
	if !fellOpen2 || !openServer || strings.Join(openTargets, ",") != "./..." {
		t.Fatalf("missing pkg should fail open: targets=%v server=%v open=%v", openTargets, openServer, fellOpen2)
	}
}

func TestParseGitNameStatusAndCleanGitEnv(t *testing.T) {
	files, delGo := parseGitNameStatus("M\tinternal/ui/app.go\nD\tinternal/ui/old.go\nR100\ta/x.go\tb/x.go\n")
	if !delGo || len(files) != 4 {
		t.Fatalf("parseGitNameStatus = files=%v delGo=%v", files, delGo)
	}
	cleaned := cleanGitEnv([]string{"PATH=/bin", "GIT_DIR=/tmp/.git", "git_work_tree=/tmp", "TRACE_QUIET=1"})
	if strings.Join(cleaned, ",") != "PATH=/bin,TRACE_QUIET=1" {
		t.Fatalf("cleanGitEnv = %v", cleaned)
	}
}

func TestRunStepsParallelDeterministicOrderAndErrorReporting(t *testing.T) {
	t.Parallel()
	secondDone := make(chan struct{})
	steps := []checkStep{
		{
			name: "step-a",
			fn: func() (string, error) {
				<-secondDone // force step-b to finish strictly before step-a
				return "out-a\n", nil
			},
		},
		{
			name: "step-b",
			fn: func() (string, error) {
				defer close(secondDone)
				return "out-b\n", errors.New("boom-b")
			},
		},
		{
			name: "step-c",
			fn: func() (string, error) {
				return "out-c", errors.New("boom-c")
			},
		},
	}
	var outBuf, errBuf bytes.Buffer
	err := runStepsParallel(steps, 3, &outBuf, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "step-b") || !strings.Contains(err.Error(), "boom-b") {
		t.Fatalf("runStepsParallel err = %v, want first failing step step-b", err)
	}
	outStr := outBuf.String()
	idxA := strings.Index(outStr, "out-a\nOK  [check] step-a")
	idxB := strings.Index(outStr, "out-b\n")
	idxC := strings.Index(outStr, "out-c\n")
	if idxA < 0 || idxB < 0 || idxC < 0 || !(idxA < idxB && idxB < idxC) {
		t.Fatalf("stdout not deterministically ordered (a=%d b=%d c=%d):\n%s", idxA, idxB, idxC, outStr)
	}
	errStr := errBuf.String()
	failB := strings.Index(errStr, "FAIL [check] step-b")
	failC := strings.Index(errStr, "FAIL [check] step-c")
	if failB < 0 || failC < 0 || !(failB < failC) {
		t.Fatalf("stderr failures not deterministically ordered (b=%d c=%d):\n%s", failB, failC, errStr)
	}
}

func TestRunServerBuildTasksParallelAndDeterministicError(t *testing.T) {
	t.Parallel()
	enteredBoth := make(chan struct{}, 2)
	release := make(chan struct{})
	tasks := []serverBuildTask{
		{
			label: "linux/amd64",
			fn: func() error {
				enteredBoth <- struct{}{}
				<-release
				return errors.New("amd64 fail")
			},
		},
		{
			label: "linux/arm64",
			fn: func() error {
				enteredBoth <- struct{}{}
				<-release
				return errors.New("arm64 fail")
			},
		},
	}
	done := make(chan error, 1)
	go func() {
		done <- runServerBuildTasks(tasks)
	}()
	// Receiving both tokens before closing release proves concurrent execution.
	<-enteredBoth
	<-enteredBoth
	close(release)
	err := <-done
	if err == nil || !strings.Contains(err.Error(), "linux/amd64") || !strings.Contains(err.Error(), "amd64 fail") {
		t.Fatalf("runServerBuildTasks err = %v, want deterministic first error linux/amd64", err)
	}
}

func TestClassifyCIScopeAndOutput(t *testing.T) {
	exists := func(sha string) bool { return sha == "abc123" }

	cases := []struct {
		name      string
		event     string
		base      string
		before    string
		files     []string
		diffErr   error
		wantDocs  bool
		wantRange string
	}{
		{
			name:      "PR docs and curated assets only",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{"README.md", "README.en.md", "docs/guides/quick-start.md", "docs/assets/trace-home.png", "docs/assets/diagram.svg"},
			wantDocs:  true,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "PR touching .github/workflows escalates",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{"README.md", ".github/workflows/ci.yml"},
			wantDocs:  false,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "PR touching .github/PULL_REQUEST_TEMPLATE.md escalates",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{".github/PULL_REQUEST_TEMPLATE.md"},
			wantDocs:  false,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "PR touching LICENSE escalates",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{"README.md", "LICENSE"},
			wantDocs:  false,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "PR touching THIRD-PARTY-NOTICES.txt escalates",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{"THIRD-PARTY-NOTICES.txt"},
			wantDocs:  false,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "PR touching go.mod escalates",
			event:     "pull_request",
			base:      "abc123",
			files:     []string{"go.mod"},
			wantDocs:  false,
			wantRange: "abc123...HEAD",
		},
		{
			name:      "push with valid before SHA docs-only",
			event:     "push",
			before:    "abc123",
			files:     []string{"docs/README.md"},
			wantDocs:  true,
			wantRange: "abc123..HEAD",
		},
		{
			name:     "push with zero before SHA fails closed",
			event:    "push",
			before:   zeroGitSHA,
			files:    []string{"README.md"},
			wantDocs: false,
		},
		{
			name:     "missing base commit fails closed",
			event:    "pull_request",
			base:     "missing999",
			files:    []string{"README.md"},
			wantDocs: false,
		},
		{
			name:     "empty changed file list fails closed",
			event:    "pull_request",
			base:     "abc123",
			files:    nil,
			wantDocs: false,
		},
		{
			name:     "git diff error fails closed",
			event:    "pull_request",
			base:     "abc123",
			diffErr:  errors.New("git diff failed"),
			wantDocs: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotSpec string
			res := classifyCIScope(tc.event, tc.base, tc.before, exists, func(spec string) ([]string, error) {
				gotSpec = spec
				return tc.files, tc.diffErr
			})
			if res.DocsOnly != tc.wantDocs {
				t.Fatalf("DocsOnly = %v (%s), want %v", res.DocsOnly, res.Reason, tc.wantDocs)
			}
			if tc.wantRange != "" && gotSpec != tc.wantRange {
				t.Fatalf("diff spec = %q, want %q", gotSpec, tc.wantRange)
			}
		})
	}

	outFile := filepath.Join(t.TempDir(), "github_output.txt")
	if err := writeCIScopeOutput(outFile, "docs_only=true\n"); err != nil {
		t.Fatalf("writeCIScopeOutput: %v", err)
	}
	raw, err := os.ReadFile(outFile)
	testutil.NoError(t, err)
	if string(raw) != "docs_only=true\n" {
		t.Fatalf("GITHUB_OUTPUT content = %q, want docs_only=true\\n", string(raw))
	}
}

func TestInternalPackageDAGGuard(t *testing.T) {
	t.Run("valid unidirectional internal DAG passes", func(t *testing.T) {
		stream := strings.Join([]string{
			`{"ImportPath":"trace.invalid/trace/internal/storage","Imports":["os","path/filepath"]}`,
			`{"ImportPath":"trace.invalid/trace/internal/library","Imports":["trace.invalid/trace/internal/storage","trace.invalid/trace/internal/site"]}`,
			`{"ImportPath":"trace.invalid/trace/internal/ui","Imports":["trace.invalid/trace/internal/service","trace.invalid/trace/internal/player"]}`,
			`{"ImportPath":"trace.invalid/trace/internal/shell","Imports":["trace.invalid/trace/internal/ui","trace.invalid/trace/internal/service"]}`,
		}, "\n")
		if err := validateInternalDAGJSON(stream); err != nil {
			t.Fatalf("expected valid DAG to pass, got: %v", err)
		}
	})

	t.Run("lower layer importing ui or shell is rejected", func(t *testing.T) {
		for _, tc := range []struct {
			pkg string
			imp string
		}{
			{"internal/storage", "internal/ui"},
			{"internal/credential", "internal/shell"},
			{"internal/site", "internal/ui"},
			{"internal/library", "internal/shell"},
			{"internal/service", "internal/ui"},
			{"internal/ui", "internal/shell"},
		} {
			stream := `{"ImportPath":"trace.invalid/trace/` + tc.pkg + `","Imports":["trace.invalid/trace/` + tc.imp + `"]}`
			err := validateInternalDAGJSON(stream)
			if err == nil || !strings.Contains(err.Error(), "internal DAG violation") {
				t.Fatalf("%s -> %s: expected internal DAG violation, got: %v", tc.pkg, tc.imp, err)
			}
		}
	})

	t.Run("lower layer test importing ui or shell is rejected", func(t *testing.T) {
		stream := `{"ImportPath":"trace.invalid/trace/internal/library","Imports":["trace.invalid/trace/internal/storage"],"TestImports":["trace.invalid/trace/internal/ui"]}`
		err := validateInternalDAGJSON(stream)
		if err == nil || !strings.Contains(err.Error(), "internal DAG test violation") {
			t.Fatalf("expected internal DAG test violation, got: %v", err)
		}
	})

	t.Run("unregistered internal package fails loudly", func(t *testing.T) {
		stream := `{"ImportPath":"trace.invalid/trace/internal/mystery","Imports":["fmt"]}`
		err := validateInternalDAGJSON(stream)
		if err == nil || !strings.Contains(err.Error(), "unregistered internal package") {
			t.Fatalf("expected unregistered package error, got: %v", err)
		}
	})
}

func TestRunCmdStdoutHelperProcess(t *testing.T) {
	if os.Getenv("TRACE_CHECK_TEST_HELPER") != "1" {
		return
	}
	fmt.Fprintln(os.Stderr, "go: downloading example.com/synthetic/mod v1.0.0")
	fmt.Fprintln(os.Stderr, "go: downloading example.com/synthetic/dep v2.1.0")
	if out := os.Getenv("TRACE_CHECK_TEST_STDOUT"); out != "" {
		fmt.Fprint(os.Stdout, out)
	}
	if os.Getenv("TRACE_CHECK_TEST_FAIL") == "1" {
		fmt.Fprintln(os.Stderr, "synthetic go list error detail")
		os.Exit(2)
	}
	os.Exit(0)
}

func TestRunCmdStdoutWithEnvSeparatesStderr(t *testing.T) {
	t.Run("cold-cache stderr does not corrupt internal DAG JSON stdout", func(t *testing.T) {
		dagJSON := strings.Join([]string{
			`{"ImportPath":"trace.invalid/trace/internal/storage","Imports":["os"]}`,
			`{"ImportPath":"trace.invalid/trace/internal/library","Imports":["trace.invalid/trace/internal/storage"]}`,
		}, "\n") + "\n"
		env := []string{
			"TRACE_CHECK_TEST_HELPER=1",
			"TRACE_CHECK_TEST_STDOUT=" + dagJSON,
		}

		combined, err := runCmdWithEnv(env, os.Args[0], "-test.run=^TestRunCmdStdoutHelperProcess$")
		if err != nil {
			t.Fatalf("runCmdWithEnv unexpected err: %v", err)
		}
		if err := validateInternalDAGJSON(combined); err == nil {
			t.Fatalf("expected combined stdout+stderr output to fail JSON decoding, got nil (combined=%q)", combined)
		}

		err = checkInternalDAGWith([]string{"linux"}, func(goos string) (string, error) {
			return runCmdStdoutWithEnv(env, os.Args[0], "-test.run=^TestRunCmdStdoutHelperProcess$")
		})
		if err != nil {
			t.Fatalf("checkInternalDAGWith failed with stderr download noise: %v", err)
		}
	})

	t.Run("cold-cache stderr does not corrupt dependency direction or reverse-dep graph stdout", func(t *testing.T) {
		depLines := strings.Join([]string{
			"trace.invalid/trace/internal/site|context,strings|context,strings||",
			"trace.invalid/trace/internal/service|trace.invalid/trace/internal/site|trace.invalid/trace/internal/site||",
		}, "\n") + "\n"
		env := []string{
			"TRACE_CHECK_TEST_HELPER=1",
			"TRACE_CHECK_TEST_STDOUT=" + depLines,
		}

		out, err := runCmdStdoutWithEnv(env, os.Args[0], "-test.run=^TestRunCmdStdoutHelperProcess$")
		if err != nil {
			t.Fatalf("runCmdStdoutWithEnv unexpected err: %v", err)
		}
		if strings.Contains(out, "go: downloading") {
			t.Fatalf("stdout leaked stderr noise: %q", out)
		}
		if err := validateDependencyOutput(out); err != nil {
			t.Fatalf("validateDependencyOutput failed: %v", err)
		}

		graphLines := strings.Join([]string{
			"trace.invalid/trace/internal/site|fmt||",
			"trace.invalid/trace/internal/service|trace.invalid/trace/internal/site||",
		}, "\n") + "\n"
		graphOut, err := runCmdStdoutWithEnv([]string{
			"TRACE_CHECK_TEST_HELPER=1",
			"TRACE_CHECK_TEST_STDOUT=" + graphLines,
		}, os.Args[0], "-test.run=^TestRunCmdStdoutHelperProcess$")
		if err != nil {
			t.Fatalf("runCmdStdoutWithEnv(graph) unexpected err: %v", err)
		}
		targets, _, fellOpen := expandReverseDepPackages([]string{"internal/site"}, nil, graphOut)
		if fellOpen || strings.Join(targets, ",") != "./internal/service,./internal/site" {
			t.Fatalf("expandReverseDepPackages = targets=%v fellOpen=%v", targets, fellOpen)
		}
	})

	t.Run("non-zero exit surfaces stderr diagnostic loudly", func(t *testing.T) {
		env := []string{
			"TRACE_CHECK_TEST_HELPER=1",
			"TRACE_CHECK_TEST_FAIL=1",
			"TRACE_CHECK_TEST_STDOUT=partial-output",
		}

		out, err := runCmdStdoutWithEnv(env, os.Args[0], "-test.run=^TestRunCmdStdoutHelperProcess$")
		if err == nil {
			t.Fatal("expected non-zero exit error, got nil")
		}
		if out != "partial-output" {
			t.Fatalf("stdout = %q, want %q", out, "partial-output")
		}
		if !strings.Contains(err.Error(), "synthetic go list error detail") {
			t.Fatalf("err = %q, want stderr detail", err.Error())
		}

		dagErr := checkInternalDAGWith([]string{"linux"}, func(goos string) (string, error) {
			return runCmdStdoutWithEnv(env, os.Args[0], "-test.run=^TestRunCmdStdoutHelperProcess$")
		})
		if dagErr == nil || !strings.Contains(dagErr.Error(), "GOOS=linux") || !strings.Contains(dagErr.Error(), "synthetic go list error detail") {
			t.Fatalf("checkInternalDAGWith err = %v, want GOOS=linux and stderr detail", dagErr)
		}

		depErr := checkDependencyDirectionWith([]string{"linux"}, func(goos string) (string, error) {
			return runCmdStdoutWithEnv(env, os.Args[0], "-test.run=^TestRunCmdStdoutHelperProcess$")
		})
		if depErr == nil || !strings.Contains(depErr.Error(), "GOOS=linux") || !strings.Contains(depErr.Error(), "synthetic go list error detail") {
			t.Fatalf("checkDependencyDirectionWith err = %v, want GOOS=linux and stderr detail", depErr)
		}
	})
}
