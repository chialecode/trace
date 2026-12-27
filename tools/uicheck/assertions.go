package main

import (
	"encoding/json"
	"fmt"

	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"trace.invalid/trace/internal/player"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/ui"
	mygoui "github.com/egoist/mygo/ui"
)

type SceneAssertion struct {
	Scene                   string                 `json:"scene"`
	Width                   int                    `json:"width"`
	Height                  int                    `json:"height"`
	Controls                map[string]mygoui.Rect `json:"controls"`
	LayoutIssues            []string               `json:"layoutIssues,omitempty"`
	LeftRect                mygoui.Rect            `json:"leftRect"`
	CenterRect              mygoui.Rect            `json:"centerRect"`
	PanelRect               *mygoui.Rect           `json:"panelRect,omitempty"`
	NoHorizontalOver        bool                   `json:"noHorizontalOverflow"`
	FixedSidebarsOnScr      bool                   `json:"fixedSidebarsOnScroll"`
	RequiredControlsVisible bool                   `json:"requiredControlsVisible"`
	ForbiddenControlsAbsent bool                   `json:"forbiddenControlsAbsent"`
	RequiredChecked         []string               `json:"requiredChecked,omitempty"`
	MissingLabels           []string               `json:"missingLabels,omitempty"`
	MissingTexts            []string               `json:"missingTexts,omitempty"`
	ForbiddenChecked        []string               `json:"forbiddenChecked,omitempty"`
	ForbiddenFound          []string               `json:"forbiddenFound,omitempty"`
	ForbiddenTextsFound     []string               `json:"forbiddenTextsFound,omitempty"`
	Passed                  bool                   `json:"passed"`
}

type UICheckReport struct {
	GeneratedAt                 string           `json:"generatedAt"`
	HeadlessTester              bool             `json:"headlessTester"`
	AudioMutedNullSink          bool             `json:"audioMutedNullSink"`
	VirtualFeedCount            int              `json:"virtualFeedCount"`
	ComposeGuardPassed          bool             `json:"composeGuardPassed"`
	SiteFiltersVerified         bool             `json:"siteFiltersVerified"`
	SiteBadgesInSixPlaces       bool             `json:"siteBadgesInSixPlaces"`
	SubscriptionGridNoSiteBadge bool             `json:"subscriptionGridNoSiteBadge"`
	XBadgesInSixPlaces          bool             `json:"xBadgesInSixPlaces"`
	FiveSegmentFilterNoOverflow bool             `json:"fiveSegmentFilterNoOverflow"`
	XAccountRowNoLiveNoRecord   bool             `json:"xAccountRowNoLiveNoRecord"`
	LoginXRiskDisclosureShown   bool             `json:"loginXRiskDisclosureShown"`
	PlayerControlsBottomBarOK   bool             `json:"playerControlsBottomBarOK"`
	Assertions                  []SceneAssertion `json:"assertions"`
	Passed                      bool             `json:"passed"`
}

// checkRow compares sibling controls only. Nested labels and overlay panels
// intentionally share their parents' bounds and must not be compared as peers.
func (a *SceneAssertion) checkRow(maxGap float32, labels ...string) {
	for i := 1; i < len(labels); i++ {
		left, right := a.Controls[labels[i-1]], a.Controls[labels[i]]
		gap := right.X - left.X - left.W
		dy := right.Y + right.H/2 - left.Y - left.H/2
		if left.W <= 0 || right.W <= 0 || gap < -0.5 || gap > maxGap || dy < -3 || dy > 3 {
			a.Passed = false
			a.LayoutIssues = append(a.LayoutIssues, fmt.Sprintf("%s / %s 间距 %.1f，中心偏差 %.1f", labels[i-1], labels[i], gap, dy))
		}
	}
}

// verifyFiveSegmentSiteFilter ensures all 5 site filter segments
// ("全部 / B 站 / 抖音 / 微博 / X") fit cleanly on one row with zero horizontal
// overflow, clipping, or overlap (including at 720px narrow width).
func verifyFiveSegmentSiteFilter(tt *mygoui.Tester, prefix string, width int) bool {
	segments := []string{"全部", "B 站", "抖音", "微博", "X"}
	prevRight := float32(-1)
	var firstY, firstW float32
	for i, seg := range segments {
		r, ok := tt.Find(prefix + seg)
		if !ok || r.W <= 12 || r.H <= 0 || r.X < -0.5 || r.X+r.W > float32(width)+0.5 {
			return false
		}
		if i == 0 {
			firstY = r.Y
			firstW = r.W
		} else {
			dy := r.Y - firstY
			if dy < -1.0 || dy > 1.0 {
				return false
			}
			if r.X < prevRight-0.5 {
				return false
			}
			// All 5 segments use equal Grow(1).Basis(0) sizing; a sharply
			// narrower trailing segment indicates right-edge viewport clipping.
			if r.W < firstW*0.75 {
				return false
			}
		}
		prevRight = r.X + r.W
	}
	return true
}

// verifyLoginXRiskDisclosure confirms the X login segment displays the neutral
// factual risk disclosure visibly and strictly above the submit button.
func verifyLoginXRiskDisclosure(tt *mygoui.Tester, width, height int) bool {
	riskRect, okR := tt.Find("X登录风险提示")
	submitRect, okS := tt.Find("验证并登录X")
	if !okR || !okS {
		return false
	}
	if riskRect.W <= 0 || riskRect.H <= 0 || riskRect.X < -0.5 || riskRect.Y < -0.5 ||
		riskRect.X+riskRect.W > float32(width)+0.5 || riskRect.Y+riskRect.H > float32(height)+0.5 {
		return false
	}
	if submitRect.W <= 0 || submitRect.H <= 0 || submitRect.Y+submitRect.H > float32(height)+0.5 {
		return false
	}
	if riskRect.Y+riskRect.H > submitRect.Y+1.0 {
		return false
	}
	requiredPhrases := []string{
		"使用前请注意",
		"不是官方开放 API",
		"服务条款",
		"限流",
		"临时锁号",
		"封号",
		"专门账号",
		"只读不写",
		"不保存账号密码",
		"自动续期",
	}
	for _, phrase := range requiredPhrases {
		if !tt.HasText(phrase) {
			return false
		}
	}
	return true
}

// verifyXAccountRowNoLiveAndNoRecord checks that an X subscription account row
// displays the X site badge, has no record button, and (for X-only views) shows
// no live broadcast status text.
func verifyXAccountRowNoLiveAndNoRecord(tt *mygoui.Tester, xUID string, xOnly bool) bool {
	if _, ok := tt.Find("订阅详情账号站点：x:" + xUID); !ok {
		return false
	}
	if _, ok := tt.Find("开始录制 x:" + xUID); ok {
		return false
	}
	if _, ok := tt.Find("停止录制 x:" + xUID); ok {
		return false
	}
	if xOnly {
		for _, forbidden := range []string{"未开播", "直播中", "录制中", "未开通直播间"} {
			if tt.HasText(forbidden) {
				return false
			}
		}
	}
	return true
}

// verifyTagBatchSubNamesVisible confirms subscription names inside tag batch
// checklist rows are visible, stay within row/viewport bounds, and retain
// ample width instead of being squeezed out by tag summaries.
func verifyTagBatchSubNamesVisible(tt *mygoui.Tester, rowPrefix, namePrefix string, subNames []string, width int) bool {
	for _, name := range subNames {
		if !tt.HasText(name) {
			return false
		}
		rowRect, okRow := tt.Find(rowPrefix + name)
		nameRect, okName := tt.Find(namePrefix + name)
		if !okRow || !okName || rowRect.W <= 0 || rowRect.H <= 0 || nameRect.H <= 0 {
			return false
		}
		if rowRect.X < -0.5 || rowRect.X+rowRect.W > float32(width)+0.5 {
			return false
		}
		if nameRect.X < rowRect.X-0.5 || nameRect.X+nameRect.W > rowRect.X+rowRect.W+0.5 {
			return false
		}
		if nameRect.W < 160 || nameRect.W < rowRect.W*0.60 {
			return false
		}
	}
	return true
}

// verifyPlayerBottomControlsLayout confirms the redesigned player places "播放器更多菜单"
// in the bottom toolbar alongside volume/speed/fullscreen (not top-right), and keeps all
// bottom controls within the player panel with zero horizontal overflow.
func verifyPlayerBottomControlsLayout(tt *mygoui.Tester, width int) bool {
	panel, okP := tt.Find("播放层")
	topBar, okTop := tt.Find("播放器顶栏")
	botBar, okBot := tt.Find("播放器底部控制栏")
	closeBtn, okClose := tt.Find("关闭播放")
	moreBtn, okMore := tt.Find("播放器更多菜单")
	volBtn, okVol := tt.Find("播放器音量")
	fsBtn, okFS := tt.Find("播放器全屏")
	speedBtn, okSpeed := tt.Find("播放器倍速")
	if !okP || !okTop || !okBot || !okClose || !okMore || !okVol || !okFS || !okSpeed {
		return false
	}
	inPanel := func(r mygoui.Rect) bool {
		return r.W > 0 && r.H > 0 &&
			r.X >= panel.X-0.5 && r.X+r.W <= panel.X+panel.W+0.5 &&
			r.X >= -0.5 && r.X+r.W <= float32(width)+0.5 &&
			r.Y >= panel.Y-0.5 && r.Y+r.H <= panel.Y+panel.H+0.5
	}
	for _, r := range []mygoui.Rect{closeBtn, moreBtn, volBtn, fsBtn, speedBtn} {
		if !inPanel(r) {
			return false
		}
	}
	// Close stays in top bar; More sits on bottom toolbar row aligned with Volume & Fullscreen.
	if closeBtn.Y > topBar.Y+topBar.H+1 {
		return false
	}
	if moreBtn.Y < botBar.Y-1 || moreBtn.Y < closeBtn.Y+200 {
		return false
	}
	if dy := moreBtn.Y - fsBtn.Y; dy < -3 || dy > 3 {
		return false
	}
	if dy := moreBtn.Y - volBtn.Y; dy < -3 || dy > 3 {
		return false
	}
	// Right-side controls proceed cleanly left-to-right without overlap: speed -> volume -> more -> fullscreen.
	if speedBtn.X+speedBtn.W > volBtn.X+0.5 || volBtn.X+volBtn.W > moreBtn.X+0.5 || moreBtn.X+moreBtn.W > fsBtn.X+0.5 {
		return false
	}
	return true
}

// verifyComposeGuard ensures IME composition does not prematurely submit parse
// input when Enter is pressed.
func verifyComposeGuard(app *ui.App) bool {
	app.Navigate(ui.RouteParse)
	composeTester := mygoui.NewTesterWith(app.View, 1280, 860, reducedMotionTesterOptions())
	_ = composeTester.Click("链接解析输入框")
	composeTester.Compose("BV1xx411c7mD", 12)
	composeTester.Key(0, mygoui.KeyEnter)
	return app.CurrentRoute == ui.RouteParse
}

func reducedMotionTesterOptions() mygoui.TesterOptions {
	return mygoui.TesterOptions{
		Preferences: mygoui.Preferences{ReduceMotion: true},
	}
}

// sceneTester keeps one headless Tester (and its warm text shaping / glyph
// atlas and software pixel buffer) per worker, isolating every scene/width run
// via a fresh root Key(gen) so scroll offsets, hover, focus, and transient
// element state never leak between scenes or widths.
type sceneTester struct {
	app      *ui.App
	tt       *mygoui.Tester
	gen      uint64
	blank    bool
	warmup   bool
	titleBar mygoui.TitleBar
}

func newSceneTester(app *ui.App, width, height int) *sceneTester {
	st := &sceneTester{app: app, warmup: true}
	// Run one tiny warmup frame with TraceTheme + Opacity serially on the main
	// goroutine before launching workers so MyGo's one-time newRuntime
	// (frameStatsOn), linkGroupsOnce (paintGroup/checkFlat), and per-System
	// takeAppFonts/Fontconfig registration never race concurrently.
	st.tt = mygoui.NewTesterWith(st.view, width, height, reducedMotionTesterOptions())
	st.warmup = false
	return st
}

func (st *sceneTester) view(c *mygoui.Context) {
	if st.blank {
		return
	}
	if st.warmup {
		c.SetTheme(ui.TraceTheme())
		mygoui.Box(c).Opacity(0.5).Children(func() {
			mygoui.Text(c, "T").FontSize(14)
		})
		return
	}
	w, h := c.Size()
	mygoui.Box(c).Key(st.gen).Size(w, h).Children(func() {
		st.app.View(c)
	})
}

func (st *sceneTester) render(width, height int, titleBar mygoui.TitleBar) {
	if st.tt.Menu() != nil {
		st.blank = true
		st.tt.CloseMenu()
		st.blank = false
	}
	if st.titleBar != titleBar {
		st.blank = true
		st.tt.SetTitleBar(titleBar)
		st.titleBar = titleBar
		st.blank = false
	}
	st.gen++
	st.tt.SetSize(width, height)
}

func (st *sceneTester) clickAt1280(labels ...string) {
	st.render(1280, 860, mygoui.TitleBar{})
	for _, lbl := range labels {
		_ = st.tt.Click(lbl)
	}
}

func evaluateScene(tt *mygoui.Tester, sc sceneSpec, width, height int) SceneAssertion {
	return evaluateSceneCore(tt, sc, width, height, true, nil)
}

func evaluateSceneCore(tt *mygoui.Tester, sc sceneSpec, width, height int, applyTitleBar bool, preScrollCheck func(tt *mygoui.Tester, a *SceneAssertion)) SceneAssertion {
	if applyTitleBar && sc.TitleBar.Height > 0 {
		tt.SetTitleBar(sc.TitleBar)
	}
	// mygoui.NewTester/NewTesterWith, SetSize, and SetTitleBar all call settle()
	// already, so only scenes that explicitly request extra settle frames run
	// additional Frame() calls.
	for i := 0; i < sc.Frames; i++ {
		tt.Frame()
	}

	leftRect, okL := tt.Find("左栏导航")
	centerRect, okC := tt.Find("中栏内容")
	if okC && sc.InitialScrollY != 0 {
		tt.Scroll(centerRect.X+centerRect.W/2, centerRect.Y+300, 0, sc.InitialScrollY)
		leftRect, okL = tt.Find("左栏导航")
		centerRect, okC = tt.Find("中栏内容")
	}
	var panelPtr *mygoui.Rect
	noOverflow := okL && okC && leftRect.X >= -0.5 && (centerRect.X+centerRect.W) <= float32(width)+0.5

	controlsVisible := true
	var missingLabels []string
	var missingTexts []string
	checkedLabels := append([]string(nil), sc.RequiredLabels...)
	if width >= 1000 && len(sc.PanelRequiredLabels) > 0 {
		checkedLabels = append(checkedLabels, sc.PanelRequiredLabels...)
	}
	if width < 1000 && len(sc.NarrowRequiredLabels) > 0 {
		checkedLabels = append(checkedLabels, sc.NarrowRequiredLabels...)
	}
	controls := make(map[string]mygoui.Rect, len(checkedLabels))
	for _, label := range checkedLabels {
		r, ok := tt.Find(label)
		if ok {
			controls[label] = r
		}
		if !ok || r.W <= 0 || r.H <= 0 || r.X < -0.5 || r.Y < -0.5 || r.X+r.W > float32(width)+0.5 || r.Y+r.H > float32(height)+0.5 {
			controlsVisible = false
			missingLabels = append(missingLabels, fmt.Sprintf("%s(ok=%v,rect=%.1f,%.1f,%.1f,%.1f)", label, ok, r.X, r.Y, r.W, r.H))
		}
	}
	for _, txt := range sc.RequiredTexts {
		if !tt.HasText(txt) {
			controlsVisible = false
			missingTexts = append(missingTexts, txt)
		}
	}

	forbiddenAbsent := true
	var forbiddenFound []string
	var forbiddenTextsFound []string
	for _, label := range sc.ForbiddenLabels {
		if r, ok := tt.Find(label); ok {
			forbiddenAbsent = false
			forbiddenFound = append(forbiddenFound, fmt.Sprintf("%s(rect=%.1f,%.1f,%.1f,%.1f)", label, r.X, r.Y, r.W, r.H))
		}
	}
	for _, txt := range sc.ForbiddenTexts {
		if tt.HasText(txt) {
			forbiddenAbsent = false
			forbiddenTextsFound = append(forbiddenTextsFound, txt)
		}
	}

	// The context panel, where the page has one, sits between
	// the rail and the page (DEC-039).
	if pRect, okP := tt.Find("上下文侧栏"); okP {
		pc := pRect
		panelPtr = &pc
		if pRect.X < leftRect.X+leftRect.W-0.5 || pRect.X+pRect.W > centerRect.X+0.5 {
			noOverflow = false
		}
	}

	assertion := SceneAssertion{
		Scene:                   sc.Name,
		Width:                   width,
		Height:                  height,
		Controls:                controls,
		LeftRect:                leftRect,
		CenterRect:              centerRect,
		PanelRect:               panelPtr,
		NoHorizontalOver:        noOverflow,
		RequiredControlsVisible: controlsVisible,
		ForbiddenControlsAbsent: forbiddenAbsent,
		RequiredChecked:         checkedLabels,
		MissingLabels:           missingLabels,
		MissingTexts:            missingTexts,
		ForbiddenChecked:        sc.ForbiddenLabels,
		ForbiddenFound:          forbiddenFound,
		ForbiddenTextsFound:     forbiddenTextsFound,
		Passed:                  noOverflow && controlsVisible && forbiddenAbsent,
	}
	if okL && okC && leftRect.X+leftRect.W > centerRect.X+0.5 {
		assertion.LayoutIssues = append(assertion.LayoutIssues, "左栏与中栏重叠")
		assertion.Passed = false
	}
	if preScrollCheck != nil {
		preScrollCheck(tt, &assertion)
	}

	// Verify sidebars remain fixed when scrolling Center column (NFR-UI-001).
	tt.Scroll(centerRect.X+centerRect.W/2, centerRect.Y+300, 0, -320)
	leftAfter, _ := tt.Find("左栏导航")
	fixedSidebars := leftAfter == leftRect
	if panelPtr != nil {
		panelAfter, _ := tt.Find("上下文侧栏")
		if panelAfter != *panelPtr {
			fixedSidebars = false
		}
	}
	assertion.FixedSidebarsOnScr = fixedSidebars
	assertion.Passed = assertion.Passed && fixedSidebars
	return assertion
}

var viewportWidths = [...]int{1280, 1000, 720}

const (
	viewportHeight    = 860
	maxUICheckWorkers = 8
)

type sceneWorker struct {
	env    *fixtureEnv
	app    *ui.App
	st     *sceneTester
	scenes []sceneSpec
}

func (w *sceneWorker) close() {
	if w == nil {
		return
	}
	if w.app != nil {
		w.app.Close()
	}
	if w.env != nil {
		w.env.close()
	}
}

type sceneRunResult struct {
	assertions            []SceneAssertion
	allPassed             bool
	siteFiltersFailed     bool
	siteBadgesFailed      bool
	subGridNoBadgeFailed  bool
	fiveSegFailed         bool
	fiveSegChecked        int
	xAccountNoLiveFailed  bool
	xAccountNoLiveChecked int
	loginXRiskFailed      bool
	loginXRiskChecked     int
	playerBottomFailed    bool
	playerBottomChecked   int
	xBadgePlaces          []string
}

func uicheckWorkerCount() int {
	n := runtime.GOMAXPROCS(0)
	if n < 1 {
		return 1
	}
	if n > maxUICheckWorkers {
		return maxUICheckWorkers
	}
	return n
}

func isHeavyScene(name string) bool {
	return name == "tasks-live" ||
		strings.HasPrefix(name, "player") ||
		name == "home" ||
		name == "home-restored" ||
		name == "home-sub"
}

func (w *sceneWorker) runScene(sc sceneSpec, widths []int) sceneRunResult {
	res := sceneRunResult{allPassed: true}
	if sc.SetupOnce {
		resetWorkerAppState(w.env, w.app)
		sc.Setup()
	}

	for _, width := range widths {
		if !sc.SetupOnce {
			resetWorkerAppState(w.env, w.app)
			sc.Setup()
		}
		w.st.render(width, viewportHeight, sc.TitleBar)
		preScroll := func(tt *mygoui.Tester, a *SceneAssertion) {
			switch sc.Name {
			case "subscription-detail", "subscription-content-empty":
				a.checkRow(20, "添加自定义链接", "订阅管理菜单")
				a.checkRow(50, "订阅标签：内容", "订阅标签：账号")
			case "subscription-links-dialog":
				a.checkRow(20, "编辑订阅链接 1", "删除订阅链接 1")
			case "home":
				if !verifyFiveSegmentSiteFilter(tt, "主页站点筛选：", width) {
					res.fiveSegFailed = true
					res.siteFiltersFailed = true
					a.Passed = false
				} else {
					res.fiveSegChecked++
				}
				if _, ok := tt.Find("主页作者站点：" + w.env.savedXPost.ItemKey); ok && a.RequiredControlsVisible {
					res.xBadgePlaces = append(res.xBadgePlaces, "home_post")
				}
			case "library":
				if !verifyFiveSegmentSiteFilter(tt, "媒体库站点筛选：", width) {
					res.fiveSegFailed = true
					res.siteFiltersFailed = true
					a.Passed = false
				} else {
					res.fiveSegChecked++
				}
				if _, ok := tt.Find("媒体库站点：" + w.env.savedXPost.ItemKey); ok && a.RequiredControlsVisible {
					res.xBadgePlaces = append(res.xBadgePlaces, "library_card")
				}
			case "subscriptions":
				bar, okB := tt.Find("订阅搜索与排序栏")
				sel, okS := tt.Find("订阅排序方式")
				inp, okI := tt.Find("订阅搜索过滤框")
				if !okB || !okS || !okI ||
					bar.X < -0.5 || bar.X+bar.W > float32(width)+0.5 ||
					sel.X < -0.5 || sel.X+sel.W > float32(width)+0.5 ||
					inp.X+inp.W > sel.X+1.0 {
					a.NoHorizontalOver = false
					a.Passed = false
				}
			case "subscriptions-sort-recent":
				bar, okB := tt.Find("订阅搜索与排序栏")
				sel, okS := tt.Find("订阅排序方式")
				inp, okI := tt.Find("订阅搜索过滤框")
				if !okB || !okS || !okI ||
					bar.X < -0.5 || bar.X+bar.W > float32(width)+0.5 ||
					sel.X < -0.5 || sel.X+sel.W > float32(width)+0.5 ||
					inp.X+inp.W > sel.X+1.0 {
					a.NoHorizontalOver = false
					a.Passed = false
				}
				firstCell, ok1 := tt.Find("选择订阅 " + w.env.xOnlySub.ID)
				secondCell, ok2 := tt.Find("选择订阅 " + w.env.primarySub.ID)
				lastCell, ok3 := tt.Find("选择订阅 " + w.env.auroraSub.ID)
				inOrder := func(p, q mygoui.Rect) bool {
					sameRow := q.Y >= p.Y-4 && q.Y <= p.Y+4
					return q.Y > p.Y+4 || (sameRow && q.X > p.X)
				}
				if !ok1 || !ok2 || !ok3 || !inOrder(firstCell, secondCell) || !inOrder(secondCell, lastCell) {
					a.Passed = false
				}
			case "subscriptions-all-accounts":
				if !verifyFiveSegmentSiteFilter(tt, "订阅账号站点筛选：", width) {
					res.fiveSegFailed = true
					res.siteFiltersFailed = true
					a.Passed = false
				} else {
					res.fiveSegChecked++
				}
			case "x-user":
				if _, ok := tt.Find("用户页站点标记"); ok && tt.HasText("X") && a.RequiredControlsVisible {
					res.xBadgePlaces = append(res.xBadgePlaces, "user_header")
				}
			case "subscription-accounts":
				if !verifyXAccountRowNoLiveAndNoRecord(tt, w.env.xUID, false) {
					res.xAccountNoLiveFailed = true
					a.Passed = false
				} else {
					res.xAccountNoLiveChecked++
					res.xBadgePlaces = append(res.xBadgePlaces, "sub_accounts")
				}
			case "subscription-accounts-x":
				if !verifyXAccountRowNoLiveAndNoRecord(tt, w.env.xOnlyUID, true) {
					res.xAccountNoLiveFailed = true
					a.Passed = false
				} else {
					res.xAccountNoLiveChecked++
				}
			case "tasks":
				if _, ok := tt.Find("任务站点：task_demo_x"); ok && a.RequiredControlsVisible {
					res.xBadgePlaces = append(res.xBadgePlaces, "task_row")
				}
			case "parse":
				if _, ok := tt.Find("历史站点：x:1000000000000000009"); ok && a.RequiredControlsVisible {
					res.xBadgePlaces = append(res.xBadgePlaces, "recent_parse")
				}
			case "login-x":
				if !verifyLoginXRiskDisclosure(tt, width, viewportHeight) {
					res.loginXRiskFailed = true
					a.Passed = false
				} else {
					res.loginXRiskChecked++
				}
			case "settings-rules-batch":
				if !verifyTagBatchSubNamesVisible(tt, "勾选规则订阅：", "规则订阅名称：", []string{"技术频道_Alpha", "独立游戏工坊", "数字影像志"}, width) {
					a.Passed = false
				}
			case "settings-tags-multi-batch":
				if !verifyTagBatchSubNamesVisible(tt, "勾选批量订阅：", "批量订阅名称：", []string{"技术频道_Alpha", "独立游戏工坊", "数字影像志"}, width) {
					a.Passed = false
				}
			case "import-followings-douyin", "import-followings-weibo", "import-followings-x":
				panel, okPanel := tt.Find("关注导入对话框")
				if !okPanel || panel.X < -0.5 || panel.X+panel.W > float32(width)+0.5 {
					a.NoHorizontalOver = false
					a.Passed = false
					break
				}
				for _, lbl := range []string{"关注导入站点：哔哩哔哩", "关注导入站点：抖音", "关注导入站点：微博", "关注导入站点：X"} {
					r, ok := tt.Find(lbl)
					if !ok || r.X < panel.X-0.5 || r.X+r.W > panel.X+panel.W+0.5 {
						a.NoHorizontalOver = false
						a.Passed = false
						break
					}
				}
			case "player", "player-options", "player-volume", "player-multip-segments", "player-live-segments", "player-speed", "player-boost-3x":
				if !verifyPlayerBottomControlsLayout(tt, width) {
					res.playerBottomFailed = true
					a.NoHorizontalOver = false
					a.Passed = false
				} else {
					res.playerBottomChecked++
				}
			}
		}

		assertion := evaluateSceneCore(w.st.tt, sc, width, viewportHeight, false, preScroll)

		if sc.Name == "home" || sc.Name == "library" {
			if !assertion.RequiredControlsVisible {
				res.siteFiltersFailed = true
			}
		}
		switch sc.Name {
		case "home", "subscription-detail", "subscription-accounts", "subscription-accounts-x", "parse", "user", "douyin-user", "weibo-user", "x-user", "library", "tasks", "tasks-queue", "tasks-live", "tasks-attention":
			if !assertion.RequiredControlsVisible {
				res.siteBadgesFailed = true
			}
		case "subscriptions", "subscriptions-sort-recent":
			if !assertion.ForbiddenControlsAbsent {
				res.subGridNoBadgeFailed = true
			}
		}

		if !assertion.Passed {
			res.allPassed = false
		}
		res.assertions = append(res.assertions, assertion)
	}

	if sc.Teardown != nil {
		sc.Teardown()
	}
	return res
}

func runParallelWorkersAndWriteReport(outDir string, opts uiCheckOptions) error {
	// Ensure global theme/font initialization and immutable synthetic media blobs
	// complete serially before launching worker goroutines.
	ui.UseAccent("blue")
	_ = ui.TraceTheme()
	if _, err := getFixtureMediaBlobs(); err != nil {
		return err
	}

	widths := viewportWidths[:]
	if opts.width != 0 {
		if !slices.Contains(widths, opts.width) {
			return fmt.Errorf("unsupported width %d", opts.width)
		}
		widths = []int{opts.width}
	}
	workerCount := uicheckWorkerCount()
	if opts.scene != "" {
		workerCount = 1
	}
	workers := make([]*sceneWorker, workerCount)
	initErrs := make([]error, workerCount)
	var initWG sync.WaitGroup
	for i := 0; i < workerCount; i++ {
		i := i
		initWG.Add(1)
		go func() {
			defer initWG.Done()
			env, err := seedFixtures()
			if err != nil {
				initErrs[i] = err
				return
			}
			app := ui.NewApp(env.backend, player.NewNullAudioSink())
			env.seedRecentAndLive(app)
			workers[i] = &sceneWorker{env: env, app: app}
		}()
	}
	initWG.Wait()
	defer func() {
		for _, w := range workers {
			w.close()
		}
	}()
	for _, err := range initErrs {
		if err != nil {
			return err
		}
	}

	composeGuardPassed := verifyComposeGuard(workers[0].app)
	for _, w := range workers {
		w.st = newSceneTester(w.app, 1280, viewportHeight)
		w.scenes = buildAllScenes(w.env, w.app, w.st.clickAt1280)
		if opts.scene != "" {
			idx := slices.IndexFunc(w.scenes, func(s sceneSpec) bool { return s.Name == opts.scene })
			if idx < 0 {
				return fmt.Errorf("unknown scene %q", opts.scene)
			}
			w.scenes = w.scenes[idx : idx+1]
		}
	}

	sceneCount := len(workers[0].scenes)
	var heavyParallelIdx, lightParallelIdx, serialIdx []int
	for i, sc := range workers[0].scenes {
		if sc.SerialOnly {
			serialIdx = append(serialIdx, i)
			continue
		}
		if isHeavyScene(sc.Name) {
			heavyParallelIdx = append(heavyParallelIdx, i)
		} else {
			lightParallelIdx = append(lightParallelIdx, i)
		}
	}
	parallelIdx := make([]int, 0, len(heavyParallelIdx)+len(lightParallelIdx))
	parallelIdx = append(parallelIdx, heavyParallelIdx...)
	parallelIdx = append(parallelIdx, lightParallelIdx...)

	results := make([]sceneRunResult, sceneCount)
	var nextPos atomic.Int64
	var runWG sync.WaitGroup
	for _, w := range workers {
		w := w
		runWG.Add(1)
		go func() {
			defer runWG.Done()

			for {
				pos := int(nextPos.Add(1) - 1)
				if pos >= len(parallelIdx) {
					return
				}
				idx := parallelIdx[pos]
				results[idx] = w.runScene(w.scenes[idx], widths)
			}
		}()
	}
	runWG.Wait()

	// Run process-global-state scenes (floating notification ZIndex & green accent)
	// serially after all parallel workers have finished.

	for _, idx := range serialIdx {
		results[idx] = workers[0].runScene(workers[0].scenes[idx], widths)
	}

	assertions := make([]SceneAssertion, 0, sceneCount*len(widths))
	allPassed := composeGuardPassed
	siteFiltersOK := true
	siteBadgesOK := true
	subGridNoBadgeOK := true
	fiveSegFilterOK := true
	fiveSegChecked := 0
	xAccountNoLiveOK := true
	xAccountNoLiveChecked := 0
	loginXRiskOK := true
	loginXRiskChecked := 0
	playerBottomOK := true
	playerBottomChecked := 0
	xBadgePlaces := make(map[string]int, 6)

	for i := 0; i < sceneCount; i++ {
		res := results[i]
		assertions = append(assertions, res.assertions...)
		if !res.allPassed {
			allPassed = false
		}
		if res.siteFiltersFailed {
			siteFiltersOK = false
		}
		if res.siteBadgesFailed {
			siteBadgesOK = false
		}
		if res.subGridNoBadgeFailed {
			subGridNoBadgeOK = false
		}
		if res.fiveSegFailed {
			fiveSegFilterOK = false
		}
		fiveSegChecked += res.fiveSegChecked
		if res.xAccountNoLiveFailed {
			xAccountNoLiveOK = false
		}
		xAccountNoLiveChecked += res.xAccountNoLiveChecked
		if res.loginXRiskFailed {
			loginXRiskOK = false
		}
		loginXRiskChecked += res.loginXRiskChecked
		if res.playerBottomFailed {
			playerBottomOK = false
		}
		playerBottomChecked += res.playerBottomChecked
		for _, place := range res.xBadgePlaces {
			xBadgePlaces[place]++
		}
	}

	xBadgesInSixPlaces := len(xBadgePlaces) == 6
	for _, cnt := range xBadgePlaces {
		if cnt != len(widths) {
			xBadgesInSixPlaces = false
		}
	}
	fiveSegFilterOK = fiveSegFilterOK && fiveSegChecked == 3*len(widths)
	xAccountNoLiveOK = xAccountNoLiveOK && xAccountNoLiveChecked == 2*len(widths)
	loginXRiskOK = loginXRiskOK && loginXRiskChecked == len(widths)
	playerBottomOK = playerBottomOK && playerBottomChecked == 7*len(widths)

	if opts.scene == "" && (!siteFiltersOK || !siteBadgesOK || !subGridNoBadgeOK ||
		!xBadgesInSixPlaces || !fiveSegFilterOK || !xAccountNoLiveOK || !loginXRiskOK || !playerBottomOK) {
		allPassed = false
	}

	report := UICheckReport{
		GeneratedAt:                 time.Now().UTC().Format(time.RFC3339),
		HeadlessTester:              true,
		AudioMutedNullSink:          true,
		VirtualFeedCount:            5000,
		ComposeGuardPassed:          composeGuardPassed,
		SiteFiltersVerified:         siteFiltersOK,
		SiteBadgesInSixPlaces:       siteBadgesOK,
		SubscriptionGridNoSiteBadge: subGridNoBadgeOK,
		XBadgesInSixPlaces:          xBadgesInSixPlaces,
		FiveSegmentFilterNoOverflow: fiveSegFilterOK,
		XAccountRowNoLiveNoRecord:   xAccountNoLiveOK,
		LoginXRiskDisclosureShown:   loginXRiskOK,
		PlayerControlsBottomBarOK:   playerBottomOK,
		Assertions:                  assertions,
		Passed:                      allPassed,
	}

	// Single-scene results do not claim suite-wide coverage.
	var output any = report
	if opts.scene != "" {
		output = map[string]any{"scene": opts.scene, "passed": allPassed, "assertions": assertions, "composeGuardPassed": composeGuardPassed}
	}
	rawJSON, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return err
	}
	if err := storage.WriteFileAtomic(filepath.Join(outDir, "assertions.json"), rawJSON, 0o644); err != nil {
		return err
	}
	if !allPassed {
		for _, a := range assertions {
			if !a.Passed {
				return fmt.Errorf("%s at %ddp: missing %v %v, forbidden %v %v, layout %v (see assertions.json)", a.Scene, a.Width, a.MissingLabels, a.MissingTexts, a.ForbiddenFound, a.ForbiddenTextsFound, a.LayoutIssues)
			}
		}
		return fmt.Errorf("cross-scene UI assertions failed (see assertions.json)")
	}
	fmt.Printf("uicheck: verified %d layouts in %s (all passed)\n", len(assertions), outDir)
	return nil
}
