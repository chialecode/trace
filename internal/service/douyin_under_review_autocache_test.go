package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/subscription"
)

func synthDouyinAwemeIDAt(unixSec int64, seq uint32) string {
	return strconv.FormatInt((unixSec<<32)|int64(seq), 10)
}

func TestDouyinUnderReviewAutoCacheDefersAndLogsWarnWithAwemeID(t *testing.T) {
	t.Parallel()
	const (
		selfSecUID   = "MS4wLjABAAAA_SYNTH_DY_REV_SELF"
		authorSecUID = "MS4wLjABAAAA_SYNTH_DY_REV_AUTH"
	)

	var clockMu sync.Mutex
	curNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	underReviewID := synthDouyinAwemeIDAt(curNow.Add(-60*time.Second).Unix(), 101)
	oldPrivateID := synthDouyinAwemeIDAt(curNow.Add(-3*time.Hour).Unix(), 102)

	var srvMu sync.Mutex
	reviewPassed := false

	var dySrv *httptest.Server
	dySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			_, _ = fmt.Fprintf(w, `{"status_code":0,"user":{"uid":"88001122","sec_uid":%q,"unique_id":"synth_dy_self","nickname":"合成用户"}}`, selfSecUID)
		case "/aweme/v1/web/aweme/detail/":
			awemeID := r.URL.Query().Get("aweme_id")
			srvMu.Lock()
			passed := reviewPassed
			srvMu.Unlock()
			if awemeID == underReviewID && !passed {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status_code":  0,
					"aweme_detail": nil,
					"filter_detail": map[string]any{
						"aweme_id":      awemeID,
						"filter_reason": "status_self_see",
					},
				})
				return
			}
			if awemeID == oldPrivateID {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status_code":  0,
					"aweme_detail": nil,
					"filter_detail": map[string]any{
						"aweme_id":      awemeID,
						"filter_reason": "status_self_see",
					},
				})
				return
			}
			_, _ = fmt.Fprintf(w, `{"status_code":0,"aweme_detail":{"aweme_id":%q,"aweme_type":0,"desc":"审核通过的视频","create_time":%d,"duration":10000,"author":{"uid":"88009900","sec_uid":%q,"nickname":"合成作者"},"video":{"width":1080,"height":1920,"duration":10000,"bit_rate":[{"gear_name":"normal_1080_0","quality_type":2,"bit_rate":2500000,"is_bytevc1":0,"FPS":30,"format":"mp4","play_addr":{"width":1080,"height":1920,"data_size":3000000,"url_list":[%q]}}]}}}`,
				awemeID, nowFn().Unix()-60, authorSecUID, dySrv.URL+"/media/ok.mp4")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(dySrv.Close)

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations: loc,
		Desktop:   NewMockDesktop(),
		DouyinOpts: douyin.ClientOptions{
			Endpoints: douyin.Endpoints{
				ProfileSelf: dySrv.URL + "/aweme/v1/web/user/profile/self/",
				AwemeDetail: dySrv.URL + "/aweme/v1/web/aweme/detail/",
			},
			Now:            nowFn,
			MinInterval:    -1,
			JitterMax:      -1,
			AllowLocalhost: true,
		},
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })

	ctx := context.Background()
	if _, err := b.LoginWithCookie(ctx, "douyin", "sessionid=SYNTH_REV_SESS; ttwid=SYNTH_REV_TTWID", ""); err != nil {
		t.Fatalf("LoginWithCookie: %v", err)
	}

	// 1. Auto-cache path on newly published status_self_see (60s old):
	//    - returns ErrKindUnavailable wrapped as transient (subscription.IsTransientUnavailableError == true)
	//    - logs [WARN] with aweme_id=<id>, NOT [ERROR], and does not populate RecentErrors.
	_, err = b.enqueueDouyinWorkWithSource(ctx, underReviewID, "auto", authorSecUID, "合成作者")
	if !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("auto under-review err = %v, want ErrKindUnavailable", err)
	}
	if !subscription.IsTransientUnavailableError(err) {
		t.Fatalf("expected subscription.IsTransientUnavailableError(err) == true for newly published status_self_see, got false (err=%v)", err)
	}
	if errs := b.RecentErrors(); len(errs) != 0 {
		t.Fatalf("expected 0 RecentErrors for auto-cache unavailable, got %+v", errs)
	}

	// 2. Auto-cache path on old status_self_see (3h old, outside 7200s window):
	//    - returns plain ErrKindUnavailable (IsTransientUnavailableError == false)
	//    - still logs [WARN] with aweme_id=<id>, NOT [ERROR].
	_, errOld := b.enqueueDouyinWorkWithSource(ctx, oldPrivateID, "auto", authorSecUID, "合成作者")
	if !site.IsKind(errOld, site.ErrKindUnavailable) {
		t.Fatalf("auto old private err = %v, want ErrKindUnavailable", errOld)
	}
	if subscription.IsTransientUnavailableError(errOld) {
		t.Fatalf("expected IsTransientUnavailableError == false outside 7200s window, got true (err=%v)", errOld)
	}

	rawLogBeforeManual, err := os.ReadFile(b.logPath)
	if err != nil {
		t.Fatalf("read trace.log: %v", err)
	}
	logStr := string(rawLogBeforeManual)
	if strings.Contains(logStr, "[REDACTED_LOG_LINE]") {
		t.Fatalf("trace.log was unexpectedly redacted:\n%s", logStr)
	}
	if !strings.Contains(logStr, "[WARN] CacheDouyinWork aweme_id="+underReviewID+":") {
		t.Fatalf("expected [WARN] CacheDouyinWork aweme_id=%s in trace.log, got:\n%s", underReviewID, logStr)
	}
	if !strings.Contains(logStr, "[WARN] CacheDouyinWork aweme_id="+oldPrivateID+":") {
		t.Fatalf("expected [WARN] CacheDouyinWork aweme_id=%s in trace.log, got:\n%s", oldPrivateID, logStr)
	}
	if strings.Contains(logStr, "[ERROR] CacheDouyinWork") {
		t.Fatalf("auto-cache unavailable must not log [ERROR]:\n%s", logStr)
	}

	// 3. Manual CacheDouyinWork on under-review work preserves ErrKindUnavailable UX
	//    and logs [ERROR] with aweme_id=<id>.
	_, manualErr := b.CacheDouyinWork(ctx, underReviewID)
	if !site.IsKind(manualErr, site.ErrKindUnavailable) || !strings.Contains(manualErr.Error(), "审核中") {
		t.Fatalf("manual CacheDouyinWork err = %v, want ErrKindUnavailable with under-review message", manualErr)
	}
	rawLogAfterManual, err := os.ReadFile(b.logPath)
	if err != nil {
		t.Fatalf("read trace.log after manual: %v", err)
	}
	if !strings.Contains(string(rawLogAfterManual), "[ERROR] CacheDouyinWork aweme_id="+underReviewID+":") {
		t.Fatalf("expected manual CacheDouyinWork to log [ERROR] with aweme_id=%s, got:\n%s", underReviewID, string(rawLogAfterManual))
	}

	// 4. Once review passes, auto-cache enqueue succeeds cleanly.
	srvMu.Lock()
	reviewPassed = true
	srvMu.Unlock()
	task, err := b.enqueueDouyinWorkWithSource(ctx, underReviewID, "auto", authorSecUID, "合成作者")
	if err != nil || task.TaskID == "" {
		t.Fatalf("expected auto-cache enqueue to succeed once review passes, task=%+v err=%v", task, err)
	}
}
