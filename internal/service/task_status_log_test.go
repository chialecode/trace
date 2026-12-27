package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
)

// A running task reports progress about once a second; only status changes
// reach the log (2026-11-15: one task wrote 115 identical "-> running" lines).
func TestTaskStatusLogOnlyLogsChanges(t *testing.T) {
	t.Parallel()
	l := newTaskStatusLog()
	var logged []string
	for _, st := range []string{"queued", "running", "running", "running", "paused", "running", "running", "completed"} {
		if l.changed("dl-1", st) {
			logged = append(logged, st)
		}
	}
	want := []string{"queued", "running", "paused", "running", "completed"}
	if len(logged) != len(want) {
		t.Fatalf("logged %v, want %v", logged, want)
	}
	for i := range want {
		if logged[i] != want[i] {
			t.Fatalf("logged %v, want %v", logged, want)
		}
	}
	if len(l.last) != 0 {
		t.Fatalf("finished task still remembered: %v", l.last)
	}
	if !l.changed("dl-2", "running") || l.changed("dl-2", "running") {
		t.Fatal("tasks are tracked independently")
	}
}

func TestFormatDownloadTaskTransitionLog(t *testing.T) {
	t.Parallel()
	b := &Backend{}

	cases := []struct {
		name string
		task download.Task
		want string
	}{
		{
			name: "running_omits_error_fields",
			task: download.Task{TaskID: "dl-1", TargetID: "BV1SYNTH01", Status: "running", ErrorKind: "network", ErrorMessage: "stale"},
			want: "download task dl-1 (BV1SYNTH01) -> running",
		},
		{
			name: "completed_omits_error_fields",
			task: download.Task{TaskID: "dl-2", TargetID: "BV1SYNTH02", Status: "completed"},
			want: "download task dl-2 (BV1SYNTH02) -> completed",
		},
		{
			name: "failed_includes_kind_and_error",
			task: download.Task{TaskID: "dl-3", TargetID: "5099000001", Status: "failed", ErrorKind: "schema_changed", ErrorMessage: "weibo [schema_changed]: 微博详情返回的编号与请求不符"},
			want: "download task dl-3 (5099000001) -> failed kind=schema_changed err=weibo [schema_changed]: 微博详情返回的编号与请求不符",
		},
		{
			name: "failed_falls_back_to_last_error",
			task: download.Task{TaskID: "dl-4", TargetID: "BV1SYNTH04", Status: "failed", Site: "bilibili", Source: "auto", Files: []download.TaskFileProgress{{Role: "video", Status: "failed"}}, Attempts: []download.TaskAttempt{{Attempt: 2, HTTPStatus: 416, Offset: 5}}, ErrorKind: "storage", LastError: "bilibili [storage]: 目标文件已存在且未由本任务登记"},
			want: "download task dl-4 (BV1SYNTH04) -> failed source=auto batch_retryable=false site=bilibili failed_role=video last_attempt=2 last_http=416 range=true kind=storage err=bilibili [storage]: 目标文件已存在且未由本任务登记",
		},
		{
			name: "paused_network_includes_kind_pause_reason_and_error",
			task: download.Task{TaskID: "dl-5", TargetID: "BV1SYNTH05", Status: "paused", PauseReason: "network", ErrorKind: "network", ErrorMessage: "已暂停（网络）：分段重试已达上限"},
			want: "download task dl-5 (BV1SYNTH05) -> paused kind=network pause_reason=network err=已暂停（网络）：分段重试已达上限",
		},
		{
			name: "paused_user_includes_only_pause_reason",
			task: download.Task{TaskID: "dl-6", TargetID: "BV1SYNTH06", Status: "paused", PauseReason: "user"},
			want: "download task dl-6 (BV1SYNTH06) -> paused pause_reason=user",
		},
		{
			name: "partial_includes_kind_and_missing_summary",
			task: download.Task{TaskID: "dl-7", TargetID: "5099000007", Status: "partial", ErrorKind: "unavailable", ErrorMessage: "images/01_live.mp4 (unavailable)"},
			want: "download task dl-7 (5099000007) -> partial kind=unavailable err=images/01_live.mp4 (unavailable)",
		},
		{
			name: "malformed_kind_token_dropped_safely",
			task: download.Task{TaskID: "dl-8", TargetID: "BV1SYNTH08", Status: "failed", ErrorKind: "token=bad", PauseReason: "bad reason", ErrorMessage: "普通错误"},
			want: "download task dl-8 (BV1SYNTH08) -> failed err=普通错误",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := b.formatDownloadTaskTransitionLog(tc.task)
			if got != tc.want {
				t.Fatalf("formatDownloadTaskTransitionLog() =\n  %q\nwant:\n  %q", got, tc.want)
			}
			if sanitized := b.sanitizeLogLine(got); sanitized != got {
				t.Fatalf("sanitizeLogLine altered/redacted formatted line:\n  got:  %q\n  want: %q", sanitized, got)
			}
		})
	}
}

func TestDownloadTaskTransitionLogStripsURLsAndSecretsWithoutRedactingLine(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer b.Close()

	const (
		synthBiliSess   = "synth_bili_sess_secret_987654"
		synthDouyinSess = "synth_dy_sess_secret_654321"
	)
	if _, err := b.cred.SaveManual("SESSDATA="+synthBiliSess+"; bili_jct=synth_csrf_val; DedeUserID=10001", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.douyinCred.SaveDouyinManual("sessionid=" + synthDouyinSess + "; ttwid=synth_ttwid_val"); err != nil {
		t.Fatal(err)
	}

	tasks := []download.Task{
		{
			TaskID:       "dl-sec-url",
			TargetID:     "5099000101",
			Status:       "failed",
			ErrorKind:    "forbidden",
			ErrorMessage: `GET "https://cdn.example.invalid/media/clip.mp4?upsig=SYNTH_UPSIG_1&Expires=1700000000&KID=k1&ssig=SYNTH_SSIG_1": HTTP 403`,
		},
		{
			TaskID:       "dl-sec-kv",
			TargetID:     "5099000102",
			Status:       "failed",
			ErrorKind:    "auth_required",
			ErrorMessage: `upstream rejected Authorization: Bearer SYNTH_BEARER_999; Cookie: SESSDATA=` + synthBiliSess + `; {"token":"SYNTH_JSON_TOK","Authorization":"Bearer SYNTH_JSON_BEARER","msg":"denied"}; /api/detail?e=12345&token=SYNTH_QTOK_2; raw=` + synthDouyinSess,
		},
		{
			TaskID:       "dl-sec-encoded",
			TargetID:     "5099000103",
			Status:       "paused",
			PauseReason:  "network",
			ErrorKind:    "network",
			ErrorMessage: "proxy error %74oken%3DSYNTH_ENC_SECRET_3",
		},
		{
			TaskID:       "dl-sec-multiline",
			TargetID:     "5099000104",
			Status:       "partial",
			ErrorKind:    "unavailable",
			ErrorMessage: "line one\nline two\r\n" + strings.Repeat("字", 260),
		},
	}

	for _, tk := range tasks {
		b.logInfo(b.formatDownloadTaskTransitionLog(tk))
	}

	raw, err := os.ReadFile(b.logPath)
	if err != nil {
		t.Fatalf("read trace.log: %v", err)
	}
	allLines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var dlLines []string
	for _, ln := range allLines {
		if strings.HasPrefix(strings.TrimSpace(ln), "line two") {
			t.Fatalf("newline injection created extra log line: %q", ln)
		}
		if strings.Contains(ln, "[REDACTED_LOG_LINE]") {
			t.Fatalf("trace.log unexpectedly full-line redacted:\n%s", string(raw))
		}
		if strings.Contains(ln, "download task dl-sec-") {
			dlLines = append(dlLines, ln)
		}
	}
	if len(dlLines) != len(tasks) {
		t.Fatalf("expected %d download transition lines, got %d:\n%s", len(tasks), len(dlLines), string(raw))
	}

	forbidden := []string{
		"[REDACTED_LOG_LINE]",
		"https://",
		"cdn.example.invalid",
		"SYNTH_UPSIG_1",
		"SYNTH_SSIG_1",
		"Expires=",
		"KID=",
		"SYNTH_BEARER_999",
		"SYNTH_JSON_TOK",
		"SYNTH_JSON_BEARER",
		synthBiliSess,
		synthDouyinSess,
		"SYNTH_QTOK_2",
		"SYNTH_ENC_SECRET_3",
		"?",
	}
	joinedDL := strings.Join(dlLines, "\n")
	for _, bad := range forbidden {
		if strings.Contains(joinedDL, bad) {
			t.Fatalf("trace.log leaked or full-line-redacted %q:\n%s", bad, joinedDL)
		}
	}

	// Every line must retain its task transition identity and structured kind/pause_reason.
	wantSubstrings := [][]string{
		{"download task dl-sec-url (5099000101) -> failed", "kind=forbidden", "[URL]", "HTTP 403"},
		{"download task dl-sec-kv (5099000102) -> failed", "kind=auth_required", "[REDACTED]", `"msg":"denied"`},
		{"download task dl-sec-encoded (5099000103) -> paused", "kind=network", "pause_reason=network", "err=[REDACTED]"},
		{"download task dl-sec-multiline (5099000104) -> partial", "kind=unavailable", "err=line one line two", "…"},
	}
	for i, wants := range wantSubstrings {
		for _, w := range wants {
			if !strings.Contains(dlLines[i], w) {
				t.Fatalf("line %d missing %q:\n  %s", i, w, dlLines[i])
			}
		}
	}

	// Verify RecentLogs also returns all 4 lines intact without full-line redaction.
	recent, err := b.RecentLogs(50)
	if err != nil {
		t.Fatalf("RecentLogs: %v", err)
	}
	recentMatches := 0
	for i, ln := range recent {
		if strings.Contains(ln, "[REDACTED_LOG_LINE]") {
			t.Fatalf("RecentLogs[%d] unexpectedly redacted: %s", i, ln)
		}
		if strings.Contains(ln, "download task dl-sec-") {
			recentMatches++
		}
	}
	if recentMatches != len(tasks) {
		t.Fatalf("RecentLogs download transition matches = %d, want %d", recentMatches, len(tasks))
	}
}

func TestBackendDownloadCallbackLogsTransitionDetailsToTraceLog(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer b.Close()

	now := time.Now().UTC().Format(time.RFC3339)
	for _, row := range []struct {
		id, target, key string
	}{
		{"dl-cb-1", "BV1CBTEST1", "bilibili:video:BV1CBTEST1"},
		{"dl-cb-2", "BV1CBTEST2", "bilibili:video:BV1CBTEST2"},
	} {
		if _, err := b.db.Exec(
			`INSERT INTO download_tasks (task_id, site, kind, target_id, item_key, status, created_at, updated_at)
			 VALUES (?, 'bilibili', 'video', ?, ?, 'queued', ?, ?)`,
			row.id, row.target, row.key, now, now,
		); err != nil {
			t.Fatalf("insert task %s: %v", row.id, err)
		}
	}

	if _, err := b.dl.Pause("dl-cb-1"); err != nil {
		t.Fatalf("dl.Pause: %v", err)
	}
	b.dl.PauseQueuedForBackoff("dl-cb-2", "站点处于退避期，等待退避结束")

	raw, err := os.ReadFile(filepath.Join(b.Locations().LogsDir, "trace.log"))
	if err != nil {
		t.Fatalf("read trace.log: %v", err)
	}
	logText := string(raw)
	for _, want := range []string{
		"download task dl-cb-1 (BV1CBTEST1) -> paused source=manual batch_retryable=false site=bilibili pause_reason=user",
		"download task dl-cb-2 (BV1CBTEST2) -> paused source=manual batch_retryable=true site=bilibili kind=backoff pause_reason=backoff err=站点处于退避期，等待退避结束",
	} {
		if !strings.Contains(logText, want) {
			t.Fatalf("trace.log missing %q:\n%s", want, logText)
		}
	}
}
