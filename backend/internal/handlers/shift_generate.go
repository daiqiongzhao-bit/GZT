package handlers

import (
	"fmt"
	"sort"
	"time"

	"shiftworkbench/internal/models"
)

// ============ 整月自动排班生成器 ============
//
// 算法总览（严格按约束强度分阶段，前者为后者的硬前提）：
//
//   阶段0  可行性预检：倒班人数 ÷ 班次数 ≥ 每班最少人数，否则直接报错
//   阶段1  铺硬约束：固定班次人员、已锁定需求（休假/上班）、特殊工作日
//   阶段2  排休息：按月出勤目标确定每人应休天数 → 按连续休上限切段铺开
//          （先排休息再填空班次，避免"排完班次找不到连续空档休息"）
//   阶段3  填班次：逐日填补，优先满足每班最少人数，规避连续上班上限
//   阶段4  软约束优化：休假前早班 / 休假后晚班，能改则改
//   阶段5  收尾：enforceLocks 再校验一次，确保没有任何锁定需求被覆盖
//
// 关于【固定班次人员不占用每班最少人数】：
//   阶段3 只把倒班人员计入每班人数；固定班次人员单独排（阶段1），
//   二者互不干扰。校验引擎（规则7）同样只统计倒班人员，
//   因此固定班次人员的存在既不会帮忙凑数，也不会因此产生误报。

// GenResult 生成结果
type GenResult struct {
	Plan       map[string]map[string]string `json:"plan"`
	Violations []Violation                  `json:"violations"`
	Notes      []string                     `json:"notes"`
	Warnings   []string                     `json:"warnings"`
}

// feasible 可行性预检：倒班人数能否满足每班最少人数。
// 固定班次人员不计入可用人力（按业务约定不占用名额）。
func (pi *PlanInfo) feasible() error {
	if pi.Rule.MinPerShift <= 0 {
		return nil
	}
	rotating := 0
	for _, p := range pi.People {
		if !p.IsFixed() {
			rotating++
		}
	}
	// 特殊工作日全员上班，但固定班次人员仍不计入倒班班次人数
	need := pi.Rule.MinPerShift * len(pi.Shifts)
	if rotating < need {
		return fmt.Errorf(
			"当前部门倒班人员 %d 人，%d 个班次每班至少 %d 人需 %d 人，人手不足；"+
				"请增加倒班人员、减少班次或调低每班最少人数（固定班次人员不计入该名额）",
			rotating, len(pi.Shifts), pi.Rule.MinPerShift, need)
	}
	return nil
}

// onLeaveOn 某人某天是否处于「已锁定的休假需求」覆盖范围内（产假/婚假等）。
// 这些天在阶段1b 已被标为休息，自然不计入「每班最少人数」名额。
func (pi *PlanInfo) onLeaveOn(userID uint, day time.Time) bool {
	for _, r := range pi.ReqByUser[userID] {
		if r.Type != models.PrefTypeRest || r.Status != models.PrefStatusLocked {
			continue
		}
		if requestCovers(r, day) {
			return true
		}
	}
	return false
}

// leaveDaysInMonth 统计某人本月因已锁定休假需求（产假/婚假等）而休息的天数。
func (pi *PlanInfo) leaveDaysInMonth(userID uint) int {
	c := 0
	for _, d := range daysInRange(pi.First, pi.Last) {
		if pi.onLeaveOn(userID, d) {
			c++
		}
	}
	return c
}

// GeneratePlan 生成整月排班计划。
func (pi *PlanInfo) GeneratePlan() (*GenResult, error) {
	if len(pi.People) == 0 {
		return nil, fmt.Errorf("该部门没有可排班人员（已排除冻结与休假中人员）")
	}
	if len(pi.Shifts) == 0 {
		return nil, fmt.Errorf("该部门没有可排班次，请先在「班次设置」中配置")
	}
	if err := pi.feasible(); err != nil {
		return nil, err
	}

	res := &GenResult{Plan: map[string]map[string]string{}}
	plan := res.Plan
	days := daysInRange(pi.First, pi.Last)
	// forcedWork: 特殊工作日要求上班的名单（date → []姓名），阶段2 不得将其排为休息
	forcedWork := map[string][]string{}
	// forcedRest: 特殊休息日要求休息的名单（date → []姓名），最终强制阶段必为休息
	forcedRest := map[string][]string{}

	// 分类人员
	var fixed, rotating []PlanPerson
	for _, p := range pi.People {
		if p.IsFixed() {
			fixed = append(fixed, p)
		} else {
			rotating = append(rotating, p)
		}
	}

	// —— 阶段1a：固定班次人员（规则1）——
	// 固定日上固定班次，非固定日休息。不参与轮转，不占用人数名额。
	for _, p := range fixed {
		for _, d := range days {
			k := dateKey(d)
			if p.fixedOn(d) {
				setPlan(plan, k, p.Name, p.FixedShift)
			} else {
				setPlan(plan, k, p.Name, RestShift)
			}
		}
	}

	// —— 阶段1b：已锁定需求（规则4）——
	// 休假锁定 → 当天休息（后续阶段不得覆盖）
	for _, p := range rotating {
		for _, r := range pi.ReqByUser[p.UserID] {
			if r.Status != models.PrefStatusLocked || r.Type != models.PrefTypeRest {
				continue
			}
			for _, d := range days {
				if requestCovers(r, d) {
					setPlan(plan, dateKey(d), p.Name, RestShift)
				}
			}
		}
	}

	// —— 阶段1c：特殊工作日（规则6）——
	// 全员上班：把当天处于休息的倒班人员记入「已定待排班」集合。
	// 用独立集合而非空串占位，避免与阶段2 的"未定"状态混淆。
	for _, p := range rotating {
		for _, d := range days {
			if !pi.isSpecialWorkDay(d) {
				continue
			}
			k := dateKey(d)
			lockedRest := false
			for _, r := range pi.ReqByUser[p.UserID] {
				if r.Status == models.PrefStatusLocked && r.Type == models.PrefTypeRest && requestCovers(r, d) {
					lockedRest = true
					break
				}
			}
			if lockedRest {
				continue // 员工已锁定休假，需求优先
			}
			if isRestShift(lookPlan(plan, k, p.Name)) {
				forcedWork[k] = append(forcedWork[k], p.Name)
				res.Notes = append(res.Notes,
					fmt.Sprintf("%s 为特殊工作日（%s），%s 已自动安排上班", k, pi.Special[k], p.Name))
			}
		}
	}

	// —— 阶段1c'：特殊休息日（全员休息）——
	// 全员休息：把当天人员保持休息；若员工有锁定上班需求覆盖该日，视为冲突生成 Warning，
	// 但仍以「全员休息」为准。固定/倒班人员一视同仁。
	for _, p := range pi.People {
		for _, d := range days {
			if !pi.isSpecialRestDay(d) {
				continue
			}
			k := dateKey(d)
			lockedWork := false
			for _, r := range pi.ReqByUser[p.UserID] {
				if r.Status == models.PrefStatusLocked && r.Type == models.PrefTypeWork && requestCovers(r, d) {
					lockedWork = true
					break
				}
			}
			if lockedWork {
				res.Warnings = append(res.Warnings, fmt.Sprintf(
					"%s 为特殊休息日（%s），但 %s 已锁定上班需求，已按全员休息处理（请人工复核）", k, pi.Rest[k], p.Name))
			}
			forcedRest[k] = append(forcedRest[k], p.Name)
			if !isRestShift(lookPlan(plan, k, p.Name)) {
				setPlan(plan, k, p.Name, RestShift)
				res.Notes = append(res.Notes, fmt.Sprintf(
					"%s 为特殊休息日（%s），%s 已自动安排休息", k, pi.Rest[k], p.Name))
			}
		}
	}

	// —— 阶段2：排休息（规则2 + 规则3）——
	// 普通人员沿用「月出勤目标」的全局口径（保证与既有行为/测试一致）；
	// 产假、婚假等休假人员单独处理：其休假天数不计入出勤目标、也不占用
	// 「每班最少人数」名额，并额外保留正常休息以打断连续上班。
	totalDays := len(days)
	maxWork := pi.Rule.MaxWorkStreak
	if maxWork <= 0 {
		maxWork = 6
	}

	// 全局出勤目标与「供给下限」抬升（沿用既有逻辑）：倒班人数不足以撑起
	// 每天每班最少人数时，把出勤天数自动抬到刚好够用的下限。
	targetWork := pi.Rule.MonthWorkDays
	if targetWork > totalDays {
		targetWork = totalDays
	}
	if len(rotating) > 0 && len(pi.Shifts) > 0 && pi.Rule.MinPerShift > 0 {
		perDay := pi.Rule.MinPerShift * len(pi.Shifts)
		minWork := (totalDays*perDay + len(rotating) - 1) / len(rotating)
		if minWork > totalDays {
			minWork = totalDays
		}
		if targetWork < minWork {
			res.Warnings = append(res.Warnings, fmt.Sprintf(
				"本月 %d 天、倒班 %d 人，每天需 %d 人上班（%d 个班次 × 每班最少 %d 人），"+
					"共需 %d 人日；按当前「月出勤 %d 天」只有 %d 人日，无法排开。"+
					"已自动将出勤天数上调为 %d 天。",
				totalDays, len(rotating), perDay, len(pi.Shifts), pi.Rule.MinPerShift,
				totalDays*perDay, targetWork, targetWork*len(rotating), minWork))
			targetWork = minWork
		}
	}
	targetRest := totalDays - targetWork
	if targetRest < 0 {
		targetRest = 0
	}

	// 逐日可用倒班人数（扣除当天休假者），用于判断每班最少人数是否可满足。
	// 只要「最闲的一天」都凑得齐每班最少人数，整月就不会出现硬违规；
	// 否则提前报错，而不是硬排出一份必然违规的班表。
	if len(rotating) > 0 && len(pi.Shifts) > 0 && pi.Rule.MinPerShift > 0 {
		perDay := pi.Rule.MinPerShift * len(pi.Shifts)
		minAvail := len(rotating)
		for _, d := range days {
			avail := 0
			for _, p := range rotating {
				if !pi.onLeaveOn(p.UserID, d) {
					avail++
				}
			}
			if avail < minAvail {
				minAvail = avail
			}
		}
		if minAvail < perDay {
			return nil, fmt.Errorf(
				"本月最闲的一天也仅有 %d 名倒班人员在岗（已扣除产假/婚假等休假者），"+
					"无法满足每班最少 %d 人 × %d 个班次 = %d 人；请增加人员、减少班次或调低每班最少人数",
				minAvail, pi.Rule.MinPerShift, len(pi.Shifts), perDay)
		}
	}

	// 每日休息人数计数器（跨人员共享）。
	//
	// 为什么需要：仅靠相位错峰，不同人的休息段仍可能压在同一天，
	// 该天在岗人数骤降 → 触发每班最少人数违规。
	// 这里维护「当天已安排多少人休息」，后续人员选休息段位置时
	// 优先挑当天休息人数最少的位置，从而压平在岗人数曲线。
	restPerDay := map[string]int{}

	// 回填「已确定的休息」（含阶段1b 锁定的产假/婚假等休假需求）：
	// 若不回填，普通轮休会误以为这些天无人休息，从而堆到休假日上，
	// 造成某天在岗倒班人数骤降、跌破每班最少人数。
	for _, p := range rotating {
		for _, d := range days {
			if isRestShift(lookPlan(plan, dateKey(d), p.Name)) {
				restPerDay[dateKey(d)]++
			}
		}
	}

	// 逐人铺休息：普通人员用全局 targetRest；休假人员按自身「可用天数」折算，
	// 并额外保留休息以打断连续上班（否则休完产假回来会连上 20 天）。
	for ri, p := range rotating {
		restTarget := targetRest
		leaveDays := pi.leaveDaysInMonth(p.UserID)
		if leaveDays > 0 {
			avail := totalDays - leaveDays
			if avail < 0 {
				avail = 0
			}
			// 出勤目标上限：不超过可用天数；但也要留足休息以打断连续上班。
			// 最少需要的休息日 = ceil(目标出勤 / 连续上班上限) - 1。
			workTarget := pi.Rule.MonthWorkDays
			if workTarget > avail {
				workTarget = avail
			}
			if workTarget > maxWork {
				minRest := (workTarget+maxWork-1)/maxWork - 1
				if workTarget > avail-minRest {
					workTarget = avail - minRest
				}
			}
			if workTarget < 0 {
				workTarget = 0
			}
			// 该人本月总休息目标 = 休假天数 + 可用天数内的正常休息。
			// assignRestDays 会在已标好的休假日之外再补 (restTarget - leaveDays) 天。
			restTarget = leaveDays + (avail - workTarget)
			if restTarget < 0 {
				restTarget = 0
			}
		}
		pi.assignRestDays(plan, p, days, restTarget, forcedWork, restPerDay, ri, len(rotating))
	}

	// —— 阶段2a：强制满足「最高连续上班天数」（规则2b，硬约束）——
	// 在 repairMinPerShift（规则7）之前执行：把每人休息均匀铺开，保证任意
	// 连续上班段 ≤ maxWork；总休息天数守恒，月出勤目标（规则3）不受影响。
	pi.enforceWorkStreak(plan, rotating, days, maxWork)

	// —— 阶段2a：法定节假日仅作展示/提示，不进入生成逻辑 ——
	// 用户硬约束：节假日联动只在班表/排班「体现」（前端标记 + 校验器建议），
	// 绝不强制员工必休或必上。故此处不改动 plan，节假日信息由 PlanInfo 携带。

	// —— 阶段2b：每班最少人数兜底修复 ——
	// 若某些天因「产假/婚假等休假叠加普通轮休」导致在岗倒班人数跌破每班最少人数，
	// 在不搬动已锁定需求、且遵守连续上班/休息上限的前提下，
	// 把「过剩日」某人的休息挪到「紧缺日」，压平在岗曲线。
	// 仅在确实存在紧缺日时动手；均摊良好的班表（如规模测试中的完美均衡）每天休息人数
	// 恰好等于上限、从不超过，故不会被改动 —— 零副作用。
	// 每人总休息天数不变（从一天移到另一天），月出勤目标（如 22 天）不受影响。
	pi.repairMinPerShift(plan, rotating, days)

	// —— 阶段3：填班次（规则7 每班最少人数，仅统计倒班人员）——
	if err := pi.fillShifts(plan, rotating, days, res); err != nil {
		return nil, err
	}

	// 压平每日早/中班比例（修月初月末残块导致的 1:3 失衡）
	pi.balanceDailyShiftMix(plan, rotating, days)

	// —— 阶段4：软约束优化（规则5）——
	pi.applyAdjacencyRules(plan, rotating, days, res)

	// 再压一次：applyAdjacencyRules 为满足「休假前后班次」会搬动个别格子，
	// 可能把刚压平的人数又推歪（实测 20 人 12-05 被改回「早5 中7」）。
	// 人数不足是 error 级、休假前后班次是 warn 级，所以以人数优先再修一轮。
	pi.balanceDailyShiftMix(plan, rotating, days)

	// —— 阶段5：收尾 ——
	// 兜底清理：任何仍未被 resolve 的占位都归为休息，绝不让内部哨兵值外泄到班表。
	for _, d := range days {
		k := dateKey(d)
		for _, p := range pi.People {
			if isPendingShift(lookPlan(plan, k, p.Name)) {
				setPlan(plan, k, p.Name, RestShift)
			}
		}
	}

	// 强制还原锁定需求（规则4 兜底）
	res.Notes = append(res.Notes, pi.enforceLocks(plan)...)
	res.Notes = append(res.Notes, pi.enforceSpecialRest(plan, forcedRest)...)

	// 校验
	res.Violations = pi.validatePlan(plan)
	return res, nil
}

// splitRestStreaks 把 total 天休息切成若干段，每段长度 <= maxRest。
//
// 设计意图：
//   - maxRest 是「连续休息上限」，不是「每次都必须休满」；
//   - 休息应【尽量成双】，即优先排 2 连休（双休），这是最舒服的节奏；
//   - 在双休铺不满的情况下，用 3 连休（不超上限）和单休做调配。
//
// 生成策略（双休优先）：
//  1. 先按「每段 2 天」估算段数 wantSegs = round(total/2)，
//     再夹到 [ceil(total/maxRest), total] 的可行区间内。
//     这样 total=8 时 wantSegs=4，天然就是 2+2+2+2 的双休结构。
//  2. 每段初始为 2 天，剩余天数按权重补给各段：
//     优先补成 3 连休（概率高），少量补成 1 天（单休）。
//     当 maxRest<3 时无法补 3，退化为纯双休。
//  3. 用 userID+year+month 作为种子，保证同一人同一月结果稳定可复现。
func splitRestStreaks(total, maxRest int, userID uint, year, month int) []int {
	return splitRestStreaksMin(total, maxRest, 0, userID, year, month)
}

// splitRestStreaksMin 同 splitRestStreaks，但额外接受 minWantSegs：
// 调用方根据「连续上班上限」算出的最少段数，用于从源头避免长班次，
// 从而不必事后拆散双休（事后拆散会把班表打得过碎）。
func splitRestStreaksMin(total, maxRest, minWantSegs int, userID uint, year, month int) []int {
	if total <= 0 {
		return nil
	}
	if maxRest < 1 {
		maxRest = 1
	}
	if maxRest == 1 || total <= 1 {
		// 上限为 1 时，只能整月单休
		out := make([]int, total)
		for i := range out {
			out[i] = 1
		}
		return out
	}

	// 确定性伪随机（不引入 math/rand，避免全局种子污染测试）
	seed := uint64(userID)*1000003 + uint64(year)*10007 + uint64(month)*211 + 8848897
	next := func() float64 {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return float64(seed%1000000) / 1000000.0
	}

	// ---- 1) 段数：以「每段 2 天」为基准 ----
	minSegs := (total + maxRest - 1) / maxRest // 少于这个段数，某段会超上限
	if minSegs < 1 {
		minSegs = 1
	}
	maxSegs := total / 1 // 每段至少 1 天
	if maxSegs < 1 {
		maxSegs = 1
	}
	// 避免一个月内段数过多（过于零碎）
	if maxSegs > 12 {
		maxSegs = 12
	}
	if minSegs > maxSegs {
		minSegs = maxSegs
	}

	// 双休基准段数：向上取整。
	//
	// 为什么不再抖动段数：段数一旦变少，均分后每段就会 >2 天，
	// 直接产生 3 连休——用户明确要求「能不三休就不要排三休」。
	// 人与人的差异改由「哪几段是单休」体现（见下方打散），
	// 既能错峰，又不会冒出三休。
	wantSegs := (total + 1) / 2
	if wantSegs < minSegs {
		wantSegs = minSegs
	}
	// 为避免「连续上班超过上限」，段数还得够多。
	// 宁可多排几个单休，也不要让人连上 7、8 天
	// ——用户原话：「可以把某个双休改成单休啊，为什么那么死板？」
	if wantSegs < minWantSegs {
		wantSegs = minWantSegs
	}
	if wantSegs > maxSegs {
		wantSegs = maxSegs
	}
	if wantSegs < 1 {
		wantSegs = 1
	}

	// ---- 2) 均分：base 天 + 其中 extra 段各多 1 天 ----
	//
	// wantSegs >= ceil(total/2) 时 base <= 2，
	// 于是每段只可能是 1 或 2 天 —— 天然不出现 3 连休。
	segs := make([]int, wantSegs)
	base := total / wantSegs
	extra := total % wantSegs
	if base < 1 {
		base = 1
		extra = 0
	}
	for i := range segs {
		segs[i] = base
	}

	// extra 个「+1」落在哪几段：用种子打散，让不同人节奏有差异
	if extra > 0 {
		idx := make([]int, wantSegs)
		for i := range idx {
			idx[i] = i
		}
		for i := wantSegs - 1; i > 0; i-- {
			j := int(next()*float64(i+1)) % (i + 1)
			idx[i], idx[j] = idx[j], idx[i]
		}
		for k := 0; k < extra && k < wantSegs; k++ {
			segs[idx[k]]++
		}
	}

	// 兜底：若 maxRest 偏小导致某段超上限，把多出的天数挪给最短的段
	for i := range segs {
		for segs[i] > maxRest {
			segs[i]--
			minIdx := 0
			for j := range segs {
				if segs[j] < segs[minIdx] {
					minIdx = j
				}
			}
			segs[minIdx]++
		}
	}

	return segs
}

// splitSlotOffsets 为某人的每个槽位生成「槽内偏移量」。
//
// 每个休息段被约束在长度为 slot 的独立槽位内，
// 偏移量决定它在槽内的具体位置。偏移幅度限制在槽长的一半以内，
// 既能错开不同人的休息日，又不会越槽影响相邻段。
//
// 偏移量按【槽位下标】派生（而非段序号），这样当相位把段旋转到
// 别的槽位时，偏移量会跟着槽位走，不会出现「A 槽的偏移被用到 B 槽」。
//
// 按 userID 派生，同一人同一月结果稳定；不同人之间分布不同。
func splitSlotOffsets(userID uint, year, month, segCount, slot int) []int {
	offs := make([]int, segCount)
	if segCount == 0 || slot <= 1 {
		return offs
	}
	// 允许的偏移上限：槽长的一半，至少 1
	ampl := slot / 2
	if ampl < 1 {
		ampl = 1
	}

	seed := uint64(userID)*2654435761 + uint64(year)*40503 + uint64(month)*97 + 12345
	next := func() int {
		seed ^= seed << 13
		seed ^= seed >> 7
		seed ^= seed << 17
		return int(seed % uint64(2*ampl+1))
	}
	for i := range offs {
		offs[i] = next() - ampl
	}
	return offs
}

// restSegmentIndices 计算某人各休息段在 free 序列中的具体下标。
//
// 这是「等分槽位 + 环状相位错峰」的核心，抽成纯函数便于单测。
//
// 做法：
//  1. 把 free 序列切成 segCount 个「槽」，每段占一个槽。槽长取均值，
//     余数分给靠前的槽（否则末尾槽可能装不下段）。
//  2. 段在槽内浮动，但浮动空间受限：不仅要满足「槽长 - 段长」，
//     还要在段之后预留 1 天「隔离日」，否则本槽的段漂到槽尾、
//     下一槽的段漂到槽头时，两段会贴在一起连成一片，
//     造出超过 maxRest 的超长连休（线上实测出现过 5 连休）。
//  3. 每个人的槽序列整体旋转一个相位（按 userID/年/月派生），
//     使不同人的休息段在月内互相错开，避免同一天集体休息。
//  4. 负载感知（load）：在槽内可浮动范围内，优先选择
//     「当日已休息人数最少」的位置，进一步压平在岗人数曲线。
//     这是解决「某天在岗人数骤降导致每班人数违规」的关键。
//
// freeLen: 可自由安排的「天」的数量
// segLens: 各休息段的长度
// load:    长度应 >= freeLen 的每日负载数组（可为 nil，表示不做负载感知）
func restSegmentIndices(freeLen int, segLens []int, userID uint, year, month int) []int {
	return restSegmentIndicesLoad(freeLen, segLens, userID, year, month, nil, 0, 0, 0)
}

// restSegmentIndicesLoad 是 restSegmentIndices 的完整版，额外接受每日负载，
// 以及本人在倒班队列中的序号 phaseIdx 与队列总人数 phaseTotal。
//
// 相位为什么必须由「人数」决定（v0.20.0 的核心改动）：
//
//	早期版本用 hash(uid) % segCount 做整段旋转，再叠一个 [0,room] 的小偏移。
//	问题是这两者的取值域都远小于人数：5 段 → 相位只有 5 档，room=2 → 偏移只有 3 档。
//	6 个人挤进这么少的档位，必然大量撞车——表现为「全员几乎同一天休息」，
//	当天在岗人数骤降触发每班人数违规（线上实测 21/30 天不足）。
//
//	正确做法是让 N 个人的相位【均匀铺满整个槽长】：
//	  第 u 个人的段起点 = 槽起点 + u * slotLen / N
//	这样 N 个人的休息段首尾相接、每天恰好覆盖固定人数，
//	在岗人数曲线是平的（6 人 10 休 / 30 天 → 每天恒定 2 人休、4 人上班）。
//	相邻两人的相位差 1 天，正好形成「休休中中早早」的轮转带。
func restSegmentIndicesLoad(freeLen int, segLens []int, userID uint, year, month int, load []int, maxWork int, phaseIdx, phaseTotal int) []int {
	if freeLen <= 0 || len(segLens) == 0 {
		return nil
	}
	segCount := len(segLens)

	baseSlot := freeLen / segCount
	extra := freeLen % segCount
	if baseSlot < 1 {
		baseSlot = 1
		extra = 0
	}

	// 各槽的 [起点, 长度]，前 extra 个槽各多 1 天
	slotStart := make([]int, segCount)
	slotLen := make([]int, segCount)
	cursor := 0
	for i := 0; i < segCount; i++ {
		slotStart[i] = cursor
		slotLen[i] = baseSlot
		if i < extra {
			slotLen[i]++
		}
		cursor += slotLen[i]
	}

	// —— 全局统一偏移模型（v0.20.0）——
	//
	// 同一个人的所有休息段共用【同一个偏移量 off】。这一点是硬要求：
	//   段 i 的末尾   = slotStart[i] + off + n_i - 1
	//   段 i+1 的起点 = slotStart[i] + slotLen[i] + off
	//   两者间隔 = slotLen[i] - n_i，与 off 无关 → 恒 >= 1，天然隔离。
	// 若每段各用各的偏移，相邻两段可能首尾相接粘成一条，
	// 突破连续休息上限（实测出现过 [11 12 13 14] 的 4 连休）。
	useSpread := phaseTotal > 0 && phaseIdx >= 0 && phaseIdx < phaseTotal
	wrap := useSpread // 环形回绕仅用于精确铺开

	// 偏移上限：保证每段起点都还在序列内。
	//   wrap 时末段允许溢出（溢出部分回绕到月初），故放宽到 slotLen-1；
	//   不 wrap 时必须完整容纳，故取 slotLen[i]-n_i 的最小值。
	offMax := slotLen[0] - 1
	for i, n := range segLens {
		lim := slotLen[i] - 1
		if !wrap {
			lim = slotLen[i] - n
		}
		if lim < offMax {
			offMax = lim
		}
	}
	if offMax < 0 {
		offMax = 0
	}

	// 理想偏移：把 N 个人均匀铺在 [0, offMax] 上，相邻人差 1 天，
	// 正好形成「休休中中早早」首尾相接的轮转带。
	ideal := 0
	if useSpread {
		ideal = phaseIdx * (offMax + 1) / phaseTotal
	} else {
		// 兜底（调用方未传人数）：沿用旧的种子偏移
		offs := splitSlotOffsets(userID, year, month, segCount, baseSlot)
		if len(offs) > 0 {
			ideal = offs[0] % (offMax + 1)
		}
	}
	if ideal > offMax {
		ideal = offMax
	}
	if ideal < 0 {
		ideal = 0
	}

	hasLoad := len(load) >= freeLen

	// 在 [ideal-1, ideal, ideal+1] 里挑「覆盖日期负载之和」最小的偏移。
	//
	// 注意：精确铺开（useSpread）时【不做微调】。
	// ideal 本身已经是「N 个人均匀铺满 [0,offMax]」的最优解，
	// 任何偏移都会与相邻人的相位撞车——实测 6 人排班中出现
	// 两人同取 off=5、off=1 无人占用的情况，每天休息人数随之在 1~3 波动。
	// 错峰的价值远大于局部负载均衡，故此时直接用 ideal。
	best := ideal
	if !useSpread {
		bestScore := -1
		for _, cand := range []int{ideal, ideal - 1, ideal + 1} {
			if cand < 0 || cand > offMax {
				continue
			}
			score := 0
			for i, n := range segLens {
				s0 := slotStart[i] + cand
				for k := 0; k < n; k++ {
					pos := s0 + k
					if wrap && pos >= freeLen {
						pos -= freeLen
					}
					if hasLoad && pos >= 0 && pos < len(load) {
						score += load[pos]
					}
				}
			}
			if !hasLoad {
				score = abs(cand - ideal) // 无负载时退回「离理想偏移最近」
			}
			if bestScore < 0 || score < bestScore {
				bestScore = score
				best = cand
			}
		}
	}

	// 落位：越界部分环形回绕到月初（形成跨月双休，避免白丢休息天数）。
	seen := map[int]bool{}
	for i, n := range segLens {
		s0 := slotStart[i] + best
		for k := 0; k < n; k++ {
			pos := s0 + k
			if wrap && pos >= freeLen {
				pos -= freeLen
			}
			if pos < 0 || pos >= freeLen {
				continue
			}
			seen[pos] = true
		}
	}

	sorted := make([]int, 0, len(seen))
	for i := range seen {
		sorted = append(sorted, i)
	}
	sort.Ints(sorted)
	return sorted
}

// abs 返回整数绝对值。
func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// enforceWorkStreak 强制满足「最高连续上班天数」（规则2b，硬约束）：
// 把任意 > maxWork 的连续上班段压到 ≤ maxWork，同时保证每人总休息天数守恒
// （不增不减），因此月出勤目标（规则3）不受影响。
//
// 策略分两级：
//  1. 最小手术（minimalBreakRuns）：只在超长段中间插入休息，并从本人已有休息中
//     就近借位（优先双休，其次对结构破坏最小的单休），尽量只动 1~2 天。
//     这样绝大多数真实场景（含每班3人_N7 这种紧凑配置）的班次结构几乎不变，
//     不会破坏「早班≥中班」等下游均衡（TestScaleWide）。
//  2. 全量重排（relayoutRests）：仅当最小手术无论如何借位都会制造新的超长段时
//     （如单人 26 天连班、休息全为孤立单休的病态输入）才回退到段长旋转，
//     把全部休息重新均匀铺开，确保 ≤ maxWork 且休息守恒。
func (pi *PlanInfo) enforceWorkStreak(plan map[string]map[string]string, rotating []PlanPerson, days []time.Time, maxWork int) {
	if maxWork <= 0 || len(days) == 0 || len(rotating) == 0 {
		return
	}
	for idx, p := range rotating {
		// 仅在当前已存在 > maxWork 的连续上班段时才动手：对本来合规的班表保持原样，
		// 避免无谓重排破坏规则5（休假前后班次）等既有布局（回归 TestRestAdjacencyGuard）。
		if !pi.overlongRunExists(plan, p, days, maxWork) {
			continue
		}
		if !pi.minimalBreakRuns(plan, p, days, maxWork) {
			pi.relayoutRests(plan, p, days, maxWork, idx)
		}
	}
}

// personMaxRun 返回 p 当前最长连续上班天数（休息 = RestShift；其余视为上班）。
// 本阶段锁定需求/休假/特殊工作日已编码进 RestShift/PendingShift，故无需额外查锁。
func (pi *PlanInfo) personMaxRun(plan map[string]map[string]string, p PlanPerson, days []time.Time) int {
	best, cur := 0, 0
	for _, d := range days {
		if isRestShift(lookPlan(plan, dateKey(d), p.Name)) {
			cur = 0
			continue
		}
		cur++
		if cur > best {
			best = cur
		}
	}
	return best
}

// bestRunAndCut 找出 p 最长的连续上班段及其「安全切点」。
// 切点选在段中部，且必须避开规则1/规则6 的强制上班日（不能把强制上班改成休息）。
// 返回 (start, length, cut, ok)：ok=false 表示最长段 ≤ maxWork（无需处理）；
// cut<0 表示存在超长段但整段都是强制上班、无处下刀（交回退逻辑处理）。
func (pi *PlanInfo) bestRunAndCut(plan map[string]map[string]string, p PlanPerson, days []time.Time, maxWork int) (int, int, int, bool) {
	bestStart, bestLen := -1, 0
	curStart, curLen := -1, 0
	for i, d := range days {
		if isRestShift(lookPlan(plan, dateKey(d), p.Name)) {
			curStart, curLen = -1, 0
			continue
		}
		if curLen == 0 {
			curStart = i
		}
		curLen++
		if curLen > bestLen {
			bestLen, bestStart = curLen, curStart
		}
	}
	if bestLen <= maxWork {
		return -1, -1, -1, false
	}
	mid := bestStart + bestLen/2
	cut := -1
	for off := 0; off < bestLen; off++ {
		for _, c := range []int{mid - off, mid + off} {
			if c < bestStart || c >= bestStart+bestLen {
				continue
			}
			if pi.mustWorkOn(p, days[c]) {
				continue
			}
			cut = c
			break
		}
		if cut >= 0 {
			break
		}
	}
	return bestStart, bestLen, cut, true
}

// minimalBreakRuns 对单人做「最小手术」：反复切断最长超长段，每次从本人已有休息中
// 借位一天改回上班，保持总休息天数不变。借位优先双休（对班次块结构破坏最小），
// 且只在「移除后不产生新超长段」的前提下借位。能完全压到 ≤ maxWork 返回 true；
// 若无论如何借位都会制造新的超长段（无腾挪空间），返回 false 交由全量重排。
func (pi *PlanInfo) minimalBreakRuns(plan map[string]map[string]string, p PlanPerson, days []time.Time, maxWork int) bool {
	for round := 0; round < len(days)+2; round++ {
		_, _, cut, ok := pi.bestRunAndCut(plan, p, days, maxWork)
		if !ok {
			return true // 已无超长段
		}
		if cut < 0 {
			// 存在超长段但无处下刀（整段强制上班）→ 无法最小手术
			return false
		}
		// 先试探性把切点设为休息，再为借位候选逐一评估
		setPlan(plan, dateKey(days[cut]), p.Name, RestShift)
		best, bestScore := -1, -1<<30
		for i, d := range days {
			if i == cut || i == cut-1 || i == cut+1 {
				continue // 邻近新休息日，借位会立刻被并回
			}
			if !isRestShift(lookPlan(plan, dateKey(d), p.Name)) {
				continue
			}
			// 不可移除的休息：产假/婚假（onLeave）、跨月断休（carryRestLocked）
			if pi.onLeaveOn(p.UserID, d) || pi.carryRestLocked(p, d, plan, days) {
				continue
			}
			// 试探：借位日改回上班，看是否制造新超长段
			setPlan(plan, dateKey(d), p.Name, PendingShift)
			mr := pi.personMaxRun(plan, p, days)
			setPlan(plan, dateKey(d), p.Name, RestShift) // 还原
			if mr > maxWork {
				continue
			}
			// 评分：借位后全局最长段越小越好；优先双休（破坏最小）
			score := -mr
			if (i > 0 && isRestShift(lookPlan(plan, dateKey(days[i-1]), p.Name))) ||
				(i+1 < len(days) && isRestShift(lookPlan(plan, dateKey(days[i+1]), p.Name))) {
				score += 1000
			}
			if score > bestScore {
				bestScore, best = score, i
			}
		}
		setPlan(plan, dateKey(days[cut]), p.Name, PendingShift) // 还原切点
		if best < 0 {
			return false // 无安全借位 → 交全量重排
		}
		setPlan(plan, dateKey(days[cut]), p.Name, RestShift)
		setPlan(plan, dateKey(days[best]), p.Name, PendingShift)
	}
	return true
}

// relayoutRests 全量重排回退方案：保留锁定休息（休假/跨月断休）不动，
// 把该人其余休息重新按「段长旋转」均匀铺开，保证任意连续上班段 ≤ maxWork，
// 且非锁定休息总数守恒（从一处移到另一处）。仅在最小手术无解时调用，属罕见路径。
//
// idx 为该人在倒班队列中的序号，用于旋转段序做相位错峰：不同人得到不同的休息落点，
// 避免多人重排后休息同日堆叠（那样会击穿每班最少人数并破坏早≥中均衡）。
func (pi *PlanInfo) relayoutRests(plan map[string]map[string]string, p PlanPerson, days []time.Time, maxWork, idx int) {
	lockedRest := make([]bool, len(days))
	lockedWork := make([]bool, len(days))
	for i, d := range days {
		if pi.onLeaveOn(p.UserID, d) || pi.carryRestLocked(p, d, plan, days) {
			lockedRest[i] = true
			continue
		}
		if pi.mustWorkOn(p, d) {
			lockedWork[i] = true
		}
	}
	// 非锁定休息数（守恒目标）
	B := 0
	for i := range days {
		if lockedRest[i] {
			continue
		}
		if isRestShift(lookPlan(plan, dateKey(days[i]), p.Name)) {
			B++
		}
	}
	if B <= 0 {
		return
	}
	var cands []int
	for i := range days {
		if !lockedRest[i] && !lockedWork[i] {
			cands = append(cands, i)
		}
	}
	if len(cands) < B {
		return
	}
	W := len(cands) - B
	if W < 0 || W > (B+1)*maxWork {
		return
	}
	base := make([]int, B+1)
	for j := range base {
		base[j] = W / (B + 1)
	}
	for j := 0; j < W%(B+1); j++ {
		base[j]++
	}
	// 相位错峰：按本人在队列中的序号旋转段序，使不同人休息落点错开。
	rot := make([]int, B+1)
	for j := 0; j <= B; j++ {
		rot[j] = base[(j+idx)%(B+1)]
	}
	chosen := make([]int, 0, B)
	cursor := 0
	for j := 0; j <= B && len(chosen) < B; j++ {
		cursor += rot[j]
		if cursor >= len(cands) {
			break
		}
		chosen = append(chosen, cands[cursor])
		cursor++
	}
	if len(chosen) < B {
		return
	}
	chosenSet := map[int]bool{}
	for _, c := range chosen {
		chosenSet[c] = true
	}
	// 落子后是否仍超上限（含锁定墙）
	run := 0
	for i := range lockedRest {
		if lockedRest[i] || chosenSet[i] {
			run = 0
			continue
		}
		run++
		if run > maxWork {
			return // 均匀铺开仍超上限 → 真不可行，保留原状交校验
		}
	}
	// 应用：chosen 内确保休息；其余非锁定自由日若原为休息则改回上班（守恒）
	for i := range days {
		k := dateKey(days[i])
		if lockedRest[i] || lockedWork[i] {
			continue
		}
		if chosenSet[i] {
			if !isRestShift(lookPlan(plan, k, p.Name)) {
				setPlan(plan, k, p.Name, RestShift)
			}
		} else if isRestShift(lookPlan(plan, k, p.Name)) {
			setPlan(plan, k, p.Name, PendingShift)
		}
	}
}

// overlongRunExists 检查 p 的【当前】排班是否已存在 > maxWork 的连续上班段
// （含锁定上班日、休假 / 跨月断休等不可改动的墙）。用于决定是否值得重排：
// 仅当确实存在超长段时才动手，避免对合规班表做无谓搬动。
func (pi *PlanInfo) overlongRunExists(plan map[string]map[string]string, p PlanPerson, days []time.Time, maxWork int) bool {
	run := 0
	for _, d := range days {
		if pi.onLeaveOn(p.UserID, d) || pi.carryRestLocked(p, d, plan, days) {
			run = 0
			continue
		}
		if pi.mustWorkOn(p, d) {
			run++
			if run > maxWork {
				return true
			}
			continue
		}
		if isRestShift(lookPlan(plan, dateKey(d), p.Name)) {
			run = 0
		} else {
			run++
			if run > maxWork {
				return true
			}
		}
	}
	return false
}

// repairMinPerShift 把「休息人数超上限」的天的倒班人员休息挪到「休息人数低于上限」的天，
// 保证每天在岗倒班人数 ≥ 每班最少人数（规则7，仅统计倒班人员）。
//
// 触发条件：仅当某天休息的倒班人数 > len(rotating)-perDay 时才动手。
// 均摊良好的班表（如规模测试中的完美均衡）每天恰好等于上限、从不超过，不会被改动 —— 零副作用。
//
// 安全约束（挪动前逐一校验，不通过就换人/换天）：
//   - 不搬动已锁定休假（产假/婚假）与特殊工作日/锁定上班需求；
//   - 挪动后该人连续休息 ≤ MaxRestStreak、连续上班 ≤ MaxWorkStreak；
//   - 目标天挪动后休息人数仍 ≤ 上限。
//
// 每人总休息天数不变（从一天移到另一天），故月出勤目标（如 22 天）不受影响。
func (pi *PlanInfo) repairMinPerShift(plan map[string]map[string]string, rotating []PlanPerson, days []time.Time) {
	if len(rotating) == 0 || len(pi.Shifts) == 0 || pi.Rule.MinPerShift <= 0 {
		return
	}
	perDay := pi.Rule.MinPerShift * len(pi.Shifts)
	maxRest := len(rotating) - perDay // 每天最多允许的休息人数
	if maxRest < 0 {
		return
	}
	maxRestStreak := pi.Rule.MaxRestStreak
	if maxRestStreak <= 0 {
		maxRestStreak = 3
	}
	maxWorkStreak := pi.Rule.MaxWorkStreak
	if maxWorkStreak <= 0 {
		maxWorkStreak = 6
	}

	// 反复消除「休息人数超上限」的天，直到全部合规或无法再挪。
	// 每次成功挪动都严格减少总超额量（迁出日 -1、迁入日 +1 且不超上限），
	// 必然收敛；iter 上限仅作防御性兜底。
	for iter := 0; iter < len(days)*len(rotating)+1; iter++ {
		restCount := make([]int, len(days))
		for i, d := range days {
			c := 0
			for _, p := range rotating {
				if isRestShift(lookPlan(plan, dateKey(d), p.Name)) {
					c++
				}
			}
			restCount[i] = c
		}

		progressed := false
		for hi := 0; hi < len(days) && !progressed; hi++ {
			if restCount[hi] <= maxRest {
				continue
			}
			// 在过剩日 hi 上休息、且可挪动的倒班人员中，找一个能接收其休息的目标天 lo。
			for _, p := range rotating {
				if !isRestShift(lookPlan(plan, dateKey(days[hi]), p.Name)) {
					continue // 当天本就上班，无法「挪走休息」
				}
				if pi.onLeaveOn(p.UserID, days[hi]) {
					continue // 产假/婚假锁定，不能挪
				}
				// 规则9：跨月断休日不得被挪走（硬约束，见 carryRestLocked 注释）
				if pi.carryRestLocked(p, days[hi], plan, days) {
					continue
				}
				for lo := 0; lo < len(days); lo++ {
					if lo == hi {
						continue
					}
					if restCount[lo] >= maxRest {
						continue // 目标天也满员，挪过去会新造一个超额日
					}
					if isRestShift(lookPlan(plan, dateKey(days[lo]), p.Name)) {
						continue // 该人当天已休息
					}
					if pi.mustWorkOn(p, days[lo]) || pi.onLeaveOn(p.UserID, days[lo]) {
						continue // 目标天该人必须上班或已锁定休假，不能改休息
					}
					if !pi.canSwapRest(plan, p, days, hi, lo, maxRestStreak, maxWorkStreak) {
						continue
					}
					// 执行挪动：hi 改回待填班次（上班），lo 改休息。总休息天数不变。
					setPlan(plan, dateKey(days[hi]), p.Name, PendingShift)
					setPlan(plan, dateKey(days[lo]), p.Name, RestShift)
					progressed = true
					break
				}
				if progressed {
					break
				}
			}
		}
		if !progressed {
			return
		}
	}
}

// canSwapRest 临时把 p 在 hi 的休息挪到 lo，校验挪动后是否破坏连续上班/休息上限。
// 校验完会还原 plan，由调用方决定是否真正落子。
func (pi *PlanInfo) canSwapRest(plan map[string]map[string]string, p PlanPerson, days []time.Time, hi, lo, maxRestStreak, maxWorkStreak int) bool {
	kh := dateKey(days[hi])
	kl := dateKey(days[lo])
	oldHi := lookPlan(plan, kh, p.Name)
	oldLo := lookPlan(plan, kl, p.Name)
	setPlan(plan, kh, p.Name, PendingShift) // hi 改为上班
	setPlan(plan, kl, p.Name, RestShift)    // lo 改为休息
	ok := runLenRest(plan, p, days, lo) <= maxRestStreak &&
		runLenWork(plan, p, days, hi) <= maxWorkStreak
	setPlan(plan, kh, p.Name, oldHi) // 还原
	setPlan(plan, kl, p.Name, oldLo)
	return ok
}

// runLenRest 返回包含 days[idx] 的「连续休息」段长度（idx 当天须为休息）。
func runLenRest(plan map[string]map[string]string, p PlanPerson, days []time.Time, idx int) int {
	cnt := 1
	for i := idx - 1; i >= 0; i-- {
		if isRestShift(lookPlan(plan, dateKey(days[i]), p.Name)) {
			cnt++
		} else {
			break
		}
	}
	for i := idx + 1; i < len(days); i++ {
		if isRestShift(lookPlan(plan, dateKey(days[i]), p.Name)) {
			cnt++
		} else {
			break
		}
	}
	return cnt
}

// runLenWork 返回包含 days[idx] 的「连续上班」段长度（idx 当天须为上班）。
func runLenWork(plan map[string]map[string]string, p PlanPerson, days []time.Time, idx int) int {
	cnt := 1
	for i := idx - 1; i >= 0; i-- {
		if !isRestShift(lookPlan(plan, dateKey(days[i]), p.Name)) {
			cnt++
		} else {
			break
		}
	}
	for i := idx + 1; i < len(days); i++ {
		if !isRestShift(lookPlan(plan, dateKey(days[i]), p.Name)) {
			cnt++
		} else {
			break
		}
	}
	return cnt
}

// mustWorkOn 判断某倒班人员在某天是否「必须上班」：
// 特殊工作日（规则6）或 已锁定的上班需求（规则4）。
// carryRestLocked 判断 (p, day) 是否为规则9 的「跨月断休日」——
// 即这一枚休息是为了断开上月末的连续上班而强制安排的，任何后续阶段
// 都不得把它挪走、改成上班。
//
// 为什么需要这个守卫：forceCarryRest 落下的休息属于**硬约束**，
// 但它只是目标天里普通的一天，后续的 repairMinPerShift（把过剩日的休息
// 挪去紧缺日）完全可能在不知情的情况下把它搬走，月初断休随即失效。
// 这里按「是否恰好落在第 hint 个可自由安排日」复算一次，作为判定依据。
func (pi *PlanInfo) carryRestLocked(p PlanPerson, day time.Time, plan map[string]map[string]string, days []time.Time) bool {
	hint, ok := pi.carryHint[p.Name]
	if !ok || hint <= 0 {
		return false
	}
	k := dateKey(day)
	cnt := 0
	for _, d := range days {
		dk := dateKey(d)
		// 还原「当时哪些天是可自由安排的」：本天以后被改动过的不影响计数，
		// 只按「曾经已确定的休息 / 必须上班」过滤。
		if pi.mustWorkOn(p, d) || pi.onLeaveOn(p.UserID, d) {
			continue
		}
		if dk == k {
			// 走到目标天：若它当前状态是休息，则它就是那枚强制休息
			return isRestShift(lookPlan(plan, dk, p.Name))
		}
		// 目标天之前若已是休息（非强制），也不计入可自由安排日
		if isRestShift(lookPlan(plan, dk, p.Name)) {
			cnt = -1 // 结构已被改动，放弃判定（宁可放行，避免误锁）
			break
		}
		cnt++
		if cnt >= hint {
			break
		}
	}
	return false
}

func (pi *PlanInfo) mustWorkOn(p PlanPerson, day time.Time) bool {
	if pi.isSpecialWorkDay(day) {
		return true
	}
	for _, r := range pi.ReqByUser[p.UserID] {
		if r.Type == models.PrefTypeWork && r.Status == models.PrefStatusLocked && requestCovers(r, day) {
			return true
		}
	}
	return false
}

// assignRestDays 为某人铺开休息日（规则2 连续休上限 + 规则3 月出勤目标）。
//
// 策略：把应休天数切成若干段，每段长度不超过 maxRest，
// 段与段之间至少间隔 1 个工作日；同时避开已锁定的上班需求。
// 休息段的起始日尽量均匀分布，避免全挤在月初/月末。
// restPerDay 为跨人员共享的「每日休息人数」计数器，用于压平在岗人数曲线。
//
// 规则9 跨月衔接：若该人上月末已连续上班到上限
// （carryHint 给出「第几天起必须已休过」，1-based），
// 则本月第 hint 个「可自由安排的上班日」强制排休，断开跨月连上。
//
// 返回是否真正落下一枚强制休息日。
//
// 为什么不用「把 hint 之前的日子全部 blocked」的写法：
//
//	blocked 的语义是「必须上班」，把这些天冻结会出现两个问题——
//	  1. 当天在岗人数被抬高，每班最少人数不再缺人 → 后续 repairMinPerShift
//	     不会把它们挪成休息，月初断休就无人保障；
//	  2. 这些天也不再参与 restPerDay 均衡，在岗曲线被顶出一个尖峰。
//	这里只落「一枚」休息（跨月连上只需断一次），其余日子交还原有的
//	均匀铺开 / 出席目标逻辑，保持既有班表形态不被搅动。
func (pi *PlanInfo) forceCarryRest(rest, blocked map[string]bool, days []time.Time, p PlanPerson) bool {
	hint, ok := pi.carryHint[p.Name]
	if !ok || hint <= 0 {
		return false
	}
	cnt := 0
	for i := 0; i < len(days); i++ {
		k := dateKey(days[i])
		if rest[k] || blocked[k] {
			continue // 已是休息 / 必须上班（锁定需求、特殊工作日）→ 不计入
		}
		cnt++
		if cnt == hint {
			if rest[k] {
				return false // 本来就要休，无需强插
			}
			rest[k] = true // 强制休息，断开跨月连上
			return true
		}
	}
	// 该人本月没有足够的可自由安排日来落这枚休息（例如整月被锁定上班），
	// 交回 validatePlan 报「跨月连续上班超限」的 error，由用户调整需求。
	return false
}

func (pi *PlanInfo) assignRestDays(plan map[string]map[string]string, p PlanPerson, days []time.Time, targetRest int, forcedWork map[string][]string, restPerDay map[string]int, phaseIdx, phaseTotal int) {
	maxRest := pi.Rule.MaxRestStreak
	if maxRest <= 0 {
		maxRest = 3
	}
	// 注意：targetRest<=0（出勤天数被抬到满月）时不能提前 return——
	// 下方还要为每一天写 PendingShift 占位，否则 fillShifts 无从下手，
	// 会排出一份全空的班表。

	// 已确定休息 / 已确定上班（更早阶段决定，本函数不得推翻）
	rest := map[string]bool{}
	blocked := map[string]bool{}

	// 1) 尊重更早阶段（锁定需求）已写入的计划。
	//    注意：必须用「键是否存在」判断，不能用 lookPlan 的返回值——
	//    无记录与休息都返回空串，混为一谈会让每一天都被当成休息。
	for _, d := range days {
		k := dateKey(d)
		m, ok := plan[k]
		if !ok {
			continue
		}
		cur, exists := m[p.Name]
		if !exists {
			continue
		}
		if isRestShift(cur) {
			rest[k] = true
		} else if !isPendingShift(cur) {
			blocked[k] = true // 已指定具体班次 → 保持不动
		}
	}
	// 2) 锁定上班需求 → 不可休息
	for _, r := range pi.ReqByUser[p.UserID] {
		if r.Type != models.PrefTypeWork || r.Status != models.PrefStatusLocked {
			continue
		}
		for _, d := range days {
			if requestCovers(r, d) {
				blocked[dateKey(d)] = true
			}
		}
	}
	// 3) 特殊工作日强制上班（规则6）→ 不可休息
	for k, names := range forcedWork {
		for _, n := range names {
			if n == p.Name {
				blocked[k] = true
			}
		}
	}

	// 连续上班上限与本月工作日数，用于反推休息段数下限
	maxWork := pi.Rule.MaxWorkStreak
	if maxWork <= 0 {
		maxWork = 6
	}
	workDays := len(days) - targetRest
	if workDays < 0 {
		workDays = 0
	}

	// —— 规则9 跨月衔接（提前处理，先于「出勤目标」分支）——
	//
	// 为什么必须放在这里：月初断休是【硬约束】，不受出勤天数目标影响。
	// 实际线上常见的极端情形是「4 人撑 4 个班次 × 每班 1 人」→ 被迫全员满月出勤
	// （targetRest=0、need=0），此时原有的「need>0 才铺休息段」分支根本不会执行，
	// 强制休息逻辑会被整体跳过，月初照旧接着连上。
	// 因此先无条件落一枚休息日，再从下方出勤目标里扣掉这一天。
	carryForced := pi.forceCarryRest(rest, blocked, days, p)
	if carryForced {
		// 强制休息是【硬约束】，必须真正增加休息总量，不能从出勤预算里「挪用」——
		// 否则那枚休息会被计入 targetRest，导致月末少休一天、或让 repairMinPerShift
		// 在别处又补一枚休息，等于没强制。
		targetRest++
	}

	need := targetRest - len(rest)
	if need > 0 {
		// 切成不超过 maxRest 的段。
		//
		// 关键点：maxRest 是【上限】而非【固定值】。若每次都用满上限，
		// 8 天休息会被机械切成 [3,3,2]，全员一模一样，既不真实也不人性化。
		// 这里改为：以双休(2)为主、必要时用单休(1)调配，
		// 且用确定性种子打散，保证同一(人,月)每次生成结果一致（可复现）。
		//
		// 段数下限由「连续上班上限」反推：
		//   工作块数 ≈ 休息段数 - 1（若月初月末都在休），
		//   要让块长 ≤ maxWork，段数就得 ≥ ⌈工作日/maxWork⌉ + 1。
		// 这样从源头就排不出 7、8 天的长班次，
		// 不必事后拆散双休（事后拆会把班表打得过碎）。
		minWantSegs := 0
		if maxWork > 0 {
			// 工作块长度 ≈ 槽长 - 段长 = 月天数/段数 - 段长。
			// 令其 ≤ maxWork 反解出段数下限：
			//   段数 ≥ 月天数 / (maxWork + 段长)
			// 段长按双休 2 天估算（本函数以双休为主）。
			//
			// 旧公式用「工作日数/maxWork + 1」会高估段数：
			// 28 天 8 休本该 4 段（槽长 7、块长 5 天，未超限），
			// 却被抬成 5 段（槽长 5），导致可用的错峰档位只剩 5 个 < 6 人，
			// 两人撞同一相位 → 该天 3 人同时休息、上班只剩 3 人。
			minWantSegs = (len(days) + maxWork + 2 - 1) / (maxWork + 2)
			if minWantSegs < 1 {
				minWantSegs = 1
			}
		}
		segLens := splitRestStreaksMin(need, maxRest, minWantSegs, p.UserID, pi.Year, pi.Month)

		// 可自由安排的天（未被更早阶段占用）
		var free []time.Time
		for _, d := range days {
			k := dateKey(d)
			if rest[k] || blocked[k] {
				continue
			}
			free = append(free, d)
		}

		if len(free) > 0 {
			// 段间保留 1 天上班日，避免休息段连成一片突破连续休上限
			needSlots := 0
			for i, n := range segLens {
				needSlots += n
				if i < len(segLens)-1 {
					needSlots++
				}
			}
			if needSlots <= len(free) {
				// 「等分槽位 + 环状错峰」放置。
				//
				// 为什么不用简单的等分起点：
				//   若所有人起点都取 i*gap，多个人的休息段会落在同一天，
				//   导致该天在岗人数骤降触发 min_per_shift 违规；
				//   而相邻几天又人满为患——人力被浪费，且连上上限也易破。
				//
				// 做法见 restSegmentIndicesLoad 的注释。
				// 负载数组：free[j] 当天已有多少人休息，用于择优压平在岗曲线。
				load := make([]int, len(free))
				for j, d := range free {
					load[j] = restPerDay[dateKey(d)]
				}
				for _, idx := range restSegmentIndicesLoad(len(free), segLens, p.UserID, pi.Year, pi.Month, load, maxWork, phaseIdx, phaseTotal) {
					if idx < 0 || idx >= len(free) {
						continue
					}
					k := dateKey(free[idx])
					rest[k] = true
					restPerDay[k]++
				}
			} else {
				// 空间不足：尽力铺（后续校验会报告违规）
				si := 0
				for _, n := range segLens {
					for j := 0; j < n && si < len(free); j++ {
						rest[dateKey(free[si])] = true
						si++
					}
					si++
				}
			}
		}
	}

	// 落库：休息 → RestShift；其余 → PendingShift 占位，待 fillShifts 填班次。
	// 必须写显式占位（而非空串）：空串与"无记录"无法区分，会让后续阶段
	// 把「已定要上班」误当成休息。
	for _, d := range days {
		k := dateKey(d)
		cur := lookPlan(plan, k, p.Name)
		// blocked 优先：锁定上班需求 / 特殊工作日（规则6）要求必须上班，
		// 即使休息段算法把它算进休息区间，也不得覆盖。
		if blocked[k] {
			if isRestShift(cur) {
				setPlan(plan, k, p.Name, PendingShift)
			}
			continue
		}
		if rest[k] {
			setPlan(plan, k, p.Name, RestShift)
			continue
		}
		if isRestShift(cur) {
			setPlan(plan, k, p.Name, PendingShift)
		}
	}
}

// fillShifts 为所有已占位（非休息）的倒班人员填入具体班次。
// 规则7 只统计倒班人员；固定班次人员不参与本函数。
//
// 【班次形态约束】（用户明确要求）
// 每个「工作块」（两次休息之间的连续上班日）内，班次只能单向推进一次，
// 严禁来回倒班。合法形态：
//
//	休 中中中 早早早 休
//	休 中 早早早 休
//	休 中中中中 早 休
//
// 非法形态：中 早 中 早（来回倒班）。
//
// 【均衡约束】每人各班次天数尽量平均（如 22 个工作日 → 11 早 + 11 中）。
func (pi *PlanInfo) fillShifts(plan map[string]map[string]string, rotating []PlanPerson, days []time.Time, res *GenResult) error {
	order := pi.blockShiftOrder()
	if len(order) == 0 || len(rotating) == 0 {
		return nil
	}
	n := len(order)

	// 每日各班次人数负载；锁定需求指定的班次先计入，保证后续错峰能参考
	load := make([]map[string]int, len(days))
	for i := range days {
		load[i] = map[string]int{}
		for _, sh := range pi.Shifts {
			load[i][sh] = 0
		}
	}

	// 收集每人的工作块：连续的上班日，被休息日或已锁定班次日分隔。
	//
	// 为什么按「块」而不是逐日排：班次形态是块级约束
	// （块内只能单向切换一次），逐日贪心必然排出来回倒班。
	type blockT struct {
		uid  uint
		name string
		idxs []int // days 中的下标
	}
	var blocks []blockT
	for _, p := range rotating {
		cur := []int{}
		flush := func() {
			if len(cur) > 0 {
				blocks = append(blocks, blockT{p.UserID, p.Name, append([]int{}, cur...)})
				cur = cur[:0]
			}
		}
		for i, d := range days {
			v := lookPlan(plan, dateKey(d), p.Name)
			if isRestShift(v) {
				flush()
				continue
			}
			// 已锁定具体班次（锁定需求）→ 保持不动，计入负载，并打断工作块
			if v != "" && !isPendingShift(v) {
				load[i][v]++
				flush()
				continue
			}
			cur = append(cur, i)
		}
		flush()
	}

	byUID := map[uint][]blockT{}
	for _, b := range blocks {
		byUID[b.uid] = append(byUID[b.uid], b)
	}

	for _, p := range rotating {
		bs := byUID[p.UserID]
		if len(bs) == 0 {
			continue
		}
		// 该人本月总工作日
		total := 0
		for _, b := range bs {
			total += len(b.idxs)
		}
		// 各班次目标配额：尽量均分（22 天 → 11 + 11）。
		//
		// 不能均分时，多出的那一天给【早班】（order 的最后一个）：
		// 用户明确要求「不对等的情况下，早班可以比中班人多」。
		// 早期版本把 +1 给了 order[0]（中班），21 天出勤会排成 中11 早10，
		// 正好与业务习惯相反。
		quota := make([]int, n)
		base := total / n
		extra := total % n
		for i := range quota {
			quota[i] = base
			if i >= n-extra {
				quota[i]++
			}
		}
		// 逐块切分并填写；quota 随填写递减，实现全局均衡
		for _, b := range bs {
			seg := planBlockSegments(len(b.idxs), quota)
			// 负载感知微调：错开不同人的中/早分界，压平每日各班人数
			seg = pi.pickBalancedSegments(len(b.idxs), seg, b.idxs, load, order)
			// 孤立单天块（月初/月末残块）：基础切分与微调都可能把它排成早班
			// （L=1 时 maxTake 压掉首段）；但它往往同时是「休假后第一天」，
			// 规则5 要求中班。单天块不可能同时满足「休假前早班 + 休假后中班」，
			// 只能保一个 —— 按块首形态（休 中… 早… 休）选中班，
			// 且必须放在微调之后，否则会被覆盖。
			if len(b.idxs) == 1 && pi.Rule.RequireEveningAfterRest {
				di := b.idxs[0]
				pv := ""
				if di > 0 {
					pv = lookPlan(plan, dateKey(days[di-1]), b.name)
				}
				if di == 0 || isRestShift(pv) {
					seg = make([]int, n)
					seg[0] = 1
				}
			}
			pos := 0
			for si, cnt := range seg {
				for c := 0; c < cnt && pos < len(b.idxs); c++ {
					dayIdx := b.idxs[pos]
					sh := order[si]
					setPlan(plan, dateKey(days[dayIdx]), b.name, sh)
					load[dayIdx][sh]++
					if quota[si] > 0 {
						quota[si]--
					}
					pos++
				}
			}
		}
	}
	return nil
}

// blockShiftOrder 返回工作块内的班次推进顺序（单向、不可逆）。
//
// 休息后第一天上「晚」的班，逐步提前，休假前上「早」的班：
//
//	[中班, 早班] → 块形态「中中中 早早早」
//
// 这与规则5（休假前早班、休假后晚班）天然一致。

func (pi *PlanInfo) blockShiftOrder() []string {
	if len(pi.Shifts) <= 2 && pi.Evening != "" && pi.Morning != "" && pi.Evening != pi.Morning {
		return []string{pi.Evening, pi.Morning}
	}
	// 多班次：按开始时间逆序（最晚 → 最早）单向推进
	out := make([]string, len(pi.Shifts))
	for i, s := range pi.Shifts {
		out[len(pi.Shifts)-1-i] = s
	}
	return out
}

// planBlockSegments 把长度为 L 的工作块按顺序切成 n 段，各段之和 = L。
//
// 段长参考 quota（该人各班次「还应排多少天」）按比例分配，
// 因此逐块消耗 quota 后，全天下来各班次天数自然趋于平均。
// 每段至少 1 天（天数不足时靠后的段可为 0）。
func planBlockSegments(L int, quota []int) []int {
	n := len(quota)
	seg := make([]int, n)
	if L <= 0 || n == 0 {
		return seg
	}
	remain := L
	remainQ := 0
	for _, q := range quota {
		if q > 0 {
			remainQ += q
		}
	}
	for i := 0; i < n; i++ {
		if i == n-1 {
			seg[i] = remain
			break
		}
		want := remain / (n - i)
		if quota[i] <= 0 {
			// 该班次配额已用完 → 本块不再排它。
			// 典型场景：块只剩 1 天，而中班天数已达标 → 排早班更均衡。
			want = 0
		} else if remainQ > 0 {
			want = (quota[i]*remain + remainQ/2) / remainQ
		}
		// 块长 ≥2 时首段至少 1 天：保证形态是「休 中… 早… 休」，
		// 与规则5（休假后第一天晚班）一致；块长 1 时自由选择。
		minTake := 0
		if i == 0 && L >= 2 {
			minTake = 1
		}
		maxTake := remain - (n - 1 - i)
		if maxTake < minTake {
			maxTake = minTake
		}
		if want < minTake {
			want = minTake
		}
		if want > maxTake {
			want = maxTake
		}
		seg[i] = want
		remain -= want
		if quota[i] > 0 {
			remainQ -= quota[i]
			if remainQ < 0 {
				remainQ = 0
			}
		}
	}
	return seg
}

// pickBalancedSegments 在基础切分附近微调，压平每日各班次人数。
//
// 为什么需要：若只按「每人均衡」切分，所有人的块会趋于同步——
// 月初大家都在块头（全中班）、月末都在块尾（全早班），
// 于是出现「某天早班 0 人、某天中班 0 人」这种极端分布，
// 直接触发「每班最少人数」违规。
//
// 做法：在基础切分点 ±2 范围内搜索，选「当天该班次已有人数」最少的方案；
// 同时对偏离基础值加二次惩罚，避免为了错峰而破坏班次均衡。
func (pi *PlanInfo) pickBalancedSegments(L int, base []int, idxs []int, load []map[string]int, order []string) []int {
	if len(base) < 2 || L <= 0 {
		return base
	}
	// 只调【第 0 段】长度（单自由度）。
	//
	// 曾尝试对全部 n-1 个切分点做坐标下降，想给三班制更多自由度，
	// 但实测是负优化：三班制合格组合从 14 掉到 9，晚班甚至被排成 0 人
	// ——多个自由度互相追逐「当前 load 最小」，反而把班次挤到一侧。
	// 两班制下第 1 段恒等于余数，本来就是全自由度，无需扩展。
	// 块长 ≥2 时首段至少 1 天：保证块形态是「休 中/晚… 早… 休」，
	// 即休假后第一天必然是晚班（规则5）。
	// 必须与 planBlockSegments 的 minTake 保持一致 —— 少了这道约束，
	// 微调会把首段压成 0 天，块直接从早班开局，规则5 立刻破功
	// （实测 2026-12 出现「休假后非晚班」1 处）。
	minFirst := 0
	if L >= 2 {
		minFirst = 1
	}
	best, bestScore := base, -1
	for delta := -2; delta <= 2; delta++ {
		cand := make([]int, len(base))
		copy(cand, base)
		cand[0] = base[0] + delta
		if cand[0] < minFirst || cand[0] > L {
			continue
		}
		remain := L - cand[0]
		if len(cand) == 2 {
			cand[1] = remain
		} else {
			m := len(cand) - 1
			for i := 1; i < len(cand); i++ {
				cand[i] = remain / m
				if i == len(cand)-1 {
					cand[i] = remain - (remain/m)*(m-1)
				}
			}
		}
		// 该方案下，块内每天的「同班次已有人数」之和，越小越均衡
		score := 0
		pos := 0
		for si, cnt := range cand {
			for c := 0; c < cnt && pos < len(idxs); c++ {
				dayIdx := idxs[pos]
				if si < len(order) {
					score += load[dayIdx][order[si]]
				}
				pos++
			}
		}
		// 偏离惩罚：优先小调整，避免破坏每人班次均衡
		score += delta * delta * 2
		if bestScore < 0 || score < bestScore {
			bestScore = score
			best = cand
		}
	}
	return best
}

// applyAdjacencyRules 软约束优化（规则5）：
// 休假前一天尽量排早班、休假后第一天尽量排晚班。
// 只在「不破坏每班最少人数」的前提下做交换，避免按下葫芦浮起瓢。
// balanceDailyShiftMix 压平「每日各班次人数」的比例。
//
// 为什么需要：休息日已按人数均匀铺开（每天上班人数恒定），
// 但块内切分点是按【块长比例】定的，而月初/月末存在跨月残块
// （上月延续导致长度 1~3 天），这些残块的切分点与全局轮转错位，
// 于是出现某天「1 早 3 中」这类失衡（11 月实测 3/30 天）。
//
// 修法：只移动【块内的切分点】，绝不单点翻转。
// 通用支持 N 个班次（两班制 [中,早] 只是 N=2 的特例）：
//
//	块形态恒为 [晚×a, 中×b, 早×c]，与 blockShiftOrder 一致（块内单向推进）：
//	  · 段 j 人太多 → 把该段【最后一天】推到下一段 j+1
//	  · 段 j 人太少 → 把下一段 j+1 的【第一天】拉回段 j
//	两种操作都只在相邻段之间搬运，保持块内单向（休→晚→中→早→休），不会倒班。
func (pi *PlanInfo) balanceDailyShiftMix(plan map[string]map[string]string, rotating []PlanPerson, days []time.Time) {
	order := pi.blockShiftOrder()
	n := len(order)
	if n < 2 || len(days) == 0 {
		return
	}
	names := make([]string, 0, len(rotating))
	for _, p := range rotating {
		names = append(names, p.Name)
	}
	if len(names) == 0 {
		return
	}
	idxOf := map[string]int{}
	for i, s := range order {
		idxOf[s] = i
	}
	minPer := pi.Rule.MinPerShift
	absv := func(v int) int {
		if v < 0 {
			return -v
		}
		return v
	}
	// 规则5（休假前后班次）是软约束，但既然能不破坏就别破坏。
	// newIdx 是搬运后该人当天的班次序号：
	//   明天休息 → 今天必须是最后一个班次（早班）；昨天休息 → 必须是第一个（晚班）。
	// 零和交换属于「可选优化」，遇到会破坏该规则的人直接跳过即可，
	// 没必要为了压平差额去牺牲休假前后的班次形态。
	adjacencyOK := func(nm string, newIdx int, prevK, nextK string) bool {
		if pi.Rule.RequireMorningBeforeRest && nextK != "" &&
			isRestShift(lookPlan(plan, nextK, nm)) && newIdx != n-1 {
			return false
		}
		if pi.Rule.RequireEveningAfterRest && prevK != "" &&
			isRestShift(lookPlan(plan, prevK, nm)) && newIdx != 0 {
			return false
		}
		return true
	}

	// 每人各班次已排天数。挑人时按它排序，别总拿同一批人开刀。
	//
	// 为什么必须看这个：每日「早≥中」与每人「早=中」并不总是一致的——
	// 例如 7 人出勤 20 天，每天上班 5 人时全天需要 早3/中2，
	// 全月早班人日必然多于中班，谁都做不到严格 10/10。
	// 但若每次都按名单顺序挑第一个可动的人，差额会全压在同两个人身上
	// （实测员工01/07 被推成 早15/中5，差 10）。
	// 改成「优先搬该班次天数最少的人」，差额就能摊到所有人头上。
	tally := map[string][]int{}
	for _, nm := range names {
		tally[nm] = make([]int, n)
	}
	for _, d := range days {
		k := dateKey(d)
		for _, nm := range names {
			if j, ok := idxOf[lookPlan(plan, k, nm)]; ok {
				tally[nm][j]++
			}
		}
	}

	// 单遍扫描。曾尝试多轮（改动第 k 天会影响 k±1 天谁可动），
	// 但实测会在紧绷场景下震荡，把原本合格的日子又推歪（N=12 三班制反而退化），
	// 因此固定只扫一遍。
	{
		for i, d := range days {
			k := dateKey(d)
			prevK, nextK := "", ""
			if i > 0 {
				prevK = dateKey(days[i-1])
			}
			if i+1 < len(days) {
				nextK = dateKey(days[i+1])
			}

			// 每轮只动 1 人，改完立即重算；上限给足，靠 moved 提前退出
			for round := 0; round < len(names)*n; round++ {
				cnt := make([]int, n)
				total := 0
				for _, nm := range names {
					if j, ok := idxOf[lookPlan(plan, k, nm)]; ok {
						cnt[j]++
						total++
					}
				}
				if total < 2 {
					break
				}

				// 目标：各班次均分，不能整除时多出的给【靠后】的班次。
				// order 是从「晚/中」到「早」推进，靠后即更靠近早班一侧，
				// 满足业务要求「不对等时早班人数 >= 中班」。
				target := make([]int, n)
				base := total / n
				extra := total % n
				for j := range target {
					target[j] = base
					if j >= n-extra {
						target[j]++
					}
				}

				// 只处理【相邻段】之间的搬运，方向由本段的盈亏决定：
				// 段 j 人多 → 往后推（j → j+1）；段 j 人少 → 从前一段拉（j+1 → j）。
				//
				// 曾放宽为「本段或邻段任一偏离目标就搬」，结果在紧绷场景下
				// 反复来回搬、越搬越歪（三班制合格组合从 14 掉到 9），已回退。
				//
				// 候选人不取「第一个可动的」，而是取【最需要这个班次】的人：
				// 推进时优先选后段天数最少的人，回退时优先选前段天数最少的人。
				moved := false
				for j := 0; j < n-1 && !moved; j++ {
					if cnt[j] > target[j] {
						// 段 j 人太多 → 把它的【最后一天】推到段 j+1。
						if minPer > 0 && cnt[j]-1 < minPer {
							continue // 搬走会让本段跌破每班最少人数
						}
						bestKey, bestNm := 1<<30, ""
						for _, nm := range names {
							if lookPlan(plan, k, nm) != order[j] {
								continue
							}
							if nextK != "" && lookPlan(plan, nextK, nm) == order[j] {
								continue // 后面还是本段 → 不是最后一天
							}
							if !adjacencyOK(nm, j+1, prevK, nextK) {
								continue // 会破坏休假前后班次
							}
							if key := tally[nm][j+1] - tally[nm][j]; key < bestKey {
								bestKey, bestNm = key, nm
							}
						}
						if bestNm != "" {
							setPlan(plan, k, bestNm, order[j+1])
							tally[bestNm][j]--
							tally[bestNm][j+1]++
							moved = true
						}
					} else if cnt[j] < target[j] {
						// 段 j 人太少 → 把段 j+1 的【第一天】拉回段 j。
						if minPer > 0 && cnt[j+1]-1 < minPer {
							continue
						}
						bestKey, bestNm := 1<<30, ""
						for _, nm := range names {
							if lookPlan(plan, k, nm) != order[j+1] {
								continue
							}
							if prevK != "" && lookPlan(plan, prevK, nm) == order[j+1] {
								continue // 前面还是本段 → 不是第一天
							}
							if !adjacencyOK(nm, j, prevK, nextK) {
								continue // 会破坏休假前后班次
							}
							if key := tally[nm][j] - tally[nm][j+1]; key < bestKey {
								bestKey, bestNm = key, nm
							}
						}
						if bestNm != "" {
							setPlan(plan, k, bestNm, order[j])
							tally[bestNm][j+1]--
							tally[bestNm][j]++
							moved = true
						}
					}
				}
				if !moved {
					// 当日各班人数已达标，但【个人】班次天数可能仍不均衡
					// （例如 7 人时全天需要 早3/中2，谁都不可能严格 10/10，
					//   差额本该摊到每个人头上，却常集中在个别人身上）。
					//
					// 做一次「零和交换」：一人从段 j 推进到 j+1，另一人从段 j+1 拉回段 j。
					// 当天各班人数不变（不破坏每班最少人数），
					// 但两人的天数此消彼长，整体差距缩小。
					for j := 0; j < n-1 && !moved; j++ {
						// 推进候选：段 j 的段尾，取「后段相对最少」者（d 最大）
						pushD, pushNm := -1<<30, ""
						for _, nm := range names {
							if lookPlan(plan, k, nm) != order[j] {
								continue
							}
							if nextK != "" && lookPlan(plan, nextK, nm) == order[j] {
								continue
							}
							if !adjacencyOK(nm, j+1, prevK, nextK) {
								continue
							}
							if d := tally[nm][j] - tally[nm][j+1]; d > pushD {
								pushD, pushNm = d, nm
							}
						}
						if pushNm == "" {
							continue
						}
						// 拉回候选：段 j+1 的段首，取「前段相对最少」者（d 最小）
						pullD, pullNm := 1<<30, ""
						for _, nm := range names {
							if nm == pushNm {
								continue
							}
							if lookPlan(plan, k, nm) != order[j+1] {
								continue
							}
							if prevK != "" && lookPlan(plan, prevK, nm) == order[j+1] {
								continue
							}
							if !adjacencyOK(nm, j, prevK, nextK) {
								continue
							}
							if d := tally[nm][j] - tally[nm][j+1]; d < pullD {
								pullD, pullNm = d, nm
							}
						}
						if pullNm == "" {
							continue
						}
						// 判据用 min-max，而不是「总差变小」：
						// 全天早班人日多于中班时，「早-中」的总差是守恒量，
						// 把差额从 A 转给 B，总差一点没少（A 减 2、B 加 2）。
						// 真正要压的是【最大】那一个人的差：交换后两人的
						// 最大 |差| 必须严格小于交换前的最大 |差|。
						//
						// 这里曾写成两条独立门槛，其中
						//   absv(pushD-2) >= absv(pullD) → 跳过
						// 要求「推进者搬完后比拉回者【原本】还平」，过严：
						// 实测 30 天/22 出勤（6 人）里 pushD=8、pullD=-6，
						// 交换后是 6 与 -4，最大差 8→6 明明是改善却被拦下，
						// 于是班次差长期卡在 6（线上带固定班人员时到 8）。
						// 改成标准 min-max 后该场景能继续收敛。
						oldMax := absv(pushD)
						if a := absv(pullD); a > oldMax {
							oldMax = a
						}
						newMax := absv(pushD - 2)
						if a := absv(pullD + 2); a > newMax {
							newMax = a
						}
						if newMax >= oldMax {
							continue // 最大那一头的偏斜没变小，不值得动
						}
						setPlan(plan, k, pushNm, order[j+1])
						tally[pushNm][j]--
						tally[pushNm][j+1]++
						setPlan(plan, k, pullNm, order[j])
						tally[pullNm][j+1]--
						tally[pullNm][j]++
						moved = true
					}
				}
				if !moved {
					break // 已平衡，或无人可动
				}
			}
		}
	}
	// 收尾：零和交换收敛遍。
	//
	// 前面每轮是「当天搬运优先 + 至多一次零和交换」，很多跨天的人均偏斜没摊开
	// （30 天/22 出勤下实测每轮只成功 1 次交换）。这里在不改变【任何一天各班人数】
	// 的前提下，反复寻找「把偏斜最严重的人往均衡方向推」的两人互换并立即执行，
	// 直到没有可改善的交换为止。
	//
	// 安全性：每次都是段 j 一人↔段 j+1 一人对换，当天各班人数恒定，
	// 绝不会触发「每班最少人数」违规，也不会破坏块内单向
	// （候选限定在段尾/段首，且经 adjacencyOK 校验）。由于每次交换都让
	// 参与两人的最大 |班次差| 严格变小，偏斜量有下界，循环必然终止。
	for {
		bestGain := 0
		var bk, bPush, bPull string
		var bj int
		for j := 0; j < n-1; j++ {
			for i, d := range days {
				k := dateKey(d)
				prevK, nextK := "", ""
				if i > 0 {
					prevK = dateKey(days[i-1])
				}
				if i+1 < len(days) {
					nextK = dateKey(days[i+1])
				}
				// 推进候选：段 j 段尾（d 最大）
				pushD, pushNm := -1<<30, ""
				for _, nm := range names {
					if lookPlan(plan, k, nm) != order[j] {
						continue
					}
					if nextK != "" && lookPlan(plan, nextK, nm) == order[j] {
						continue
					}
					if !adjacencyOK(nm, j+1, prevK, nextK) {
						continue
					}
					if dd := tally[nm][j] - tally[nm][j+1]; dd > pushD {
						pushD, pushNm = dd, nm
					}
				}
				if pushNm == "" {
					continue
				}
				// 拉回候选：段 j+1 段首（d 最小）
				pullD, pullNm := 1<<30, ""
				for _, nm := range names {
					if nm == pushNm {
						continue
					}
					if lookPlan(plan, k, nm) != order[j+1] {
						continue
					}
					if prevK != "" && lookPlan(plan, prevK, nm) == order[j+1] {
						continue
					}
					if !adjacencyOK(nm, j, prevK, nextK) {
						continue
					}
					if dd := tally[nm][j] - tally[nm][j+1]; dd < pullD {
						pullD, pullNm = dd, nm
					}
				}
				if pullNm == "" {
					continue
				}
				oldMax := absv(pushD)
				if a := absv(pullD); a > oldMax {
					oldMax = a
				}
				newMax := absv(pushD - 2)
				if a := absv(pullD + 2); a > newMax {
					newMax = a
				}
				if g := oldMax - newMax; g > bestGain {
					bestGain, bk, bPush, bPull, bj = g, k, pushNm, pullNm, j
				}
			}
		}
		if bestGain <= 0 {
			break
		}
		setPlan(plan, bk, bPush, order[bj+1])
		tally[bPush][bj]--
		tally[bPush][bj+1]++
		setPlan(plan, bk, bPull, order[bj])
		tally[bPull][bj+1]--
		tally[bPull][bj]++
	}

	// —— 跨天兜底修复：消除「某班次跌破最少人数」的死角 ——
	//
	// 前面的搬运全部限制在【同一天内】的相邻段之间，遇到多约束死角就无解。
	// 典型死角（线上实测，2026-10）：某天「1 中 + 3 早」，需要从早班拉 1 人去中班，
	// 但三名早班候选全部被挡 ——
	//   · 甲：次日休息 → 规则5 要求今天必须早班（休假前须早班）；
	//   · 乙/丙：前一天也是早班 → 不是段首，跨段搬运会破坏块内单向（倒退班）。
	// 此时【天内无解】，但【跨天有解】：把相邻天多出来的中班人换过来即可。
	//
	// 做法：找相邻天 d2，若 d2 有「多余的中段(靠前段)」而 d1 恰缺该段，
	// 则找同一名倒班人员 p，满足：
	//   · p 在 d1 上班且班次可退（非当天最早段边界）、在 d2 上班；
	//   · 把 p 在 d1 的班次往靠前段调、在 d2 的班次往靠后段调后，
	//     两天各班人数都不跌破下限，且不破坏块内单向与规则5。
	// 用「两天整体违规量下降」作为判据，保证收敛（严格递减）。
	pi.repairShiftShortageCrossDay(plan, rotating, days, order, minPer)
}

// repairShiftShortageCrossDay 跨天修复「班次人数不足」死角。
//
// 为什么需要（线上实测 2026-10 多需求场景）：
//
//	balanceDailyShiftMix 的搬运全部限制在【同一天内】的相邻段之间，
//	遇到「规则5 + 块内单向」双重约束时无解。典型死角：
//	  某天「1 中 + 3 早」，需从早班拉 1 人去中班，但三名早班候选全被挡——
//	    · 甲：次日休息 → 规则5「休假前须早班」，今天不能改中班；
//	    · 乙/丙：前一天也是早班 → 不是段首，跨段搬会破坏块内单向（倒退班）。
//	  天内无解，但【跨天有解】：把相邻天「多出来的中班人」换过来即可。
//
// 算法：反复寻找一次「两日交换」使【两天的总缺口量严格下降】，直至无改善。
// 一次交换定义为同一名倒班人员 p 在相邻两天 di / dj 之间：
//
//	p 在 di 的班次 a ⟷ p 在 dj 的班次 b（两人次配额互换）
//
// 等价于把 p 的班次段位在两天间重新分配。交换后要求：
//   - 两天各班倒班人数都不跌破下限（或不比原来更差）；
//   - 不破坏块内单向（monoOK）与规则5（adjOK）。
//
// 因为每轮总缺口严格下降，迭代必然终止。达标场景（总缺口=0）首轮即返回，零副作用。
func (pi *PlanInfo) repairShiftShortageCrossDay(plan map[string]map[string]string, rotating []PlanPerson, days []time.Time, order []string, minPer int) {
	n := len(order)
	if n < 2 || minPer <= 0 || len(days) < 2 || len(rotating) == 0 {
		return
	}
	idxOf := map[string]int{}
	for i, s := range order {
		idxOf[s] = i
	}

	// 某天的各班倒班人数
	countDay := func(k string) []int {
		c := make([]int, n)
		for _, p := range rotating {
			if j, ok := idxOf[lookPlan(plan, k, p.Name)]; ok {
				c[j]++
			}
		}
		return c
	}
	// 缺口量
	deficit := func(c []int) int {
		s := 0
		for j := 0; j < n; j++ {
			if c[j] < minPer {
				s += minPer - c[j]
			}
		}
		return s
	}
	// 块内单向：p 在 di 改为 newIdx 后，「前序最近工作日段号 ≤ newIdx ≤ 后续最近工作日段号」
	monoOK := func(p PlanPerson, di, newIdx int) bool {
		prevI, nextI := -1, -1
		for i := di - 1; i >= 0; i-- {
			v := lookPlan(plan, dateKey(days[i]), p.Name)
			if j, ok := idxOf[v]; ok {
				prevI = j
				break
			}
			if isRestShift(v) {
				break
			}
		}
		for i := di + 1; i < len(days); i++ {
			v := lookPlan(plan, dateKey(days[i]), p.Name)
			if j, ok := idxOf[v]; ok {
				nextI = j
				break
			}
			if isRestShift(v) {
				break
			}
		}
		if prevI >= 0 && newIdx < prevI {
			return false
		}
		if nextI >= 0 && newIdx > nextI {
			return false
		}
		return true
	}
	// 规则5：休假前一天须为末段、休假后第一天须为首段
	adjOK := func(p PlanPerson, di, newIdx int) bool {
		prevK, nextK := "", ""
		if di > 0 {
			prevK = dateKey(days[di-1])
		}
		if di+1 < len(days) {
			nextK = dateKey(days[di+1])
		}
		if pi.Rule.RequireMorningBeforeRest && nextK != "" &&
			isRestShift(lookPlan(plan, nextK, p.Name)) && newIdx != n-1 {
			return false
		}
		if pi.Rule.RequireEveningAfterRest && prevK != "" &&
			isRestShift(lookPlan(plan, prevK, p.Name)) && newIdx != 0 {
			return false
		}
		return true
	}

	// 迭代：每轮挑一次最优交换（总缺口下降最多），执行后进入下一轮。
	for iter := 0; iter < len(days)*len(rotating)+1; iter++ {
		cur := make([][]int, len(days))
		total := 0
		for i := range days {
			cur[i] = countDay(dateKey(days[i]))
			total += deficit(cur[i])
		}
		if total == 0 {
			return
		}

		bestGain := 0
		bestI, bestJ, bestNewI, bestNewJ := -1, -1, -1, -1
		var bestP PlanPerson

		for i := 0; i < len(days); i++ {
			if deficit(cur[i]) == 0 {
				continue // 该天已达标
			}
			curI, okI := 0, false
			// 该天缺人的段集合
			for tgt := 0; tgt < n; tgt++ {
				if cur[i][tgt] >= minPer {
					continue // 该段不缺
				}
				// 尝试从相邻天 j 引入 p：p 在 j 天处于某段 srcJ，
				// 在 i 天处于某段 srcI；把 p 在 j 的段改为 tgt 不可能跨天生效，
				// 故改为「p 在 i 的段改为 tgt」，同时把 p 在 j 的段做反向调整保持均衡。
				for _, p := range rotating {
					si, ok := idxOf[lookPlan(plan, dateKey(days[i]), p.Name)]
					if !ok || si == tgt {
						continue
					}
					if !monoOK(p, i, tgt) {
						continue
					}
					if !adjOK(p, i, tgt) {
						continue
					}
					// p 在 i 改到 tgt 后，原段 si 若跌破下限，需要用 j 天补偿：
					// 找 j = i±1，把 p 在 j 的班次从某段改为 si（补回），
					// 且 j 天原段不能因此跌破下限。
					for _, j := range []int{i - 1, i + 1} {
						if j < 0 || j >= len(days) {
							continue
						}
						sj, okj := idxOf[lookPlan(plan, dateKey(days[j]), p.Name)]
						if !okj || sj == si {
							continue
						}
						if !monoOK(p, j, si) {
							continue
						}
						if !adjOK(p, j, si) {
							continue
						}
						// 模拟两天变化
						di := append([]int{}, cur[i]...)
						di[si]--
						di[tgt]++
						dj := append([]int{}, cur[j]...)
						dj[sj]--
						dj[si]++
						newDef := deficit(di) + deficit(dj)
						oldDef := deficit(cur[i]) + deficit(cur[j])
						if newDef >= oldDef {
							continue
						}
						if g := oldDef - newDef; g > bestGain {
							bestGain = g
							bestI, bestJ = i, j
							bestNewI, bestNewJ = tgt, si
							bestP = p
						}
					}
					_ = curI
					_ = okI
				}
			}
		}

		if bestGain <= 0 || bestP.Name == "" || bestI < 0 || bestJ < 0 {
			return // 无改善空间
		}
		// 落子：p 在 i 天 → order[bestNewI]，在 j 天 → order[bestNewJ]
		setPlan(plan, dateKey(days[bestI]), bestP.Name, order[bestNewI])
		setPlan(plan, dateKey(days[bestJ]), bestP.Name, order[bestNewJ])
	}
}

func (pi *PlanInfo) applyAdjacencyRules(plan map[string]map[string]string, rotating []PlanPerson, days []time.Time, res *GenResult) {
	if pi.Morning == "" || pi.Evening == "" || pi.Morning == pi.Evening {
		return
	}
	wantBefore := pi.Rule.RequireMorningBeforeRest
	wantAfter := pi.Rule.RequireEveningAfterRest
	if !wantBefore && !wantAfter {
		return
	}

	nameSet := map[string]PlanPerson{}
	for _, p := range rotating {
		nameSet[p.Name] = p
	}

	for _, d := range days {
		k := dateKey(d)

		// 统计当天各班次人数（仅倒班人员）
		count := map[string]int{}
		byShift := map[string][]string{}
		for _, p := range rotating {
			sh := lookPlan(plan, k, p.Name)
			if isRestShift(sh) {
				continue
			}
			count[sh]++
			byShift[sh] = append(byShift[sh], p.Name)
		}
		if len(count) == 0 {
			continue
		}

		// 需要调整的人：次日休假 → 今天应早班；昨日休假 → 今天应晚班
		target := map[string]string{} // name → 期望班次
		for _, p := range rotating {
			cur := lookPlan(plan, k, p.Name)
			if isRestShift(cur) {
				continue
			}
			if wantBefore {
				nk := dateKey(d.AddDate(0, 0, 1))
				if !d.AddDate(0, 0, 1).After(pi.Last) && isRestShift(lookPlan(plan, nk, p.Name)) {
					target[p.Name] = pi.Morning
				}
			}
			if wantAfter {
				pk := dateKey(d.AddDate(0, 0, -1))
				if !d.AddDate(0, 0, -1).Before(pi.First) && isRestShift(lookPlan(plan, pk, p.Name)) {
					target[p.Name] = pi.Evening
				}
			}
		}

		// 逐个尝试：直接改（若原班次人数充裕）
		for name, want := range target {
			cur := lookPlan(plan, k, name)
			if cur == want {
				continue
			}
			// 原班次改后仍不少于下限 → 直接改
			if pi.Rule.MinPerShift <= 0 || count[cur]-1 >= pi.Rule.MinPerShift {
				count[cur]--
				count[want]++
				setPlan(plan, k, name, want)
				continue
			}
			// 否则尝试与目标班次的人对调
			swapped := false
			for _, other := range byShift[want] {
				otherCur := lookPlan(plan, k, other)
				if otherCur == want && (pi.Rule.MinPerShift <= 0 || count[otherCur]-1 >= pi.Rule.MinPerShift) && other != name {
					// other 改到 cur，name 改到 want
					setPlan(plan, k, other, cur)
					setPlan(plan, k, name, want)
					swapped = true
					break
				}
			}
			if !swapped {
				res.Warnings = append(res.Warnings,
					fmt.Sprintf("%s %s 无法调整为「%s」（会低于每班最少 %d 人），已在违规明细中提示",
						k, name, want, pi.Rule.MinPerShift))
			}
		}
	}
}


// enforceSpecialRest 最终强制阶段：特殊休息日上，无论中间阶段如何赋值，都将相关人员还原为休息。
// 与 enforceLocks 同机制，保证「全员休息」不被后续排班/补给阶段覆盖。
func (pi *PlanInfo) enforceSpecialRest(plan map[string]map[string]string, forcedRest map[string][]string) []string {
	var notes []string
	for k, names := range forcedRest {
		for _, name := range names {
			if !isRestShift(lookPlan(plan, k, name)) {
				setPlan(plan, k, name, RestShift)
				notes = append(notes, fmt.Sprintf("%s 为特殊休息日，%s 已强制还原为休息", k, name))
			}
		}
	}
	return notes
}
