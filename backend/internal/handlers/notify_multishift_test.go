package handlers

import (
	"fmt"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"

	"shiftworkbench/internal/db"
	"shiftworkbench/internal/models"
)

// setupMultiShiftDB 建一个内存库并置为全局 DB（测试之间各自独立）。
func setupMultiShiftDB(t *testing.T) {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())
	d, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.MigrateAll(d); err != nil {
		t.Fatal(err)
	}
	db.DB = d
}

func peoJSON(names ...string) string {
	b := "["
	for i, n := range names {
		if i > 0 {
			b += ","
		}
		b += `"` + n + `"`
	}
	return b + "]"
}

// TestParseTaskShifts 解析：单值 / 多值 / 去重 / 空。
func TestParseTaskShifts(t *testing.T) {
	cases := []struct {
		in   string
		want []string
	}{
		{"早班", []string{"早班"}},
		{"全员", []string{"全员"}},
		{"早班,中班", []string{"早班", "中班"}},
		{"早班, 中班 ,晚班", []string{"早班", "中班", "晚班"}},
		{"早班,早班", []string{"早班"}},
		{"", nil},
		{"  ", nil},
	}
	for _, c := range cases {
		got := parseTaskShifts(c.in)
		if len(got) != len(c.want) {
			t.Errorf("parseTaskShifts(%q) = %v, want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("parseTaskShifts(%q) = %v, want %v", c.in, got, c.want)
				break
			}
		}
	}
}

// TestShiftDisplay 多班次用顿号连接。
func TestShiftDisplay(t *testing.T) {
	if got := shiftDisplay("早班,中班"); got != "早班、中班" {
		t.Errorf("shiftDisplay = %q, want 早班、中班", got)
	}
	if got := shiftDisplay("早班"); got != "早班" {
		t.Errorf("shiftDisplay = %q, want 早班", got)
	}
}

// TestMultiShiftPeople 多班次任务的 @ 名单 = 各班次当班人并集（去重）。
func TestMultiShiftPeople(t *testing.T) {
	setupMultiShiftDB(t)
	today := time.Now().Format("2006-01-02")
	db.DB.Create(&models.User{Name: "甲", Username: "u1", InGroup: true, Mobile: "13800000001"})
	db.DB.Create(&models.User{Name: "乙", Username: "u2", InGroup: true, Mobile: "13800000002"})
	db.DB.Create(&models.User{Name: "丙", Username: "u3", InGroup: true, Mobile: "13800000003"})
	db.DB.Create(&models.User{Name: "丁", Username: "u4", InGroup: true, Mobile: "13800000004"})
	// 早班：甲、乙；中班：乙、丙（乙重叠）；晚班：丁
	db.DB.Create(&models.Schedule{Date: today, Shift: "早班", People: peoJSON("甲", "乙")})
	db.DB.Create(&models.Schedule{Date: today, Shift: "中班", People: peoJSON("乙", "丙")})
	db.DB.Create(&models.Schedule{Date: today, Shift: "晚班", People: peoJSON("丁")})
	onDuty := todayOnDuty(nil)

	// 早班+中班：应为 甲、乙、丙（乙只出现一次）
	got := taskShiftPeople(models.Task{Shift: "早班,中班"}, onDuty, nil)
	set := map[string]int{}
	for _, p := range got {
		set[p]++
	}
	for _, n := range []string{"甲", "乙", "丙"} {
		if set[n] != 1 {
			t.Errorf("多班次名单应含且仅一次 %s，实际 %v", n, got)
		}
	}
	if set["丁"] != 0 {
		t.Errorf("多班次名单不应含未选班次的丁，实际 %v", got)
	}

	// 早晚兼容：早班+晚班
	got2 := taskShiftPeople(models.Task{Shift: "早晚"}, onDuty, nil)
	set2 := map[string]bool{}
	for _, p := range got2 {
		set2[p] = true
	}
	for _, n := range []string{"甲", "乙", "丁"} {
		if !set2[n] {
			t.Errorf("早晚名单应含 %s，实际 %v", n, got2)
		}
	}
	if set2["丙"] {
		t.Errorf("早晚名单不应含中班专有的丙，实际 %v", got2)
	}
}

// TestHydrateLogUserNames 历史工号记录按 UserID 补成姓名；系统(0)与未知用户保留原值。
func TestHydrateLogUserNames(t *testing.T) {
	setupMultiShiftDB(t)
	db.DB.Create(&models.User{Name: "云昌恒", Username: "3275"})
	db.DB.Create(&models.User{Name: "戴琼熙", Username: "3276"})
	list := []models.Log{
		{UserID: 1, UserName: "3275", Action: "完成任务: 巡检仓库"},
		{UserID: 2, UserName: "3276", Action: "登录系统"},
		{UserID: 0, UserName: "系统", Action: "自动清理审计日志"},
		{UserID: 999, UserName: "ghost", Action: "未知用户操作"},
	}
	hydrateLogUserNames(list)
	if list[0].UserName != "云昌恒" {
		t.Errorf("工号应补成姓名，实际 %q", list[0].UserName)
	}
	if list[1].UserName != "戴琼熙" {
		t.Errorf("工号应补成姓名，实际 %q", list[1].UserName)
	}
	if list[2].UserName != "系统" {
		t.Errorf("系统操作应保留原值，实际 %q", list[2].UserName)
	}
	if list[3].UserName != "ghost" {
		t.Errorf("未知用户应保留原值，实际 %q", list[3].UserName)
	}
}

// TestAddLogUsesName 新增日志操作人统一写姓名（即使传入的是工号）。
func TestAddLogUsesName(t *testing.T) {
	setupMultiShiftDB(t)
	db.DB.Create(&models.User{Name: "云昌恒", Username: "3275"})
	addLog(nil, 1, "3275", "完成任务: 测试")
	var l models.Log
	if err := db.DB.Order("id desc").First(&l).Error; err != nil {
		t.Fatal(err)
	}
	if l.UserName != "云昌恒" {
		t.Errorf("addLog 操作人应为姓名，实际 %q", l.UserName)
	}
}
