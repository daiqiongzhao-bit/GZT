package handlers

import (
	"fmt"
	"testing"
	"time"

	"shiftworkbench/internal/db"
	"shiftworkbench/internal/models"
)

// maxWorkRunOf 返回某人在整月 plan 中的最长连续上班天数（rest 仅指 RestShift）。
func maxWorkRunOf(plan map[string]map[string]string, name string, days []time.Time) int {
	best, cur := 0, 0
	for _, d := range days {
		if isRestShift(lookPlan(plan, dateKey(d), name)) {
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

// TestEnforceWorkStreakBreaksLongRun 直接验证 enforceWorkStreak 的硬约束：
// 即便 assignRestDays 把 6 天以上的长班次排了出来，本函数也应把所有人的
// 最长连续上班压到 ≤ maxWork，且每人总休息天数守恒（不增不减）。
//
// 用 MinPerShift=0 隔离规则7，单独测「连续上班上限」这一个数学校验。
func TestEnforceWorkStreakBreaksLongRun(t *testing.T) {
	setupPlanDB(t, staff{"甲", "A001"})
	db.DB.Create(&models.ShiftRule{
		DeptID: 1, MinPerShift: 0, MonthWorkDays: 22,
		MaxRestStreak: 3, MaxWorkStreak: 6,
	})

	pi := buildPlanInfo(1, 2026, 10, nil)
	days := daysInRange(pi.First, pi.Last)
	rotating := []PlanPerson{}
	for _, p := range pi.People {
		if !p.IsFixed() {
			rotating = append(rotating, p)
		}
	}

	// 手工构造：甲 月初连上 7 天，之后每 7 天休 1 天（共 4 休，全部堆在月初之后），
	// 形成一条 26 天的超长连续上班段。
	plan := map[string]map[string]string{}
	for _, d := range days {
		plan[dateKey(d)] = map[string]string{}
	}
	for i, d := range days {
		k := dateKey(d)
		if i < 7 {
			plan[k]["甲"] = PendingShift // 连上 7 天
			continue
		}
		if (i-7)%7 == 0 {
			plan[k]["甲"] = RestShift // 之后每 7 天休 1 天（4 休）
		} else {
			plan[k]["甲"] = PendingShift
		}
	}

	// 断言前置：构造确实含一条 >6 的连续上班段
	if got := maxWorkRunOf(plan, "甲", days); got <= 6 {
		t.Fatalf("测试构造有误：前置应存在 >6 的长班次，实际最长 %d", got)
	}

	before := 0
	for _, d := range days {
		if isRestShift(lookPlan(plan, dateKey(d), "甲")) {
			before++
		}
	}

	pi.enforceWorkStreak(plan, rotating, days, 6)

	after := 0
	for _, d := range days {
		if isRestShift(lookPlan(plan, dateKey(d), "甲")) {
			after++
		}
	}
	// 休息总数守恒
	if before != after {
		t.Errorf("休息总数应守恒：前置 %d，后置 %d", before, after)
	}
	// 最长连续上班 ≤ 6
	if got := maxWorkRunOf(plan, "甲", days); got > 6 {
		t.Errorf("enforceWorkStreak 后应无 >6 的长班次，实际最长 %d 天", got)
	}
}

// TestMaxWorkStreakForced 端到端验证：生成整月班表后，任何人都不得连上超过
// MaxWorkStreak（默认 6）天；且校验阶段不应再报 max_work_streak 违规。
func TestMaxWorkStreakForced(t *testing.T) {
	t.Run("多人_低出勤", func(t *testing.T) { runMaxWorkScenario(t, 8, 1, 18, 1) })
	t.Run("少人_高出勤", func(t *testing.T) { runMaxWorkScenario(t, 6, 1, 26, 2) })
	t.Run("不约束每班人数", func(t *testing.T) { runMaxWorkScenario(t, 6, 0, 26, 2) })
}

// runMaxWorkScenario 以 people 名倒班人员、shifts 个班次、MinPerShift、MonthWorkDays
// 配置生成班表，断言所有倒班人员最长连续上班 ≤ MaxWorkStreak(6)。
func runMaxWorkScenario(t *testing.T, people, minPerShift, monthWorkDays, shifts int) {
	t.Helper()
	staffList := make([]struct {
		Name  string
		EmpNo string
	}, 0, people)
	for i := 0; i < people; i++ {
		staffList = append(staffList, struct {
			Name  string
			EmpNo string
		}{string(rune('甲' + i)), fmt.Sprintf("A%03d", i+1)})
	}
	setupPlanDB(t, staffList...)
	// 仅保留 shifts 个班次，控制「每班最少人数」的紧凑程度
	if shifts < 4 {
		drop := []string{}
		for _, s := range []string{"早班", "中班", "晚班", "夜班"} {
			if len(drop) < 4-shifts {
				drop = append(drop, s)
			}
		}
		db.DB.Where("dept_id = ? AND name IN ?", 1, drop).Delete(&models.ShiftConfig{})
	}
	db.DB.Create(&models.ShiftRule{
		DeptID: 1, MinPerShift: minPerShift, MonthWorkDays: monthWorkDays,
		MaxRestStreak: 3, MaxWorkStreak: 6,
	})

	pi := buildPlanInfo(1, 2026, 10, nil)
	days := daysInRange(pi.First, pi.Last)
	res, err := pi.GeneratePlan()
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}

	rotating := map[string]bool{}
	for _, p := range pi.People {
		if !p.IsFixed() {
			rotating[p.Name] = true
		}
	}

	violated := false
	for _, v := range res.Violations {
		if v.Rule == "max_work_streak" {
			t.Errorf("出现连续上班超限（规则2 应为强制）: %s %s %s", v.Date, v.Person, v.Reason)
			violated = true
		}
	}
	if violated {
		return
	}
	// 逐一扫描：每人最长连续上班 ≤ 6
	for name := range rotating {
		if got := maxWorkRunOf(res.Plan, name, days); got > 6 {
			t.Errorf("%s 最长连续上班 %d 天，超过上限 6 天", name, got)
		}
	}
}

// TestMaxWorkStreakInfeasibleReported 真·数学冲突场景：
// 4 人、4 班次、每班最少 1 人 → 零冗余（maxRest=0），所有人被迫满月出勤，
// 连续上班 30 天远超上限 6。系统无法在不破坏规则7 的前提下满足规则2b，
// 必须如实上报违规，绝不能「静默成功」。
func TestMaxWorkStreakInfeasibleReported(t *testing.T) {
	setupPlanDB(t,
		staff{"甲", "A001"}, staff{"乙", "A002"},
		staff{"丙", "A003"}, staff{"丁", "A004"},
	)
	db.DB.Create(&models.ShiftRule{
		DeptID: 1, MinPerShift: 1, MonthWorkDays: 30,
		MaxRestStreak: 3, MaxWorkStreak: 6,
	})

	pi := buildPlanInfo(1, 2026, 10, nil)
	res, err := pi.GeneratePlan()
	if err != nil {
		t.Fatalf("生成失败: %v", err)
	}

	found := false
	for _, v := range res.Violations {
		if v.Rule == "max_work_streak" {
			found = true
		}
	}
	if !found {
		t.Errorf("零冗余场景下应如实上报「连续上班超限」违规，但未发现 max_work_streak 违规")
	}
}
