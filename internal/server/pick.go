package server

// pick.go 「全渠道自动挡」（auto/auto）的候选构造与模型挑选。
//
// 定位：把「在哪个渠道、用哪个模型、用哪个账号」这三件事，收敛成
// 一次跨渠道挑选 —— 渠道维度沿用既有挑号策略（临期/积分/负载均衡），
// 渠道内模型按「官方 auto > 低费率」的优先级选定。
//
// 与既有「渠道/模型名」直选的关系：
//   - 直选：用户显式指定渠道与模型，handler 按 model 过滤冷却账号后挑号；
//   - 自动挡：用户只说「给我挑一个」，handler 先按本文件的逻辑锁定
//     (渠道, 模型, 账号)，之后走与直选完全一致的发送/记账路径。

import (
	"encoding/json"
	"strings"
	"time"

	"workbuddy-api/internal/auth"
	"workbuddy-api/internal/pool"
	"workbuddy-api/internal/provider"
)

// GlobalAutoModel 全渠道自动挡的保留模型名。带渠道前缀的写法（wbapiauto/auto）
// 是合法「渠道/模型」形态，故可直接穿过 runtimeForModel 的拆分校验。
// 渠道段用 wbapiauto 而非 auto：客户端模型下拉里「auto」极易与各渠道的
// 官方 auto 模型混淆（workbuddy/auto、qodercn/auto），wbapiauto 一眼可辨。
const GlobalAutoModel = "wbapiauto/auto"

// autoChannel / autoModelName 是 GlobalAutoModel 拆开后的两段；
// legacyAutoChannel 是改名前（auto/auto）的旧渠道段，仅作兼容别名。
const (
	autoChannel       = "wbapiauto"
	autoModelName     = "auto"
	legacyAutoChannel = "auto"
)

// isGlobalAuto 判定模型名是否命中全渠道自动挡。
//
// 接受 wbapiauto/auto 与旧名 auto/auto（后者为升级兼容，避免已有客户端配置
// 升级即报错）。裸名 "auto" 不在内：它在 Router 层会被 default_channel
// （通常 workbuddy）解析成 workbuddy/auto，是既有直选行为，不应被自动挡截胡
// —— 否则用户配置「默认渠道 workbuddy」后填 auto 会静默走错路由。
func isGlobalAuto(model string) bool {
	m := strings.ToLower(strings.TrimSpace(model))
	i := strings.IndexByte(m, '/')
	if i <= 0 {
		return false
	}
	return m[i+1:] == autoModelName &&
		(m[:i] == autoChannel || m[:i] == legacyAutoChannel)
}

// autoCandidate 一次全渠道挑选的结果：锁定渠道、模型与账号。
type autoCandidate struct {
	rt    *Runtime
	model string // 渠道内裸模型名（不带渠道前缀）
	acct  *auth.Auth
	// officialAuto 标记选中的是该渠道的官方 auto 调度模型（workbuddy/auto）。
	// 仅用于日志/统计可观测，不改变发送行为。
	officialAuto bool
}

// autoRank 渠道内模型的挑选优先级（数值小者优先）。
//
//   - 0：官方 auto 调度模型（workbuddy/auto、qodercn/auto）——
//     上游自己做多模型路由，能力覆盖最全，是「全渠道自动挡」的最佳载体；
//   - 1：有显式低费率的具名对话模型 —— 按费率升序作为降级梯队；
//   - 2：无定价信息的具名模型 —— 兜底，仅在以上两档都缺位时启用。
func autoRank(modelID string, rate float64, explicit bool) (tier int) {
	if strings.EqualFold(modelID, autoModelName) {
		return 0
	}
	if explicit {
		return 1
	}
	return 2
}

// pickAutoModel 在给定渠道的模型目录里挑出全渠道自动挡应使用的模型。
//
// 排序键：(tier, rate, id)。同 tier 内按费率升序，无费率信息（explicit=false）
// 的按 0 参与但天然落在 tier 2；同费率按 id 字典序保证结果稳定（不随目录
// 返回顺序漂移）。
//
// excluded 为「该渠道内已被排除的模型名」集合（通常来自模型级冷却），
// 命中者直接跳过。返回空串表示该渠道当前无可选模型。
func pickAutoModel(infos []provider.ModelInfo, rateOf func(id string) (float64, bool), excluded map[string]bool) string {
	type scored struct {
		id   string
		tier int
		rate float64
	}
	best := ""
	var bs scored
	for _, mi := range infos {
		id := mi.ID
		if id == "" || excluded[id] {
			continue
		}
		rate, explicit := rateOf(id)
		tier := autoRank(id, rate, explicit)
		// tier 1 才比较费率；tier 0/2 的 rate 不参与排序（官方 auto 无显式费率，
		// tier 2 费率未知），统一置 0 让 id 决定次序。
		sortRate := rate
		if tier != 1 {
			sortRate = 0
		}
		cur := scored{id: id, tier: tier, rate: sortRate}
		if best == "" || cur.tier < bs.tier ||
			(cur.tier == bs.tier && cur.rate < bs.rate) ||
			(cur.tier == bs.tier && cur.rate == bs.rate && cur.id < bs.id) {
			best, bs = id, cur
		}
	}
	return best
}

// requestNeeds 从 chat 请求体提取能力需求：是否含图像输入、是否含工具调用。
//
// 只解析到「需不需要」这一层，不校验具体内容 —— 能力过滤是粗筛，
// 目的是避免把多模态/工具请求发给纯文本模型造成无谓失败。
func requestNeeds(body []byte) (needImages, needTools bool) {
	var peek struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Tools      json.RawMessage `json:"tools"`
		ToolChoice json.RawMessage `json:"tool_choice"`
	}
	if json.Unmarshal(body, &peek) != nil {
		return false, false
	}
	if len(peek.Tools) > 0 && string(peek.Tools) != "null" && string(peek.Tools) != "[]" {
		needTools = true
	}
	if tc := strings.TrimSpace(string(peek.ToolChoice)); tc != "" && tc != "null" && tc != `"none"` {
		needTools = true
	}
	for _, m := range peek.Messages {
		c := strings.TrimSpace(string(m.Content))
		// OpenAI 多模态形态：content 为数组，元素 {"type":"image_url"|"input_image",...}
		if strings.HasPrefix(c, "[") && (strings.Contains(c, `"image_url"`) || strings.Contains(c, `"input_image"`)) {
			needImages = true
			break
		}
	}
	return needImages, needTools
}

// pickGlobalAuto 跨渠道挑选：先按挑号策略选出最健康账号，再定渠道内模型。
//
// 流程：
//  1. 遍历所有已配账号的渠道，用渠道自身 Pool.Pick() 拿到该渠道「当前最优账号」
//     （策略见 pool/strategy.go：临期/积分/负载均衡，与直选完全一致）；
//  2. 在该渠道的模型目录里，按请求能力需求过滤后，用 pickAutoModel 选模型；
//  3. 多渠道同时可用时，按 compareAuto 排序 —— **策略语义优先**（临期/积分，
//     与 Pool.Pick 同键），官方 auto 只是次级键。历史上曾按 (official, 渠道名字典序)
//     排序，"qodercn" 恒排在 "workbuddy" 前，导致策略完全失效、请求永远落在
//     字典序最靠前的官方-auto 渠道 —— 这是已修复的缺陷，勿回退。
//
// 返回 nil 表示当前无任何渠道可用（全部冷却/无账号/无合规模型）。
func (h *Handler) pickGlobalAuto(body []byte) *autoCandidate {
	needImages, needTools := requestNeeds(body)

	var best *autoScore
	for _, k := range h.runtimeKinds() {
		rt := h.cfg.Runtimes[k]
		if rt.Pool == nil || len(rt.Pool.List()) == 0 {
			continue
		}
		acct := rt.Pool.Pick()
		if acct == nil {
			continue
		}
		infos := h.fetchRuntimeModels(rt)
		if len(infos) == 0 {
			infos = rt.StaticModels
		}
		if len(infos) == 0 {
			continue
		}
		// 能力过滤：只在「目录明确声明不支持」时剔除；声明缺失（false=未知）保留，
		// 避免动态目录未带能力字段的渠道被整体误杀（见 provider.ModelInfo 注释）。
		filtered := infos[:0:0]
		for _, mi := range infos {
			if needImages && !mi.SupportsImages && hasAnyImageModel(infos) {
				continue
			}
			if needTools && !mi.SupportsTools && hasAnyToolModel(infos) {
				continue
			}
			filtered = append(filtered, mi)
		}
		if len(filtered) == 0 {
			continue
		}
		kind := k // 闭包捕获
		rateOf := func(id string) (float64, bool) {
			if h.cfg.ModelRate == nil {
				return 0, false
			}
			return h.cfg.ModelRate(kind, id)
		}
		model := pickAutoModel(filtered, rateOf, nil)
		if model == "" {
			continue
		}
		rate, _ := rateOf(model)
		exp, cred, expAt, _ := rt.Pool.Metrics(acct.UID)
		cur := &autoScore{
			cand:       &autoCandidate{rt: rt, model: model, acct: acct, officialAuto: strings.EqualFold(model, autoModelName)},
			expiring:   exp,
			credits:    cred,
			expiringAt: expAt,
			rate:       rate,
			chName:     k.String(),
		}
		if best == nil || compareAuto(cur, best) {
			best = cur
		}
	}
	if best == nil {
		return nil
	}
	return best.cand
}

// autoScore 全渠道候选的完整排序键。策略指标（expiringAt/expiring/credits）与
// pool.Pick 的内部比较键同源（Pool.Metrics），官方 auto 与费率是策略同分时的次级键。
type autoScore struct {
	cand       *autoCandidate
	expiring   int64     // 临期额度（策略第二键）
	credits    int64     // 可消耗余额（策略第三键）
	expiringAt time.Time // 临期额度最早到期时刻（策略第一键，零值视为最晚）
	rate       float64
	chName     string
}

// compareAuto 报告 cur 是否应排在 best 之前。排序键（按序）：
//
//  1. 策略指标：expire 策略按 最早到期日升序（零值最晚）→ 临期额度降序 → 余额降序，
//     与 pool.pickExpireLocked/entryBetter 同键——2026-11-20 起第一键从「额度多者优先」
//     改为「到期日最早者优先」；credits / roundrobin 策略按 余额降序（roundrobin 的
//     池内游标无法跨渠道轮转，按余额近似）；
//  2. 官方 auto 优先（策略同分时，能力覆盖最全的载体先出）；
//  3. 费率升序 → 渠道名字典序（保证结果稳定）。
func compareAuto(cur, best *autoScore) bool {
	strategy := pool.StrategyExpire
	if p := best.cand.rt.Pool; p != nil {
		strategy = p.GetStrategy()
	}
	if strategy == pool.StrategyExpire {
		if cur.expiringAt.IsZero() != best.expiringAt.IsZero() {
			// 一方有真实到期日：有者在前（零值视为最晚，与 entryBetter 同口径）
			return best.expiringAt.IsZero()
		}
		if !cur.expiringAt.IsZero() && !cur.expiringAt.Equal(best.expiringAt) {
			return cur.expiringAt.Before(best.expiringAt)
		}
		if cur.expiring != best.expiring {
			return cur.expiring > best.expiring
		}
	}
	if cur.credits != best.credits {
		return cur.credits > best.credits
	}
	if cur.cand.officialAuto != best.cand.officialAuto {
		return cur.cand.officialAuto
	}
	if cur.rate != best.rate {
		return cur.rate < best.rate
	}
	return cur.chName < best.chName
}

// hasAnyImageModel / hasAnyToolModel 报告目录里是否存在「明确声明」
// 对应能力的模型。用于区分「全都不支持」（此时不过滤，交由上游报错）
// 与「部分支持」（此时只保留支持者）。
func hasAnyImageModel(infos []provider.ModelInfo) bool {
	for _, mi := range infos {
		if mi.SupportsImages {
			return true
		}
	}
	return false
}

func hasAnyToolModel(infos []provider.ModelInfo) bool {
	for _, mi := range infos {
		if mi.SupportsTools {
			return true
		}
	}
	return false
}
