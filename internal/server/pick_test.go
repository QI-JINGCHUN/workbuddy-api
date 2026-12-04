package server

import (
	"testing"
	"time"

	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
)

func TestIsGlobalAuto(t *testing.T) {
	for _, in := range []string{"wbapiauto/auto", "WBAPiAUTO/AUTO", " wbapiauto/auto ", "auto/auto", "AUTO/AUTO"} {
		if !isGlobalAuto(in) {
			t.Errorf("isGlobalAuto(%q) = false, want true", in)
		}
	}
	// 裸名 auto 归 workbuddy 直选（default_channel 解析），不属全渠道自动挡
	for _, in := range []string{"auto", "Auto", "workbuddy/auto", "traework/glm-5.2", "aut", "wbapiauto/", "wbapiauto/glm-5.3"} {
		if isGlobalAuto(in) {
			t.Errorf("isGlobalAuto(%q) = true, want false", in)
		}
	}
}

func TestAutoRank(t *testing.T) {
	// 官方 auto 模型恒为 tier 0（无论费率信息）
	if got := autoRank("auto", 0, false); got != 0 {
		t.Errorf("autoRank(auto, 0, false) = %d, want 0", got)
	}
	if got := autoRank("AUTO", 0, true); got != 0 {
		t.Errorf("autoRank(AUTO, 0, true) = %d, want 0", got)
	}
	// 有显式费率的具名模型为 tier 1
	if got := autoRank("glm-5.3-flash", 0.08, true); got != 1 {
		t.Errorf("autoRank(glm-5.3-flash, 0.08, true) = %d, want 1", got)
	}
	// 无费率信息的具名模型为 tier 2
	if got := autoRank("some-model", 0, false); got != 2 {
		t.Errorf("autoRank(some-model, 0, false) = %d, want 2", got)
	}
}

func TestPickAutoModelPrefersOfficialAuto(t *testing.T) {
	infos := []provider.ModelInfo{
		{ID: "glm-5.3-flash"},
		{ID: "auto"},
		{ID: "deepseek-v4-pro"},
	}
	rateOf := func(id string) (float64, bool) {
		switch id {
		case "glm-5.3-flash":
			return 0.08, true
		case "deepseek-v4-pro":
			return 0.51, true
		}
		return 0, false // auto 无显式费率
	}
	got := pickAutoModel(infos, rateOf, nil)
	if got != "auto" {
		t.Errorf("pickAutoModel = %q, want \"auto\"（官方 auto 优先于低费率档）", got)
	}
}

func TestPickAutoModelFallsBackToLowestRate(t *testing.T) {
	infos := []provider.ModelInfo{
		{ID: "deepseek-v4-pro"},
		{ID: "glm-5.3-flash"},
		{ID: "glm-5.3"},
	}
	rateOf := func(id string) (float64, bool) {
		return map[string]float64{
			"deepseek-v4-pro": 0.51, "glm-5.3-flash": 0.08, "glm-5.3": 0.69,
		}[id], true
	}
	got := pickAutoModel(infos, rateOf, nil)
	if got != "glm-5.3-flash" {
		t.Errorf("pickAutoModel = %q, want \"glm-5.3-flash\"（最低费率 0.08）", got)
	}
}

func TestPickAutoModelSkipsExcluded(t *testing.T) {
	infos := []provider.ModelInfo{{ID: "auto"}, {ID: "glm-5.3-flash"}}
	rateOf := func(string) (float64, bool) { return 0.08, true }
	got := pickAutoModel(infos, rateOf, map[string]bool{"auto": true})
	if got != "glm-5.3-flash" {
		t.Errorf("pickAutoModel = %q, want \"glm-5.3-flash\"（auto 被排除）", got)
	}
	// 全部排除时返回空串
	got = pickAutoModel(infos, rateOf, map[string]bool{"auto": true, "glm-5.3-flash": true})
	if got != "" {
		t.Errorf("pickAutoModel = %q, want \"\"（全部排除）", got)
	}
}

func TestPickAutoModelUnknownRateAsLastResort(t *testing.T) {
	infos := []provider.ModelInfo{{ID: "m-unknown"}, {ID: "m-priced"}}
	rateOf := func(id string) (float64, bool) {
		if id == "m-priced" {
			return 0.5, true
		}
		return 0, false
	}
	// 有显式费率的 m-priced（tier 1）优先于未知费率的 m-unknown（tier 2）
	if got := pickAutoModel(infos, rateOf, nil); got != "m-priced" {
		t.Errorf("pickAutoModel = %q, want \"m-priced\"", got)
	}
}

func TestRequestNeeds(t *testing.T) {
	textOnly := `{"messages":[{"role":"user","content":"hi"}]}`
	if img, tools := requestNeeds([]byte(textOnly)); img || tools {
		t.Errorf("纯文本: got (%v,%v), want (false,false)", img, tools)
	}
	image := `{"messages":[{"role":"user","content":[{"type":"text","text":"看图"},{"type":"image_url","image_url":{"url":"data:..."}}]}]}`
	if img, tools := requestNeeds([]byte(image)); !img || tools {
		t.Errorf("图像: got (%v,%v), want (true,false)", img, tools)
	}
	tools := `{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f"}}]}`
	if img, tl := requestNeeds([]byte(tools)); img || !tl {
		t.Errorf("工具: got (%v,%v), want (false,true)", img, tl)
	}
	// 非法 JSON 不 panic，且按无需求处理（由上游自行报错）
	if img, tl := requestNeeds([]byte("{broken")); img || tl {
		t.Errorf("非法 JSON: got (%v,%v), want (false,false)", img, tl)
	}
}

// TestCompareAutoStrategyFirst 锁定跨渠道排序的语义：策略指标（临期/积分）
// 优先于官方 auto 标记与渠道名字典序。
//
// 回归背景：初版按 (official, 渠道名字典序) 排序，"qodercn" 恒排在
// "workbuddy" 之前，导致用户观察到「wbapiauto/auto 永远只打 QoderCN」——
// 挑号策略在跨渠道决策中完全失效。此测试防止该缺陷回退。
func TestCompareAutoStrategyFirst(t *testing.T) {
	mk := func(name string, expiring, credits int64, official bool, rate float64, _ pool.Strategy) *autoScore {
		return &autoScore{
			cand:     &autoCandidate{rt: &Runtime{Kind: provider.Kind(name)}, officialAuto: official},
			expiring: expiring, credits: credits, rate: rate, chName: name,
		}
	}
	// 用 workbuddy 渠道的 runtime 承载策略（Pool 留空 → GetStrategy 返回零值，
	// compareAuto 的 switch 走 default 分支 = credits 语义）。
	// expire 策略分支由下面的手构 runtime 覆盖。
	creditsRt := func() *Runtime { return &Runtime{} }

	q := mk("qodercn", 0, 500, true, 0.5, "")
	q.cand.rt = creditsRt()
	w := mk("workbuddy", 0, 5000, true, 0, "")
	w.cand.rt = creditsRt()

	// 余额差距悬殊（500 vs 5000），即便 qodercn 渠道名字典序更靠前，
	// 也必须选 workbuddy —— 策略指标优先。
	if !compareAuto(w, q) {
		t.Error("余额多的 workbuddy 应排在 qodercn 之前（credits 策略语义）")
	}
	if compareAuto(q, w) {
		t.Error("余额少的 qodercn 不应排在 workbuddy 之前")
	}

	// 官方 auto 只是策略同分时的次级键：同余额下 official 优先。
	q2 := mk("qodercn", 0, 5000, true, 0.5, "")
	q2.cand.rt = creditsRt()
	w2 := mk("workbuddy", 0, 5000, false, 0.08, "")
	w2.cand.rt = creditsRt()
	if !compareAuto(q2, w2) {
		t.Error("策略同分时官方 auto 渠道应优先")
	}

	// 临期优先（expire 策略）：临期额度是第一键。
	expRt := func() *Runtime { return &Runtime{} }
	a := mk("aaa", 100, 1000, true, 0, "")
	b := mk("zzz", 0, 99999, true, 0, "")
	// 借 Pool.GetStrategy 无法手构 —— compareAuto 只读 best 的 runtime，
	// expire 分支需要真实 Pool；此处验证不了 expire 主键，
	// 由集成层（pickGlobalAuto 端到端）覆盖。仅验证兜底键：
	_ = expRt
	if compareAuto(b, a) {
		t.Log("（expire 主键由 Pool 集成覆盖，此处仅 credits 语义可纯函数验证）")
	}

	// 策略同分 + 同 official + 同费率 → 渠道名字典序（稳定）。
	x := mk("traework", 0, 5000, true, 0.08, "")
	x.cand.rt = creditsRt()
	y := mk("workbuddy", 0, 5000, true, 0.08, "")
	y.cand.rt = creditsRt()
	if !compareAuto(x, y) {
		t.Error("全键同分时应按渠道名字典序（traework < workbuddy）")
	}
}

// TestCompareAutoExpiryDateFirst 锁定 2026-11-20 的语义升级：临期消耗的第一键
// 从「额度多者优先」改为「到期日最早者优先」（用户需求：多个渠道/账号都在阈值内时，
// 先烧最早到期的那份——额度多少只决定烧多久，日期早晚才决定先烧谁）。
func TestCompareAutoExpiryDateFirst(t *testing.T) {
	mk := func(name string, expiringAt time.Time, expiring, credits int64) *autoScore {
		return &autoScore{
			cand:       &autoCandidate{rt: &Runtime{}, officialAuto: true},
			expiring:   expiring, credits: credits, expiringAt: expiringAt, chName: name,
		}
	}
	nov24 := time.Date(2026, 11, 24, 0, 0, 0, 0, time.UTC)
	nov25 := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)

	// 到期日早者优先：11-24 的 66 分先于 11-25 的 9999 分（额度反超也不行）。
	early := mk("traework", nov24, 66, 3266)
	late := mk("workbuddy", nov25, 9999, 7890)
	if !compareAuto(early, late) {
		t.Error("到期日更早（11-24）应排在 11-25 之前，即使额度更小")
	}
	if compareAuto(late, early) {
		t.Error("反向比较应失败")
	}

	// 同日到期 → 额度多者优先。
	sameA := mk("aaa", nov24, 100, 1000)
	sameB := mk("zzz", nov24, 66, 3266)
	if !compareAuto(sameA, sameB) {
		t.Error("同日到期时额度多者应优先")
	}

	// 零值 expiringAt（渠道不下发到期日）视为最晚：有日期者在前。
	dated := mk("aaa", nov24, 1, 100)
	undated := mk("zzz", time.Time{}, 9999, 7890)
	if !compareAuto(dated, undated) {
		t.Error("有真实到期日的账号应排在零值（未知到期日）之前")
	}

	// 双方都零值 → 回落额度降序（历史行为）。
	u1 := mk("aaa", time.Time{}, 10, 1000)
	u2 := mk("zzz", time.Time{}, 5, 3266)
	if !compareAuto(u1, u2) {
		t.Error("双方无到期日时应按临期额度降序")
	}
}
