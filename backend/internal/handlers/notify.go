package handlers

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"shiftworkbench/internal/db"
	"shiftworkbench/internal/logger"
	"shiftworkbench/internal/models"

	"github.com/gin-gonic/gin"
)

// 企业微信群机器人通知：根据今日班表生成任务提醒，并 @ 当班人员（按手机号）

// todayOnDuty 今日各班次当班人员：shift -> [姓名]（scope>0 仅统计该部门班表）
// 「当班」口径（v0.8.0 起与需求对齐）：今日有排班且非休息的人员，
// 覆盖 早班/中班/晚班/夜班/早晚 等全部班次；休息班次不计入当班、不参与推送 @。
// v0.29.1：已冻结(frozen) / 休假(on_leave) 的账号即使仍留在班表里，也不计入当班、不参与 @。
func todayOnDuty(scope []uint) map[string][]string {
	today := time.Now().Format("2006-01-02")
	q := db.DB.Where("date = ?", today).Where("shift <> ?", "休息")
	if len(scope) > 0 {
		q = q.Where("dept_id IN ?", scope)
	}
	var schedules []models.Schedule
	q.Find(&schedules)
	inactive := inactiveUserNames() // 冻结/休假账号：一律不算当班
	byShift := map[string][]string{}
	for _, s := range schedules {
		var people []string
		if err := json.Unmarshal([]byte(s.People), &people); err != nil {
			continue
		}
		seen := map[string]bool{}
		for _, p := range people {
			if p == "" || seen[p] || inactive[p] {
				continue
			}
			seen[p] = true
			byShift[s.Shift] = append(byShift[s.Shift], p)
		}
	}
	return byShift
}

// inactiveUserNames 返回「已冻结」或「休假(on_leave)」账号的姓名 / 账号名集合。
// 这些账号禁止登录或不在岗，不应出现在任何「当班 / @」名单里（与 allUserNames 口径一致）。
func inactiveUserNames() map[string]bool {
	set := map[string]bool{}
	var users []models.User
	db.DB.Where("frozen = ? OR on_leave = ?", true, true).Find(&users)
	for _, u := range users {
		if u.Name != "" {
			set[u.Name] = true
		}
		if u.Username != "" {
			set[u.Username] = true
		}
	}
	return set
}

// allUserNames 「全员」任务的当班名单。排除：超级管理员（系统账号，如「系统管理员」）、
// 已冻结、以及休假（on_leave）人员——这些人不应出现在「当班/@」名单里。
// scope 为空=全部人员；否则为该批部门内人员。
func allUserNames(scope []uint) []string {
	q := db.DB.Model(&models.User{}).
		Where("role <> ?", models.RoleSuperAdmin).
		Where("frozen = ?", false).
		Where("on_leave = ?", false)
	if len(scope) > 0 {
		q = q.Where("dept_id IN ?", scope)
	}
	var names []string
	q.Order("id asc").Pluck("name", &names)
	seen := map[string]bool{}
	out := names[:0]
	for _, n := range names {
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	return out
}

// parseTaskShifts 把任务班次字段解析为班次名列表。
// 兼容：
//   - 新版多班次：逗号分隔，如 "早班,中班"
//   - 旧版单值：全员/早晚/早班/中班/晚班/夜班/自定义班次
//
// 空值或纯逗号返回 nil。
func parseTaskShifts(shift string) []string {
	if strings.TrimSpace(shift) == "" {
		return nil
	}
	parts := strings.Split(shift, ",")
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// shiftDisplay 把班次字段转成界面/消息可读文案：多班次用顿号连接。
func shiftDisplay(shift string) string {
	parts := parseTaskShifts(shift)
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "、")
}

// taskShiftPeople 返回某任务应@的人员（v0.42.0 支持多班次）：
//   - 班次字段可含多个班次（逗号分隔），遍历每个班次取今日当班人员并去重；
//   - Shift=全员 → 所有人员（含休息，口径 v0.8.0）；
//   - Shift=早晚 → 早班+晚班；具体班次 → 今日该班次当班人员。
func taskShiftPeople(t models.Task, onDuty map[string][]string, scope []uint) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		for _, p := range onDuty[s] {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	addAll := func() {
		// 全员=所有人员（含正在休息），由系统人员表取，不再只看今日班表
		for _, p := range allUserNames(scope) {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	for _, sh := range parseTaskShifts(t.Shift) {
		switch sh {
		case "全员":
			addAll()
		case "早晚":
			add("早班")
			add("晚班")
		default:
			add(sh) // 早班/中班/晚班/夜班 或自定义班次：按同名匹配今日班表
		}
	}
	return out
}

// taskNotifyPeople 返回任务推送应@的人员（v0.41.15 负责人优先）：
//   - 任务指定了负责人 → 只@负责人，不再叠加班次当班人员；
//     否则「全员」班次（taskShiftPeople 会展开为所有人员）会把全公司都@一遍。
//   - 未指定负责人 → 按班次@当班人员（现有行为不变）。
func taskNotifyPeople(t models.Task, onDuty map[string][]string, scope []uint) []string {
	if ns := taskAssigneeNames(t); len(ns) > 0 {
		return ns
	}
	return taskShiftPeople(t, onDuty, scope)
}

// inGroupSet 返回已入群用户姓名集合（这些人会被@，名单中不重复列出）
func inGroupSet() map[string]bool {
	set := map[string]bool{}
	var users []models.User
	db.DB.Where("in_group = ?", true).Find(&users)
	for _, u := range users {
		set[u.Name] = true
		if u.Username != "" {
			set[u.Username] = true
		}
	}
	return set
}

// peopleMobiles 返回企业微信@用的手机号列表
func peopleMobiles(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	var users []models.User
	// v0.15.2：只 @ 已加入通知群的成员（未入群无法被企业微信@到）
	// v0.29.1：已冻结 / 休假的账号永不 @（兜底：无论名单来自班表还是负责人，都不会再 @ 到这类账号）
	db.DB.Where("name IN ? OR username IN ?", names, names).
		Where("in_group = ?", true).
		Where("frozen = ?", false).
		Where("on_leave = ?", false).
		Find(&users)
	seen := map[string]bool{}
	var mobiles []string
	for _, u := range users {
		m := strings.TrimSpace(u.Mobile)
		if m != "" && !seen[m] {
			seen[m] = true
			mobiles = append(mobiles, m)
		}
	}
	return mobiles
}

// displayPeople 将当班姓名/账号名显示为姓名并按人去重（账号名映射为姓名，避免同人重复列出）
func displayPeople(names []string) []string {
	return displayPeopleEx(names, false)
}

// displayPeopleEx 同 displayPeople；showEmpNo=true 时在姓名后附加工号，如「戴琼照（3275）」
func displayPeopleEx(names []string, showEmpNo bool) []string {
	if len(names) == 0 {
		return nil
	}
	var users []models.User
	db.DB.Where("name IN ? OR username IN ?", names, names).Find(&users)
	shown := map[string]string{}
	empNoOf := map[string]string{}
	for _, u := range users {
		if u.Username != "" && u.Name != "" {
			shown[u.Username] = u.Name
		}
		if u.Name != "" {
			shown[u.Name] = u.Name
			if u.EmpNo != "" {
				empNoOf[u.Name] = u.EmpNo
			}
		}
	}
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		disp := n
		if v, ok := shown[n]; ok && v != "" {
			disp = v
		}
		if seen[disp] {
			continue
		}
		seen[disp] = true
		if showEmpNo {
			if no, ok := empNoOf[disp]; ok && no != "" {
				disp = fmt.Sprintf("%s（%s）", disp, no)
			}
		}
		out = append(out, disp)
	}
	return out
}

// buildReminderContent 生成今日任务提醒文本（scope>0 仅统计该部门任务与班表）
func buildReminderContent(scope []uint) string {
	today := time.Now()
	onDuty := todayOnDuty(scope)
	inGroup := inGroupSet()

	q := db.DB.Order("shift asc, time asc")
	if len(scope) > 0 {
		q = q.Where("dept_id IN ?", scope)
	}
	var tasks []models.Task
	q.Find(&tasks)
	// 只取今日应办且未完成的
	var todayTasks []models.Task
	for _, t := range tasks {
		if t.Status == models.TaskStatusDone || !isDueToday(t) {
			continue
		}
		todayTasks = append(todayTasks, t)
	}
	if len(todayTasks) == 0 {
		return ""
	}

	weekName := []string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}[today.Weekday()]
	hr := "────────────────"

	var b strings.Builder
	b.WriteString(fmt.Sprintf("📋 今日任务提醒 · %d月%d日 %s\n", today.Month(), today.Day(), weekName))
	b.WriteString(hr + "\n")

	// 按班次分组输出：早/中/晚/夜/早晚/全员，再追加模板外的自定义班次（确保不漏任何班次的任务）。
	// v0.42.0 多班次：一个任务可属于多个班次，在每个所属班次分组里都要列出，
	// 因此这里把每个任务的班次字段拆开，按「任务 × 班次」展开成分组项。
	order := []string{"早班", "中班", "晚班", "夜班", "早晚", "全员"}
	added := map[string]bool{}
	for _, s := range order {
		added[s] = true
	}
	for _, t := range todayTasks {
		for _, sh := range parseTaskShifts(t.Shift) {
			if sh != "" && !added[sh] {
				added[sh] = true
				order = append(order, sh)
			}
		}
	}
	total, overdueCnt := 0, 0
	// crossTaskDone 保证同一任务虽在多个班次分组出现，但只计一次总数/逾期数。
	crossTaskDone := map[uint]bool{}
	// 跨班次去重：同一个人值多个班次时，只在首次出现的班次列全名，
	// 后续班次标「同上」，避免提醒里同一个名字被反复刷屏
	seenPeople := map[string]bool{}
	for _, shift := range order {
		var items []models.Task
		for _, t := range todayTasks {
			for _, sh := range parseTaskShifts(t.Shift) {
				if sh == shift {
					items = append(items, t)
					break
				}
			}
		}
		if len(items) == 0 {
			continue
		}
		// 按当前分组班次取当班人：多班次任务在每个分组只显示该班次的人，
		// 不再用 items[0] 的全班次人员，避免早班分组混进中班人员。
		names := displayPeopleEx(taskShiftPeople(models.Task{Shift: shift}, onDuty, scope), true)
		if len(names) == 0 {
			b.WriteString(fmt.Sprintf("\n👤 %s 当班：%s\n", shift, "（班表未排班）"))
		} else {
			// v0.15.2：已入群人员会收到@提醒，名单中不重复列出
			var listed []string
			for _, n := range names {
				if !inGroup[n] {
					listed = append(listed, n)
				}
			}
			if len(listed) > 0 {
				var fresh []string
				for _, n := range listed {
					if !seenPeople[n] {
						seenPeople[n] = true
						fresh = append(fresh, n)
					}
				}
				people := strings.Join(fresh, "、")
				if len(fresh) == 0 {
					people = "同上" // 本班次人员在前面的班次里已全部列出
				}
				b.WriteString(fmt.Sprintf("\n👤 %s 当班：%s\n", shift, people))
			}
		}
		for _, t := range items {
			// 时间左对齐补位，保证标题列整齐
			when := "       "
			if t.Time != "" {
				when = t.Time + "  "
			}
			mark := "☐"
			if isOverdue(t) {
				mark = "❗"
			}
			// 多班次任务在多个分组都会列出标题（每个班次都看到），
			// 但总数/逾期数只按任务本身计一次。
			if !crossTaskDone[t.ID] {
				crossTaskDone[t.ID] = true
				total++
				if isOverdue(t) {
					overdueCnt++
				}
			}
			b.WriteString(fmt.Sprintf("   %s %s%s\n", mark, when, t.Title))
			if t.Note != "" {
				b.WriteString(fmt.Sprintf("         └ %s\n", t.Note))
			}
			// 任务条目之间加空行，避免信息密集、任务难以分辨
			b.WriteString("\n")
		}
	}

	b.WriteString("\n" + hr + "\n")
	summary := fmt.Sprintf("共 %d 项待办", total)
	if overdueCnt > 0 {
		summary += fmt.Sprintf(" · 逾期 %d 项", overdueCnt)
	}
	b.WriteString(summary + "\n")
	b.WriteString("完成后记得在系统勾选 ✔")

	return strings.TrimRight(b.String(), "\n")
}

// robotTimeout 机器人 Webhook 单次请求超时（默认 10 秒，含连接与读取完整响应）。
var robotTimeout = 10 * time.Second

// robotHTTPClient 复用连接池并设置总超时，替代无超时的 http.Post。
var robotHTTPClient = &http.Client{}

// postRobotJSON 发送机器人 JSON 请求：强制超时、限制响应体最大 64KB、校验 HTTP 2xx。
func postRobotJSON(rawURL string, body []byte) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), robotTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := robotHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		s := strings.TrimSpace(string(data))
		if len(s) > 120 {
			s = s[:120]
		}
		return nil, fmt.Errorf("机器人接口返回 HTTP %d: %s", resp.StatusCode, s)
	}
	return data, nil
}

// appendQuery 拼接 URL 查询参数，兼容原 URL 无 '?' 的情况。
func appendQuery(rawURL, key, val string) string {
	sep := "?"
	if strings.Contains(rawURL, "?") {
		sep = "&"
	}
	return rawURL + sep + key + "=" + val
}

// sendWecomRobot 发送企业微信群机器人消息并 @ 指定手机号
func sendWecomRobot(url, content string, mobiles []string) error {
	payload := map[string]interface{}{
		"msgtype": "text",
		"text": map[string]interface{}{
			"content":               content,
			"mentioned_mobile_list": mobiles,
		},
	}
	body, _ := json.Marshal(payload)
	data, err := postRobotJSON(url, body)
	if err != nil {
		return err
	}
	var result struct {
		Errcode int    `json:"errcode"`
		Errmsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("企业微信响应解析失败: %v", err)
	}
	if result.Errcode != 0 {
		return fmt.Errorf("企业微信返回错误 %d: %s", result.Errcode, result.Errmsg)
	}
	return nil
}

// dingtalkSign 钉钉加签：HMAC-SHA256(timestamp + "\n" + secret) base64
func dingtalkSign(secret, timestamp string) string {
	raw := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(raw))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// sendDingtalk 发送钉钉自定义机器人消息（支持加签）
func sendDingtalk(rawURL, secret, content string) error {
	url := rawURL
	if secret != "" {
		ts := strconv.FormatInt(time.Now().UnixNano()/int64(time.Millisecond), 10)
		url = appendQuery(appendQuery(rawURL, "timestamp", ts), "sign", dingtalkSign(secret, ts))
	}
	payload := map[string]interface{}{
		"msgtype": "text",
		"text":    map[string]interface{}{"content": content},
	}
	body, _ := json.Marshal(payload)
	data, err := postRobotJSON(url, body)
	if err != nil {
		return err
	}
	var result struct {
		Errcode int    `json:"errcode"`
		Errmsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("钉钉响应解析失败: %v", err)
	}
	if result.Errcode != 0 {
		return fmt.Errorf("钉钉返回错误 %d: %s", result.Errcode, result.Errmsg)
	}
	return nil
}

// feishuSign 飞书加签
func feishuSign(secret, timestamp string) string {
	raw := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(raw))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// sendFeishu 发送飞书自定义机器人消息（支持加签）
func sendFeishu(rawURL, secret, content string) error {
	url := rawURL
	if secret != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		url = appendQuery(appendQuery(rawURL, "timestamp", ts), "sign", feishuSign(secret, ts))
	}
	payload := map[string]interface{}{
		"msg_type": "text",
		"content":  map[string]interface{}{"text": content},
	}
	body, _ := json.Marshal(payload)
	data, err := postRobotJSON(url, body)
	if err != nil {
		return err
	}
	var result struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return fmt.Errorf("飞书响应解析失败: %v", err)
	}
	if result.Code != 0 {
		return fmt.Errorf("飞书返回错误 %d: %s", result.Code, result.Msg)
	}
	return nil
}

// sendEmailNotify 通过 SMTP 发送今日提醒邮件给配置的通知邮箱
// ErrEmailNotConfigured 未配置 SMTP：邮件通知跳过，既不算成功渠道也不算失败
var ErrEmailNotConfigured = errors.New("未配置 SMTP，跳过邮件通知")

func sendEmailNotify(content string) error {
	var s models.Setting
	db.DB.FirstOrCreate(&s, models.Setting{ID: 1})
	if s.SmtpHost == "" || s.SmtpPort == 0 || s.NotifyEmails == "" {
		// 原先这里返回 nil，调用方会 sent++，导致「推送到 2 个渠道」里
		// 有 1 个其实是没发任何东西的邮件空转，日志和返回值都会虚高
		return ErrEmailNotConfigured
	}
	to := strings.Split(s.NotifyEmails, ",")
	pass, _ := db.Decrypt(s.SmtpPass)
	return sendEmail(s.SmtpHost, s.SmtpPort, s.SmtpUser, pass, s.SmtpFrom, to, "排班工作台 · 今日任务提醒", content)
}

// sendToHookRaw 按类型分发（URL/Secret 为明文）
func sendToHookRaw(rawURL, typ, secret, content string, mobiles []string) error {
	switch typ {
	case "dingtalk":
		return sendDingtalk(rawURL, secret, content)
	case "feishu":
		return sendFeishu(rawURL, secret, content)
	default:
		return sendWecomRobot(rawURL, content, mobiles)
	}
}

// sendToHook 按类型分发到对应渠道（URL/Secret 为密文，需解密）
func sendToHook(h models.Webhook, content string, mobiles []string) error {
	url, err := db.Decrypt(h.URL)
	if err != nil {
		return fmt.Errorf("解密失败")
	}
	secret, _ := db.Decrypt(h.Secret)
	return sendToHookRaw(url, h.Type, secret, content, mobiles)
}

// ancestorDeptIDs 返回部门的祖先部门链（不含自身），如 三亚预订仓(8) → [物流部(7)]
func ancestorDeptIDs(id uint) []uint {
	var out []uint
	cur := id
	for {
		var d models.Department
		if err := db.DB.First(&d, cur).Error; err != nil || d.ParentID == 0 {
			break
		}
		out = append(out, d.ParentID)
		cur = d.ParentID
	}
	return out
}

// hookBelongsToDept 判断 webhook 是否属于目标部门或其祖先部门。
// 业务含义：物流部(7) 的群里要能看到子部门 三亚预订仓(8) 的任务提醒。
func hookBelongsToDept(h models.Webhook, deptID uint) bool {
	if h.DeptID == 0 || h.DeptID == deptID {
		return true
	}
	for _, anc := range ancestorDeptIDs(deptID) {
		if h.DeptID == anc {
			return true
		}
	}
	return false
}

// webhooksForScope 返回范围内可用的 webhook：
// scope 为 nil（超管）时返回全部；否则返回 dept_id 在范围内、或为范围内部门祖先的 webhook。
func webhooksForScope(scope []uint) []models.Webhook {
	var hooks []models.Webhook
	if len(scope) == 0 {
		db.DB.Find(&hooks)
		return hooks
	}
	ok := map[uint]bool{}
	for _, s := range scope {
		ok[s] = true
		for _, a := range ancestorDeptIDs(s) {
			ok[a] = true
		}
	}
	db.DB.Find(&hooks)
	out := hooks[:0]
	for _, h := range hooks {
		if h.DeptID == 0 || ok[h.DeptID] {
			out = append(out, h)
		}
	}
	return out
}

// NotifyTodayHandler POST /api/webhooks/notify 手动推送今日任务提醒到所有 Webhook（按操作者部门隔离）
func NotifyTodayHandler(c *gin.Context) {
	ResetRecurringTasks() // 周期任务跨日/跨月自动回到待办（幂等，同一周期只落库一次）
	scope := deptScopeIDs(c)
	content := buildReminderContent(scope)
	if content == "" {
		c.JSON(http.StatusOK, gin.H{"ok": true, "sent": 0, "msg": "今日没有待办任务，未发送"})
		return
	}
	// 收集需@人员手机号（所有今日任务涉及当班人员）
	onDuty := todayOnDuty(scope)
	q := db.DB
	if len(scope) > 0 {
		q = q.Where("dept_id IN ?", scope)
	}
	var tasks []models.Task
	q.Find(&tasks)
	var allPeople []string
	seen := map[string]bool{}
	for _, t := range tasks {
		if t.Status == models.TaskStatusDone || !isDueToday(t) {
			continue
		}
		for _, p := range taskNotifyPeople(t, onDuty, scope) {
			if !seen[p] {
				seen[p] = true
				allPeople = append(allPeople, p)
			}
		}
	}
	mobiles := peopleMobiles(allPeople)

	// v0.21.17：手动推送同样可能@不到人，机器人消息里说明原因（邮件保持原正文）
	hookContent := content
	if len(mobiles) == 0 {
		hookContent += "\n⚠️ 未@到人：今日无可@的当班人员（请检查「排班表」与人员的「已入群 / 手机号」）"
	}

	// 兼容祖先部门：物流部的 webhook 也能收到子部门（三亚预订仓）的任务提醒
	hooks := webhooksForScope(scope)

	sent := 0
	var errs []string
	for _, h := range hooks {
		if err := sendToHook(h, hookContent, mobiles); err != nil {
			errs = append(errs, h.Name+":"+err.Error())
			continue
		}
		sent++
	}
	if e := sendEmailNotify(content); e == nil {
		sent++
	} else if !errors.Is(e, ErrEmailNotConfigured) {
		errs = append(errs, "邮件:"+e.Error())
	}
	addLog(c, currentClaims(c).UserID, currentClaims(c).Username, fmt.Sprintf("推送今日任务提醒到 %d 个渠道", sent))
	c.JSON(http.StatusOK, gin.H{"ok": true, "sent": sent, "errors": errs})
}

// StartNotifyScheduler 任务到点推送：每分钟检查，任务到其设置的时间点时推送提醒并 @ 当班人员。
// 每日任务按 time（HH:MM）；单次/月度任务按 deadline（HH:MM）当日到点推送。已完成的跳过。
// 每天 09:00 额外推送一次「今日任务汇总」（自动，无需手动点按钮）。
func StartNotifyScheduler() {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("notify", "到点推送调度器发生 panic: %v", r)
			}
		}()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		var lastMin string
		pushedSummary := map[string]bool{} // key: summary:2026-08-31，避免同一天重复推送
		for range ticker.C {
			now := time.Now()
			mm := now.Format("2006-01-02 15:04")
			if mm == lastMin {
				continue
			}
			lastMin = mm
			// 每天 00:01 兜底执行一次周期重置（接口读取时也会懒执行，这里覆盖无人访问的情况）
			if now.Format("15:04") == "00:01" {
				ResetRecurringTasks()
			}
			pushDueTasks(now)
			// 每天早上 09:00 推送今日任务汇总（含逾期项与当班人员，自动@当班）
			if now.Format("15:04") == "09:00" {
				key := "summary:" + now.Format("2006-01-02")
				if !pushedSummary[key] {
					// 受「每日任务汇总推送」开关控制（默认开启）
					var ds models.Setting
					db.DB.FirstOrCreate(&ds, models.Setting{ID: 1})
					if ds.DailySummaryEnabled {
						pushedSummary[key] = true
						pushDailySummary()
					}
				}
			}
		}
	}()
}

// pushDailySummary 每天早上自动推送今日任务汇总到所有 Webhook。
// 汇总按全部门统计（超管视角），内容同手动「推送今日任务提醒」。
func pushDailySummary() {
	ResetRecurringTasks() // 周期任务跨日/跨月自动回到待办（幂等，同一周期只落库一次）
	content := buildReminderContent(nil)
	if content == "" {
		return
	}
	mobiles := reminderMobiles(nil)
	var hooks []models.Webhook
	db.DB.Find(&hooks)
	sent := 0
	for _, h := range hooks {
		if err := sendToHook(h, content, mobiles); err != nil {
			logger.Error("notify", "每日汇总推送失败: %v", err)
			_ = db.DB.Create(&models.Log{Action: "每日汇总推送失败: " + err.Error()}).Error
			continue
		}
		sent++
	}
	_ = db.DB.Create(&models.Log{Action: fmt.Sprintf("自动推送今日任务汇总到 %d 个渠道", sent)}).Error
}

// reminderMobiles 收集今日待办任务涉及的当班人员手机号（用于自动@）
func reminderMobiles(scope []uint) []string {
	onDuty := todayOnDuty(scope)
	q := db.DB
	if len(scope) > 0 {
		q = q.Where("dept_id IN ?", scope)
	}
	var tasks []models.Task
	q.Find(&tasks)
	var allPeople []string
	seen := map[string]bool{}
	for _, t := range tasks {
		if t.Status == models.TaskStatusDone || !isDueToday(t) {
			continue
		}
		for _, p := range taskNotifyPeople(t, onDuty, scope) {
			if !seen[p] {
				seen[p] = true
				allPeople = append(allPeople, p)
			}
		}
	}
	return peopleMobiles(allPeople)
}

// atMissHint 说明本次推送为什么@不到人。
// 企业微信 @ 需要「已在通知群(in_group)」且填了手机号，任一缺失都会静默失败。
func atMissHint(t models.Task, people []string) string {
	shift := shiftDisplay(t.Shift)
	if len(people) == 0 {
		if shift == "" || strings.Contains(t.Shift, "全员") {
			return "\n⚠️ 未@到人：没有可@的人员（请检查人员是否已入群并填写手机号）"
		}
		return fmt.Sprintf("\n⚠️ 未@到人：今日班表里没有「%s」的当班记录（请核对排班表，或把任务班次改成实际在用的班次）", shift)
	}
	return "\n⚠️ 未@到人：相关人员未加入通知群或未填写手机号（设置 → 人员 可补全）"
}

// taskDueAt 判断任务在给定分钟(hm, "15:04")是否到点（v0.41.16 从 pushDueTasks 提取为纯函数，便于测试）。
// 只认排期，与任务完成状态无关：员工提前完成也照常推送。
func taskDueAt(t models.Task, hm, today string) bool {
	switch t.Type {
	case models.TaskTypeDaily:
		// 每日任务：到点且命中按周执行勾选的星期才推送（未勾选=每天都推）
		return t.Time != "" && t.Time == hm && isWeekDayMatch(t.WeekDays)
	case models.TaskTypeOnce:
		if dl, err := time.ParseInLocation("2006-01-02T15:04", t.Deadline, time.Local); err == nil {
			return dl.Format("2006-01-02 15:04") == today+" "+hm
		}
	case models.TaskTypeMonthly:
		if dl, err := time.ParseInLocation("2006-01-02T15:04", t.Deadline, time.Local); err == nil {
			// 按完整日期比较，避免跨月误推
			return dl.Format("2006-01-02") == today && dl.Format("15:04") == hm
		}
	}
	return false
}

// pushDueTasks 推送当前分钟到点的任务提醒（部门隔离：任务只推给本部门的 Webhook）
func pushDueTasks(now time.Time) {
	ResetRecurringTasks() // 周期任务跨日/跨月自动回到待办（幂等，同一周期只落库一次）
	hm := now.Format("15:04")
	today := now.Format("2006-01-02")
	var tasks []models.Task
	// v0.41.16：不再按 status=todo 过滤。员工常在到点前提前完成并勾选，
	// 旧逻辑会把这类任务整体跳过，导致到点不推送。到点提醒只认排期
	//（类型+时间+星期/deadline），与是否提前完成无关。
	db.DB.Find(&tasks)
	var hooks []models.Webhook
	db.DB.Find(&hooks)
	if len(hooks) == 0 {
		return
	}
	onDuty := todayOnDuty(nil) // 全部门班表：按任务部门匹配 Webhook
	inGroup := inGroupSet()
	for _, t := range tasks {
		// v0.21.16 冻结任务不做任何到点推送
		if t.Frozen {
			continue
		}
		// v0.41.16：到点判断与完成状态无关（提前完成也照推）
		due := taskDueAt(t, hm, today)
		if !due {
			continue
		}
		// v0.41.15：艾特对象——负责人优先：指定了负责人只@负责人；
		// 未指定才按班次@当班人员（「全员」班次不再把所有人@一遍）。
		people := taskNotifyPeople(t, onDuty, nil)
		// v0.15.2：名单只显示未入群的人（@对象由 peopleMobiles 按 in_group 过滤）
		var listed []string
		for _, p := range people {
			if !inGroup[p] {
				listed = append(listed, p)
			}
		}
		mobiles := peopleMobiles(people)
		var b strings.Builder
		b.WriteString(fmt.Sprintf("⏰ 任务到点（%d月%d日 %s）\n", now.Month(), now.Day(), hm))
		b.WriteString(fmt.Sprintf("【%s】%s", shiftDisplay(t.Shift), t.Title))
		if t.Priority == "high" {
			b.WriteString(" [高优先级]")
		}
		b.WriteString("\n")
		if t.Note != "" {
			b.WriteString("  └ " + t.Note + "\n")
		}
		if len(listed) > 0 {
			b.WriteString("当班：" + strings.Join(displayPeople(listed), "、"))
		}
		// v0.21.17：@不到人时在消息里说明原因——原来这里什么都不写，
		// 用户只看到「没有艾特到人」却无从判断是没排班、没入群还是没填手机号。
		if len(mobiles) == 0 {
			hint := atMissHint(t, people)
			b.WriteString(hint)
			_ = db.DB.Create(&models.Log{Action: "任务到点未@到人：" + t.Title + "（" + hint + "）"}).Error
		}
		content := b.String()
		for _, h := range hooks {
			// 部门隔离：任务只推送到本部门（或全局 dept=0）的 Webhook；
			// v0.12.9：祖先部门的 Webhook 也能收到（物流部群能看到预订仓的任务）
			if !hookBelongsToDept(h, t.DeptID) {
				continue
			}
			if err := sendToHook(h, content, mobiles); err != nil {
				_ = db.DB.Create(&models.Log{Action: "任务到点推送失败: " + err.Error()}).Error
			}
		}
	}
}
