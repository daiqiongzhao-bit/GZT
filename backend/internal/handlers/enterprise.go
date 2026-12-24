package handlers

import (
	"bytes"
	"crypto/tls"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net"
	"net/smtp"
	"net/textproto"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"

	"shiftworkbench/internal/db"
	"shiftworkbench/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/xuri/excelize/v2"
)

// ===================== 模板管理 =====================
// 任务/班表的「导入模板」已统一为 xlsx（见 template.go DownloadTaskTemplateXLSX /
// DownloadScheduleTemplateXLSX），v0.8.0 起不再提供 CSV 样例下载。

// ListTemplates GET /api/templates 管理员可查看（任务/班表两类）
func ListTemplates(c *gin.Context) {
	scope := deptScopeIDs(c)
	q := db.DB.Order("type asc, updated_at desc")
	if len(scope) > 0 {
		q = q.Where("dept_id IN ? OR dept_id = 0", scope)
	}
	var list []models.Template
	if err := q.Find(&list).Error; err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, list)
}

// UpsertTemplate POST /api/templates 超管可新增/替换模板
func UpsertTemplate(c *gin.Context) {
	var req struct {
		ID      uint   `json:"id"`
		Type    string `json:"type"`
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "请求格式错误"})
		return
	}
	if req.Type != "task" && req.Type != "schedule" {
		c.JSON(400, gin.H{"error": "模板类型必须为 task 或 schedule"})
		return
	}
	if req.Name == "" || req.Content == "" {
		c.JSON(400, gin.H{"error": "模板名称与内容均不能为空"})
		return
	}
	cl := currentClaims(c)
	deptID := cl.DeptID
	if cl.Role == models.RoleSuperAdmin {
		deptID = 0 // 超管模板为全局共享
	}
	var t models.Template
	if req.ID > 0 {
		if err := db.DB.First(&t, req.ID).Error; err != nil {
			c.JSON(404, gin.H{"error": "模板不存在"})
			return
		}
		// v0.40.12：随前端入口放宽（dept_admin 可新增模板），修改必须校验归属——
		// 非超管只能改「本部门模板」（超管模板 dept_id=0 为全局，不可被部门管理员改动），
		// 否则部门管理员可凭 system:template:add 权限改到其它部门/全局模板（越权）。
		if cl.Role != models.RoleSuperAdmin && t.DeptID != cl.DeptID {
			c.JSON(403, gin.H{"error": "仅可修改本部门的模板"})
			return
		}
		t.Name = req.Name
		t.Content = req.Content
		t.Type = req.Type
	} else {
		t = models.Template{
			Type:      req.Type,
			Name:      req.Name,
			Content:   req.Content,
			DeptID:    deptID,
			CreatedBy: cl.Username,
		}
	}
	if err := db.DB.Save(&t).Error; err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	addLog(c, cl.UserID, cl.Username, "修改模板: "+req.Name)
	c.JSON(200, t)
}

// DeleteTemplate DELETE /api/templates/:id 删除自定义模板
// v0.40.12：与新增/修改同口径 —— 超管任意；其余（部门管理员）仅可删除本部门模板，
// 全局模板（dept_id=0）与其它部门的模板不可删。
func DeleteTemplate(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	cl := currentClaims(c)
	var t models.Template
	if err := db.DB.First(&t, id).Error; err != nil {
		c.JSON(404, gin.H{"error": "模板不存在"})
		return
	}
	if cl.Role != models.RoleSuperAdmin && t.DeptID != cl.DeptID {
		c.JSON(403, gin.H{"error": "仅可删除本部门的模板"})
		return
	}
	if err := db.DB.Delete(&t).Error; err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	addLog(c, cl.UserID, cl.Username, "删除模板: "+t.Name)
	c.JSON(200, gin.H{"ok": true})
}

// DownloadTemplate GET /api/templates/:id/download 管理员可下载自定义模板
// v0.8.4 起：自定义模板内容虽以 CSV 文本存储，下载统一转为 Excel(.xlsx)，
// 与固定模板（班表/任务/人员）保持一致，避免用户拿到 csv 后 Excel 打开乱码。
func DownloadTemplate(c *gin.Context) {
	id, _ := strconv.Atoi(c.Param("id"))
	scope := deptScopeIDs(c)
	q := db.DB
	if len(scope) > 0 {
		q = q.Where("dept_id IN ? OR dept_id = 0", scope)
	}
	var t models.Template
	if err := q.First(&t, id).Error; err != nil {
		c.JSON(404, gin.H{"error": "模板不存在"})
		return
	}
	kind := "任务"
	if t.Type == "schedule" {
		kind = "班表"
	}
	// 文件名：模板_任务_张三_20260907.xlsx（带时间戳避免重名）
	fname := fmt.Sprintf("模板_%s_%s_%s.xlsx", kind, t.Name, time.Now().Format("20060102"))

	f := excelize.NewFile()
	sheet := "模板"
	f.SetSheetName("Sheet1", sheet)

	// 解析 CSV 文本（去除可能的 UTF-8 BOM）写回 Excel 单元格
	content := strings.TrimPrefix(t.Content, "\ufeff")
	rows, perr := csv.NewReader(strings.NewReader(content)).ReadAll()
	if perr != nil || len(rows) == 0 {
		f.SetCellValue(sheet, "A1", "（模板内容为空）")
	} else {
		for i, row := range rows {
			for j, v := range row {
				col, _ := excelize.CoordinatesToCellName(1+j, 1+i)
				f.SetCellValue(sheet, col, v)
			}
		}
	}

	writeXLSX(c, f, fname)
}

// csvBOM 为 CSV 添加 UTF-8 BOM，避免 Excel 中文乱码
func csvBOM(b []byte) []byte {
	if len(b) >= 3 && b[0] == 0xEF && b[1] == 0xBB && b[2] == 0xBF {
		return b
	}
	out := make([]byte, 0, len(b)+3)
	out = append(out, 0xEF, 0xBB, 0xBF)
	return append(out, b...)
}

// ===================== CSV 导入 =====================

// bytesFile 把内存字节包装成 multipart.File，便于复用既有的导入函数
type bytesFile struct{ *bytes.Reader }

func (bytesFile) Close() error { return nil }

func newBytesFile(b []byte) multipart.File { return bytesFile{bytes.NewReader(b)} }

// ImportTasksCSV POST /api/tasks/import 接收 multipart CSV，批量建任务
func ImportTasksCSV(c *gin.Context) {
	file, err := c.FormFile("file")
	if err != nil {
		c.JSON(400, gin.H{"error": "请上传文件（CSV 或 Excel）"})
		return
	}
	f, err := file.Open()
	if err != nil {
		c.JSON(500, gin.H{"error": "文件读取失败"})
		return
	}
	defer f.Close()
	deptID := parseDeptID(c)
	cl := currentClaims(c)

	// 先把文件读全：便于按"文件真实格式"判定，而不只看扩展名
	buf, err := io.ReadAll(f)
	if err != nil {
		c.JSON(500, gin.H{"error": "文件读取失败"})
		return
	}
	kind := sniffFileKind(buf, file.Filename)

	switch kind {
	case "xls":
		// Excel 97-2003 老格式：二进制容器，无法按文本解析，否则中文必然乱码
		c.JSON(400, gin.H{"error": "不支持 .xls（Excel 97-2003）格式。请用 WPS/Excel 打开后「另存为」.xlsx 或 .csv 再上传"})
		return
	case "xlsx":
		created, failed, errs, colMap := importTasksFromXLSX(c, newBytesFile(buf), cl, deptID, file.Filename)
		c.JSON(200, gin.H{"created": created, "failed": failed, "errors": errs, "columns": colMap})
		return
	case "csv":
		text, decErr := decodeTextBytes(buf)
		if decErr != nil {
			c.JSON(400, gin.H{"error": "CSV 编码无法识别，请用 WPS/Excel 另存为 UTF-8 或 GBK 编码的 CSV 后再上传"})
			return
		}
		created, failed, errs := importTasksFromCSVText(c, text, cl, deptID)
		c.JSON(200, gin.H{"created": created, "failed": failed, "errors": errs})
		return
	default:
		c.JSON(400, gin.H{"error": "无法识别的文件格式，请上传 .xlsx 或 .csv"})
	}
}

// sniffFileKind 按文件内容（魔数）+ 扩展名判定真实格式，返回 xlsx / xls / csv
// 很多用户把 xlsx 改名为 .csv 上传、或 WPS 导出的 csv 实际仍是 xlsx，只看扩展名会乱码
func sniffFileKind(buf []byte, filename string) string {
	if len(buf) >= 4 {
		// ZIP 容器（xlsx/xlsm 本质是 zip）
		if buf[0] == 'P' && buf[1] == 'K' && buf[2] == 3 && buf[3] == 4 {
			return "xlsx"
		}
		// OLE2 复合文档（Excel 97-2003 .xls）
		if buf[0] == 0xD0 && buf[1] == 0xCF && buf[2] == 0x11 && buf[3] == 0xE0 {
			return "xls"
		}
	}
	ext := strings.ToLower(filepath.Ext(filename))
	if ext == ".xlsx" || ext == ".xlsm" {
		return "xlsx"
	}
	if ext == ".xls" {
		return "xls"
	}
	return "csv"
}

// decodeTextBytes 自动识别文本编码：UTF-8 BOM / UTF-8 无 BOM / GB18030（兼容 GBK）
// Excel、WPS 在中文 Windows 下导出的 CSV 默认是 GBK，直接按 UTF-8 读必然乱码
func decodeTextBytes(buf []byte) (string, error) {
	// 去掉 UTF-8 BOM
	if len(buf) >= 3 && buf[0] == 0xEF && buf[1] == 0xBB && buf[2] == 0xBF {
		return string(buf[3:]), nil
	}
	if utf8.Valid(buf) {
		return string(buf), nil
	}
	// 兜底按 GB18030 解码（Excel 中文 CSV 的默认编码）
	out, err := io.ReadAll(transform.NewReader(bytes.NewReader(buf), simplifiedchinese.GB18030.NewDecoder()))
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func importTasksFromCSVText(c *gin.Context, text string, cl *models.Claims, deptID uint) (int, int, []string) {
	reader := csv.NewReader(strings.NewReader(text))
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true
	rows, err := reader.ReadAll()
	if err != nil {
		return 0, 0, []string{"CSV 解析失败: " + err.Error()}
	}
	super := cl.Role == models.RoleSuperAdmin
	typeMap := map[string]string{"每日": "daily", "每天": "daily", "daily": "daily", "每月": "monthly", "monthly": "monthly", "单次": "once", "临时": "once", "once": "once"}
	created, failed := 0, 0
	var errs []string
	started := false
	for i, row := range rows {
		if len(row) == 0 {
			continue
		}
		if !started {
			// 跳过表头（含“标题”）
			if strings.Contains(row[0], "标题") {
				started = true
				continue
			}
			started = true
		}
		title := strings.TrimSpace(row[0])
		if title == "" {
			continue
		}
		// v0.21.17：与 Excel 导入共用同一张班次表。原表只有「早班/晚班/早晚/全员」，
		// 「中班」「夜班」等查不到时会静默变成「全员」→ 任务被当成全员提醒、@ 到所有人。
		shift, sok := shiftMap(strings.TrimSpace(getCol(row, 1)))
		if !sok {
			shift = "全员"
		}
		typ := typeMap[strings.TrimSpace(getCol(row, 2))]
		if typ == "" {
			typ = "daily"
		}
		when := strings.TrimSpace(getCol(row, 3))
		prio := strings.TrimSpace(getCol(row, 4))
		if prio == "" {
			prio = "medium"
		}
		note := strings.TrimSpace(getCol(row, 5))
		assignee := strings.TrimSpace(getCol(row, 6))
		weekRaw := strings.TrimSpace(getCol(row, 7)) // 第8列：按周执行（可选，仅每日任务生效）
		t := models.Task{
			Title:    title,
			Type:     typ,
			Shift:    shift,
			Priority: prio,
			Note:     note,
			DeptID:   deptID,
			Status:   models.TaskStatusTodo,
		}
		// 负责人支持多人（顿号/分号/逗号分隔）
		applyAssignees(&t, splitNames(assignee), deptID, super)
		if typ == "daily" {
			t.Time = normalizeClock(when)
			t.WeekDays = normalizeWeekDays(weekRaw) // 按周执行：如 1,3,5 / 周一,周三
		} else {
			t.Deadline = normalizeTaskDeadline(typ, when)
		}
		if err := db.DB.Create(&t).Error; err != nil {
			failed++
			errs = append(errs, fmt.Sprintf("第%d行[%s]失败: %s", i+1, title, err.Error()))
			continue
		}
		created++
	}
	if created > 0 {
		addLog(c, cl.UserID, cl.Username, fmt.Sprintf("CSV 导入任务 %d 条", created))
	}
	return created, failed, errs
}

func getCol(row []string, i int) string {
	if i < len(row) {
		return row[i]
	}
	return ""
}

// normalizeClock 归一为 HH:MM，无法识别则返回空。
// 兼容写法：9:00 / 09:00 / 09:00:00 / 9点 / 9:00（Excel「h:mm」格式会给出一位小时）/ 0.375（Excel 时间小数）
func normalizeClock(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	// Excel 时间小数：一天的比例，0.375 → 09:00
	if v, err := strconv.ParseFloat(s, 64); err == nil && v >= 0 && v < 1 {
		total := int(math.Round(v * 24 * 60))
		return fmt.Sprintf("%02d:%02d", (total/60)%24, total%60)
	}
	s = strings.NewReplacer("：", ":", "点", ":", "时", ":", "分", "", "秒", "").Replace(s)
	parts := strings.Split(s, ":")
	if len(parts) < 2 {
		return ""
	}
	h, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil {
		return ""
	}
	mi := 0
	if p := strings.TrimSpace(parts[1]); p != "" {
		if mi, err = strconv.Atoi(p); err != nil {
			return ""
		}
	}
	if h < 0 || h > 23 || mi < 0 || mi > 59 {
		return ""
	}
	return fmt.Sprintf("%02d:%02d", h, mi)
}

// normalizeDeadline 接受 YYYY-MM-DDTHH:MM 或 YYYY-MM-DD HH:MM；只给日期时补 00:00
func normalizeDeadline(s string) string {
	return normalizeDeadlineAt(s, "00:00")
}

// normalizeDeadlineAt 同上，可指定缺省时间（月度任务用 monthlyDueTime = 09:00）
func normalizeDeadlineAt(s string, defTime string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.Replace(s, " ", "T", 1)
	if _, err := time.ParseInLocation("2006-01-02T15:04", s, time.Local); err == nil {
		return s
	}
	if t, err := time.ParseInLocation("2006-01-02", s, time.Local); err == nil {
		return t.Format("2006-01-02") + "T" + defTime
	}
	return ""
}

// normalizeTaskDeadline 按任务类型归一化截止时间：
// 月度任务缺省时间补 09:00（当天上班后完成即可），其余类型补 00:00
func normalizeTaskDeadline(taskType, s string) string {
	if taskType == models.TaskTypeMonthly {
		return normalizeDeadlineAt(s, monthlyDueTime)
	}
	return normalizeDeadline(s)
}

// ImportSchedulesCSV POST /api/schedules/import 接收 multipart CSV，批量建班表
func ImportSchedulesCSV(c *gin.Context) {
	file, err := c.FormFile("file")
	if err != nil {
		c.JSON(400, gin.H{"error": "请上传文件（CSV 或 Excel）"})
		return
	}
	f, err := file.Open()
	if err != nil {
		c.JSON(500, gin.H{"error": "文件读取失败"})
		return
	}
	defer f.Close()
	deptID := parseDeptID(c)
	cl := currentClaims(c)
	buf, err := io.ReadAll(f)
	if err != nil {
		c.JSON(500, gin.H{"error": "文件读取失败"})
		return
	}
	switch sniffFileKind(buf, file.Filename) {
	case "xls":
		c.JSON(400, gin.H{"error": "不支持 .xls（Excel 97-2003）格式。请用 WPS/Excel 打开后「另存为」.xlsx 或 .csv 再上传"})
		return
	case "xlsx":
		created, failed, errs, unknown, ym := importSchedulesFromXLSX(c, newBytesFile(buf), cl, deptID, file.Filename)
		c.JSON(200, gin.H{"created": created, "failed": failed, "errors": errs, "unknown_names": unknown, "month": ym})
		return
	default:
		text, decErr := decodeTextBytes(buf)
		if decErr != nil {
			c.JSON(400, gin.H{"error": "CSV 编码无法识别，请用 WPS/Excel 另存为 UTF-8 或 GBK 编码的 CSV 后再上传"})
			return
		}
		created, failed, errs, unknown := importSchedulesFromCSVText(c, text, cl, deptID)
		c.JSON(200, gin.H{"created": created, "failed": failed, "errors": errs, "unknown_names": unknown})
	}
}

func importSchedulesFromCSVText(c *gin.Context, text string, cl *models.Claims, deptID uint) (int, int, []string, []string) {
	reader := csv.NewReader(strings.NewReader(text))
	reader.FieldsPerRecord = -1
	reader.LazyQuotes = true
	rows, err := reader.ReadAll()
	if err != nil {
		return 0, 0, []string{"CSV 解析失败: " + err.Error()}, nil
	}
	created, failed := 0, 0
	var errs []string
	impNames := map[string]bool{}
	started := false
	for i, row := range rows {
		if len(row) == 0 {
			continue
		}
		if !started {
			if strings.Contains(row[0], "日期") {
				started = true
				continue
			}
			started = true
		}
		date := strings.TrimSpace(getCol(row, 0))
		shift := strings.TrimSpace(getCol(row, 1))
		peopleRaw := strings.TrimSpace(getCol(row, 2))
		if date == "" || shift == "" || peopleRaw == "" {
			failed++
			errs = append(errs, fmt.Sprintf("第%d行字段不完整，已跳过", i+1))
			continue
		}
		// 人员支持 ; 或 , 分隔
		parts := strings.FieldsFunc(peopleRaw, func(r rune) bool { return r == ';' || r == ',' || r == ' ' || r == '、' })
		var people []string
		for _, p := range parts {
			if p = strings.TrimSpace(p); p != "" {
				people = append(people, p)
			}
		}
		if len(people) == 0 {
			failed++
			errs = append(errs, fmt.Sprintf("第%d行无有效人员，已跳过", i+1))
			continue
		}
		for _, p := range people {
			impNames[p] = true
		}
		// 一人一天只在一个班次：导入即替换该批人员当天其他班次的旧记录
		replacePersonShifts(date, deptID, people, 0)
		peopleJSON, _ := json.Marshal(people)
		s := models.Schedule{Date: date, Shift: shift, People: string(peopleJSON), DeptID: deptID}
		if err := db.DB.Create(&s).Error; err != nil {
			failed++
			errs = append(errs, fmt.Sprintf("第%d行[%s %s]失败: %s", i+1, date, shift, err.Error()))
			continue
		}
		created++
	}
	if created > 0 {
		addLog(c, cl.UserID, cl.Username, fmt.Sprintf("CSV 导入班表 %d 条", created))
		names := make([]string, 0, len(impNames))
		for n := range impNames {
			names = append(names, n)
		}
		notifyPeopleByName(names, "schedule", "班表更新",
			fmt.Sprintf("%s 于 %s 批量更新了你的班表（%d 条）", claimsName(cl), time.Now().Format("2006-01-02 15:04"), created),
			cl.UserID, claimsName(cl))
	}
	return created, failed, errs, unknownScheduleNames(impNames)
}

// ===================== 导出（统一 .xlsx，v0.8.0 起默认 Excel） =====================

// ExportTasksXLSX GET /api/tasks/export 导出当前可见部门任务为 Excel(.xlsx)
func ExportTasksXLSX(c *gin.Context) {
	ResetRecurringTasks() // 周期任务跨日/跨月自动回到待办（幂等，同一周期只落库一次）

	scope := deptScopeIDs(c)
	q := db.DB.Order("created_at desc")
	if len(scope) > 0 {
		q = q.Where("dept_id IN ?", scope)
	}
	var list []models.Task
	if err := q.Find(&list).Error; err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	f := excelize.NewFile()
	sheet := "任务"
	f.SetSheetName("Sheet1", sheet)
	heads := []string{"ID", "标题", "类型", "班次", "执行时间", "按周执行(星期)", "截止", "优先级", "状态", "负责人", "完成人", "创建时间"}
	widths := []float64{6, 40, 8, 8, 10, 18, 18, 8, 8, 24, 12, 20}
	for j, h := range heads {
		col, _ := excelize.CoordinatesToCellName(1+j, 1)
		f.SetCellValue(sheet, col, h)
		name, _ := excelize.ColumnNumberToName(j + 1)
		f.SetColWidth(sheet, name, name, widths[j])
	}
	typLabel := map[string]string{"daily": "每日", "monthly": "每月", "once": "单次"}
	statusLabel := map[string]string{"done": "已完成", "todo": "待办"}
	prioLabel := map[string]string{"high": "高", "medium": "中", "low": "低"}
	for i, t := range list {
		row := []interface{}{
			t.ID, t.Title, typLabel[t.Type], t.Shift, t.Time, weekDaysLabel(t.WeekDays),
			t.Deadline, prioLabel[t.Priority], statusLabel[t.Status], t.Assignee, t.CompletedBy,
			t.CreatedAt.Format("2006-01-02 15:04:05"),
		}
		for j, v := range row {
			col, _ := excelize.CoordinatesToCellName(1+j, 2+i)
			f.SetCellValue(sheet, col, v)
		}
	}
	writeXLSX(c, f, "任务列表_"+time.Now().Format("20060102_1504")+".xlsx")
}

// ExportLogsXLSX GET /api/logs/export 导出操作日志为 Excel(.xlsx)（支持与列表一致的筛选）
func ExportLogsXLSX(c *gin.Context) {
	q := db.DB.Order("created_at desc")
	if v := c.Query("user_name"); v != "" {
		q = q.Where("user_name LIKE ?", "%"+v+"%")
	}
	if v := c.Query("action"); v != "" {
		q = q.Where("action LIKE ?", "%"+v+"%")
	}
	if v := c.Query("from"); v != "" {
		q = q.Where("created_at >= ?", v)
	}
	if v := c.Query("to"); v != "" {
		q = q.Where("created_at <= ?", v)
	}
	var list []models.Log
	if err := q.Find(&list).Error; err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	// v0.42.0：操作人统一显示为姓名（历史工号记录按 UserID 反查补齐）。
	hydrateLogUserNames(list)
	f := excelize.NewFile()
	sheet := "操作日志"
	f.SetSheetName("Sheet1", sheet)
	heads := []string{"ID", "时间", "操作人", "操作内容", "IP", "来源"}
	for j, h := range heads {
		col, _ := excelize.CoordinatesToCellName(1+j, 1)
		f.SetCellValue(sheet, col, h)
	}
	for i, l := range list {
		row := []interface{}{l.ID, l.CreatedAt.Format("2006-01-02 15:04:05"), l.UserName, l.Action, l.IP, clientLabel(l.Client)}
		for j, v := range row {
			col, _ := excelize.CoordinatesToCellName(1+j, 2+i)
			f.SetCellValue(sheet, col, v)
		}
	}
	writeXLSX(c, f, "操作日志_"+time.Now().Format("20060102_1504")+".xlsx")
}

// ExportSchedulesXLSX GET /api/schedules/export 导出当前可见部门班表为 Excel(.xlsx) — 整月排班矩阵
func ExportSchedulesXLSX(c *gin.Context) {
	scope := deptScopeIDs(c)
	q := db.DB.Order("date asc")
	if len(scope) > 0 {
		q = q.Where("dept_id IN ?", scope)
	}
	var list []models.Schedule
	if err := q.Find(&list).Error; err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}

	// Build date → shift→people map
	type cellInfo struct {
		Shift  string
		People []string
	}
	byDate := make(map[string][]cellInfo)
	dates := []string{}
	for _, sc := range list {
		var ppl []string
		_ = json.Unmarshal([]byte(sc.People), &ppl)
		byDate[sc.Date] = append(byDate[sc.Date], cellInfo{Shift: sc.Shift, People: ppl})
		found := false
		for _, d := range dates {
			if d == sc.Date {
				found = true
				break
			}
		}
		if !found {
			dates = append(dates, sc.Date)
		}
	}
	if len(dates) == 0 {
		c.JSON(200, gin.H{"message": "无数据"})
		return
	}

	// Collect all rotating users (dedup, preserve order from first date)
	userSet := make(map[string]struct{})
	userOrder := []string{}
	for _, di := range byDate[dates[0]] {
		for _, p := range di.People {
			if _, ok := userSet[p]; !ok {
				userSet[p] = struct{}{}
				userOrder = append(userOrder, p)
			}
		}
	}

	// Collect all shifts (dedup)
	shiftSet := map[string]struct{}{}
	shiftList := []string{}
	for _, cells := range byDate {
		for _, ci := range cells {
			if _, ok := shiftSet[ci.Shift]; !ok {
				shiftSet[ci.Shift] = struct{}{}
				shiftList = append(shiftList, ci.Shift)
			}
		}
	}

	// Resolve department name
	deptName := "全部"
	if len(scope) == 1 {
		var dept models.Department
		if db.DB.First(&dept, scope[0]).Error == nil {
			deptName = dept.Name
		}
	}

	// Parse year-month from first date
	ym := dates[0][:7] // YYYY-MM
	fname := fmt.Sprintf("班表矩阵_%s_%s.xlsx", deptName, strings.Replace(ym, "-", "", -1))

	f := excelize.NewFile()
	sheet := "排班"
	f.SetSheetName("Sheet1", sheet)

	// Row 1: header — 序号 | 姓名 | 工号 | day1 | day2 | ... | 早 | 中 | 晚 | 夜 | 休息
	headers := []string{"序号", "姓名", "工号"}
	dayNums := []string{}
	for _, d := range dates {
		dayNums = append(dayNums, d[8:]) // DD
		headers = append(headers, d[8:])
	}
	// Append shift summary columns
	for _, sh := range shiftList {
		headers = append(headers, sh)
	}
	headers = append(headers, "休息")

	styleHeader, _ := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Bold: true, Size: 10},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center"},
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"#D9E1F2"}, Pattern: 1},
	})
	for j, h := range headers {
		col, _ := excelize.CoordinatesToCellName(1+j, 1)
		f.SetCellValue(sheet, col, h)
		f.SetCellStyle(sheet, col, col, styleHeader)
	}

	// Lookup: person → row index of their schedule on a given date
	cellOf := func(date, person string) string {
		for _, ci := range byDate[date] {
			for _, p := range ci.People {
				if p == person {
					return ci.Shift
				}
			}
		}
		return ""
	}

	// Short label for display
	shiftLabel := func(sh string) string {
		switch sh {
		case "早班":
			return "早"
		case "中班":
			return "中"
		case "晚班":
			return "晚"
		case "夜班":
			return "夜"
		case "休息":
			return "休"
		default:
			return sh
		}
	}

	// Style maps
	styleRest, _ := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Color: "999999"},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center"},
	})
	styleMorning, _ := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Color: "E65100", Bold: true},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center"},
	})
	styleMid, _ := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Color: "6A1B9A", Bold: true},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center"},
	})
	styleEvening, _ := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Color: "1565C0", Bold: true},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center"},
	})
	styleNight, _ := f.NewStyle(&excelize.Style{
		Font:      &excelize.Font{Color: "2E7D32", Bold: true},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center"},
	})

	cellStyle := func(shift string) int {
		switch shift {
		case "早班":
			return styleMorning
		case "中班":
			return styleMid
		case "晚班":
			return styleEvening
		case "夜班":
			return styleNight
		case "休息":
			return styleRest
		default:
			return 0
		}
	}

	// 工号映射：人名 → emp_no（users 表）。排班里的 People 存的是姓名，批量查避免逐行 IO。
	empNoBy := map[string]string{}
	if len(userOrder) > 0 {
		var empUsers []models.User
		if err := db.DB.Select("name, emp_no").Where("name IN ?", userOrder).Find(&empUsers).Error; err == nil {
			for _, u := range empUsers {
				if u.EmpNo != "" {
					empNoBy[u.Name] = u.EmpNo
				}
			}
		}
	}

	// Data rows: one per user
	for idx, person := range userOrder {
		row := 2 + idx
		f.SetCellValue(sheet, fmt.Sprintf("A%d", row), idx+1)
		f.SetCellValue(sheet, fmt.Sprintf("B%d", row), person)
		f.SetCellValue(sheet, fmt.Sprintf("C%d", row), empNoBy[person])

		shiftCounts := map[string]int{}
		restCount := 0
		for di, d := range dates {
			colIdx := 3 + di
			sh := cellOf(d, person)
			label := ""
			if sh != "" {
				label = shiftLabel(sh)
			}
			cell, _ := excelize.CoordinatesToCellName(colIdx+1, row)
			f.SetCellValue(sheet, cell, label)
			if st := cellStyle(sh); st != 0 {
				f.SetCellStyle(sheet, cell, cell, st)
			}

			if sh == "休息" || sh == "" {
				restCount++
			} else {
				shiftCounts[sh]++
			}
		}
		// Summary columns
		sumCol := 3 + len(dates)
		for _, sh := range shiftList {
			sc, _ := excelize.CoordinatesToCellName(sumCol, row)
			f.SetCellValue(sheet, sc, shiftCounts[sh])
			sumCol++
		}
		rc, _ := excelize.CoordinatesToCellName(sumCol, row)
		f.SetCellValue(sheet, rc, restCount)
	}

	// Summary rows: per-shift daily counts
	sumRow := 2 + len(userOrder)
	f.SetCellValue(sheet, fmt.Sprintf("A%d", sumRow), "")
	f.SetCellValue(sheet, fmt.Sprintf("B%d", sumRow), "当班统计")
	for di, d := range dates {
		colIdx := 3 + di
		sc := map[string]int{}
		for _, ci := range byDate[d] {
			sc[ci.Shift] += len(ci.People)
		}
		// Show first non-rest shift count or empty
		label := ""
		for _, sh := range shiftList {
			if cnt, ok := sc[sh]; ok && cnt > 0 {
				label = strconv.Itoa(cnt)
				break
			}
		}
		cell, _ := excelize.CoordinatesToCellName(colIdx+1, sumRow)
		f.SetCellValue(sheet, cell, label)
	}
	// Per-shift totals
	sumCol := 3 + len(dates)
	for _, sh := range shiftList {
		total := 0
		for _, cells := range byDate {
			for _, ci := range cells {
				if ci.Shift == sh {
					total += len(ci.People)
				}
			}
		}
		sc, _ := excelize.CoordinatesToCellName(sumCol, sumRow)
		f.SetCellValue(sheet, sc, total)
		sumCol++
	}

	// Set column widths
	f.SetColWidth(sheet, "A", "A", 5)
	f.SetColWidth(sheet, "B", "B", 10)
	f.SetColWidth(sheet, "C", "C", 8)
	for i := 0; i < len(dates); i++ {
		name, _ := excelize.ColumnNumberToName(4 + i)
		f.SetColWidth(sheet, name, name, 3.5)
	}

	writeXLSX(c, f, fname)
}

// safeDispName 去除会破坏 Content-Disposition 头的特殊字符（引号/分号/控制符），保留中文
func safeDispName(name string) string {
	return strings.Map(func(r rune) rune {
		if r == '"' || r == ';' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, name)
}

type batchReq struct {
	IDs    []uint `json:"ids"`
	Action string `json:"action"` // complete | reopen | delete
}

// BatchTasks POST /api/tasks/batch 批量完成/重开/删除
func BatchTasks(c *gin.Context) {
	ResetRecurringTasks() // 周期任务跨日/跨月自动回到待办（幂等，同一周期只落库一次）

	var req batchReq
	if err := c.ShouldBindJSON(&req); err != nil || len(req.IDs) == 0 {
		c.JSON(400, gin.H{"error": "请选择至少一条任务"})
		return
	}
	if req.Action != "complete" && req.Action != "reopen" && req.Action != "delete" {
		c.JSON(400, gin.H{"error": "未知操作"})
		return
	}
	cl := currentClaims(c)
	scope := deptScopeIDs(c)
	done, skipped := 0, 0
	for _, id := range req.IDs {
		var t models.Task
		if err := db.DB.First(&t, id).Error; err != nil {
			skipped++
			continue
		}
		if len(scope) > 0 && !containsUint(scope, t.DeptID) {
			skipped++
			continue
		}
		switch req.Action {
		case "delete":
			if err := db.DB.Delete(&t).Error; err != nil {
				skipped++
				continue
			}
			addLog(c, cl.UserID, cl.Username, "批量删除任务: "+t.Title)
		case "complete":
			if t.Status == models.TaskStatusDone {
				done++
				continue
			}
			t.Status = models.TaskStatusDone
			t.CompletedBy = cl.Username
			now := time.Now()
			t.CompletedAt = now
			db.DB.Save(&t)
			_ = db.DB.Create(&models.TaskCompletion{
				TaskID: t.ID, TaskTitle: t.Title, UserID: cl.UserID, UserName: cl.Username,
				DeptID: t.DeptID, CompletedAt: now,
			}).Error
			addLog(c, cl.UserID, cl.Username, "批量完成任务: "+t.Title)
		case "reopen":
			if t.Status == models.TaskStatusTodo {
				done++
				continue
			}
			t.Status = models.TaskStatusTodo
			t.CompletedBy = ""
			db.DB.Save(&t)
			addLog(c, cl.UserID, cl.Username, "批量重开任务: "+t.Title)
		}
		done++
	}
	c.JSON(200, gin.H{"ok": true, "processed": done, "skipped": skipped})
}

// ===================== 邮件通知配置 =====================

type smtpReq struct {
	SmtpHost     string `json:"smtp_host"`
	SmtpPort     int    `json:"smtp_port"`
	SmtpUser     string `json:"smtp_user"`
	SmtpPass     string `json:"smtp_pass"`
	SmtpFrom     string `json:"smtp_from"`
	NotifyEmails string `json:"notify_emails"`
}

// UpdateSMTP POST /api/settings/smtp 超管配置邮件通知（保存前自动连通性校验）
func UpdateSMTP(c *gin.Context) {
	var req smtpReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": "请求格式错误"})
		return
	}
	var s models.Setting
	db.DB.FirstOrCreate(&s, models.Setting{ID: 1})
	// 生效配置：新值覆盖旧值；密码留空则沿用已存储的
	host, port := req.SmtpHost, req.SmtpPort
	user, from := req.SmtpUser, req.SmtpFrom
	emails := req.NotifyEmails
	pass := req.SmtpPass
	if pass == "" {
		pass, _ = db.Decrypt(s.SmtpPass)
	}
	if from == "" {
		from = user
	}
	// 保存前连通性校验：主机+端口+接收邮箱齐全时先发测试邮件，失败则不保存
	if host != "" && port != 0 && emails != "" {
		to := strings.Split(emails, ",")
		if err := sendEmail(host, port, user, pass, from, to, "排班工作台配置校验", "✅ 邮件配置保存成功，这是一封自动校验邮件。"); err != nil {
			c.JSON(400, gin.H{"error": "SMTP 校验失败（配置未保存）: " + err.Error()})
			return
		}
	}
	s.SmtpHost = req.SmtpHost
	s.SmtpPort = req.SmtpPort
	s.SmtpUser = req.SmtpUser
	s.SmtpFrom = from
	s.NotifyEmails = req.NotifyEmails
	if req.SmtpPass != "" {
		if enc, e := db.Encrypt(req.SmtpPass); e == nil {
			s.SmtpPass = enc
		}
	}
	if err := db.DB.Save(&s).Error; err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	addLog(c, currentClaims(c).UserID, currentClaims(c).Username, "更新邮件通知配置")
	c.JSON(200, gin.H{"ok": true})
}

// UpdateLogRetention POST /api/settings/log-retention 设置审计日志保留天数（仅超管）
func UpdateLogRetention(c *gin.Context) {
	var req struct {
		Days int `json:"days"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Days < 0 || req.Days > 3650 {
		c.JSON(400, gin.H{"error": "保留天数需在 0-3650 之间（0 表示永久保留）"})
		return
	}
	var s models.Setting
	db.DB.FirstOrCreate(&s, models.Setting{ID: 1})
	s.LogRetentionDays = req.Days
	if err := db.DB.Save(&s).Error; err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	addLog(c, currentClaims(c).UserID, currentClaims(c).Username, fmt.Sprintf("更新日志保留策略: %d 天", req.Days))
	c.JSON(200, gin.H{"ok": true})
}

// TestEmail POST /api/settings/test-email 发送测试邮件
func TestEmail(c *gin.Context) {
	var s models.Setting
	db.DB.FirstOrCreate(&s, models.Setting{ID: 1})
	if s.SmtpHost == "" || s.SmtpPort == 0 || s.NotifyEmails == "" {
		c.JSON(400, gin.H{"error": "请先完整配置 SMTP 主机、端口与接收邮箱"})
		return
	}
	to := strings.Split(s.NotifyEmails, ",")
	pass, _ := db.Decrypt(s.SmtpPass)
	if err := sendEmail(s.SmtpHost, s.SmtpPort, s.SmtpUser, pass, s.SmtpFrom, to, "排班工作台测试邮件", "这是一封来自排班工作台的测试邮件，配置成功！"); err != nil {
		c.JSON(500, gin.H{"error": "发送失败: " + err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true, "msg": "测试邮件已发送"})
}

// sendEmail 发送邮件，自动区分 465(隐式TLS) 与 587/25(STARTTLS)
func sendEmail(host string, port int, user, pass, from string, to []string, subject, body string) error {
	var addr string
	if !strings.Contains(host, ":") {
		addr = net.JoinHostPort(host, strconv.Itoa(port))
	} else {
		addr = host
	}
	header := textproto.MIMEHeader{}
	header.Set("From", from)
	header.Set("To", strings.Join(to, ", "))
	header.Set("Subject", subject)
	header.Set("MIME-Version", "1.0")
	header.Set("Content-Type", "text/plain; charset=UTF-8")
	var msg bytes.Buffer
	for k, vv := range header {
		msg.WriteString(k + ": " + vv[0] + "\r\n")
	}
	msg.WriteString("\r\n")
	msg.WriteString(body)

	auth := smtp.PlainAuth("", user, pass, strings.Split(addr, ":")[0])
	if port == 465 {
		// 隐式 TLS
		conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
		if err != nil {
			return err
		}
		defer conn.Close()
		tlsConn, err := tls.DialWithDialer(&net.Dialer{Timeout: 10 * time.Second}, "tcp", addr, &tls.Config{ServerName: strings.Split(addr, ":")[0]})
		if err != nil {
			return err
		}
		client, err := smtp.NewClient(tlsConn, strings.Split(addr, ":")[0])
		if err != nil {
			return err
		}
		defer client.Quit()
		if err := client.Auth(auth); err != nil {
			return err
		}
		if err := client.Mail(from); err != nil {
			return err
		}
		for _, rcpt := range to {
			if err := client.Rcpt(strings.TrimSpace(rcpt)); err != nil {
				return err
			}
		}
		wc, err := client.Data()
		if err != nil {
			return err
		}
		_, err = wc.Write(msg.Bytes())
		if err != nil {
			return err
		}
		return wc.Close()
	}
	// STARTTLS
	client, err := smtp.Dial(addr)
	if err != nil {
		return err
	}
	defer client.Quit()
	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(nil); err != nil {
			return err
		}
	}
	if err := client.Auth(auth); err != nil {
		return err
	}
	if err := client.Mail(from); err != nil {
		return err
	}
	for _, rcpt := range to {
		if err := client.Rcpt(strings.TrimSpace(rcpt)); err != nil {
			return err
		}
	}
	wc, err := client.Data()
	if err != nil {
		return err
	}
	_, err = wc.Write(msg.Bytes())
	if err != nil {
		return err
	}
	return wc.Close()
}

// ===================== 登录失败限流 =====================

type loginAttempt struct {
	count     int
	firstTime time.Time
	lockUntil time.Time
}

const (
	loginWindow         = 10 * time.Minute
	loginLockDuration   = 15 * time.Minute
	loginLockThreshold  = 5
	loginSweepInterval  = time.Minute
	loginMaxMapEntries  = 20000
	loginForceSweepSize = 5000
)

var (
	loginMutex     sync.Mutex
	loginAttempts  = map[string]*loginAttempt{} // key: username|ip
	loginLastSweep time.Time
)

// sweepLoginAttemptsLocked 清理已过期且未锁定的条目并限制 map 上限（调用方须持有 loginMutex），
// 防止攻击者用海量不同 username|ip 组合导致内存无限增长。
func sweepLoginAttemptsLocked(now time.Time) {
	if len(loginAttempts) == 0 {
		return
	}
	if now.Sub(loginLastSweep) >= loginSweepInterval || len(loginAttempts) >= loginForceSweepSize {
		loginLastSweep = now
		for k, a := range loginAttempts {
			if now.Sub(a.firstTime) > loginWindow && !now.Before(a.lockUntil) {
				delete(loginAttempts, k)
			}
		}
	}
	if len(loginAttempts) <= loginMaxMapEntries {
		return
	}
	// 极端洪峰超上限时，淘汰当前未处于锁定期的最老条目
	type item struct {
		k  string
		ft time.Time
	}
	cands := make([]item, 0, len(loginAttempts))
	for k, a := range loginAttempts {
		if !now.Before(a.lockUntil) {
			cands = append(cands, item{k, a.firstTime})
		}
	}
	for len(loginAttempts) > loginMaxMapEntries && len(cands) > 0 {
		oldestIdx := 0
		for i := 1; i < len(cands); i++ {
			if cands[i].ft.Before(cands[oldestIdx].ft) {
				oldestIdx = i
			}
		}
		delete(loginAttempts, cands[oldestIdx].k)
		cands = append(cands[:oldestIdx], cands[oldestIdx+1:]...)
	}
}

// checkLoginThrottle 校验登录限流：同一 账号+IP 10 分钟内失败 5 次，锁定 15 分钟
// 返回 (locked bool, retryAfter string)
func checkLoginThrottle(key string) (bool, string) {
	loginMutex.Lock()
	defer loginMutex.Unlock()
	now := time.Now()
	sweepLoginAttemptsLocked(now)
	a, ok := loginAttempts[key]
	if !ok {
		return false, ""
	}
	if now.Before(a.lockUntil) {
		left := int(a.lockUntil.Sub(now).Seconds())
		return true, strconv.Itoa(left)
	}
	return false, ""
}

// recordLoginFailure 记录一次登录失败
func recordLoginFailure(key string) {
	loginMutex.Lock()
	defer loginMutex.Unlock()
	now := time.Now()
	sweepLoginAttemptsLocked(now)
	a, ok := loginAttempts[key]
	if !ok || now.Sub(a.firstTime) > loginWindow {
		loginAttempts[key] = &loginAttempt{count: 1, firstTime: now}
		return
	}
	a.count++
	if a.count >= loginLockThreshold {
		a.lockUntil = now.Add(loginLockDuration)
	}
}

// resetLoginFailure 登录成功后清除限流计数
func resetLoginFailure(key string) {
	loginMutex.Lock()
	defer loginMutex.Unlock()
	delete(loginAttempts, key)
}

// clearAllLoginAttempts 数据库整体还原后清空登录失败内存计数，避免旧库锁定状态影响新库账号。
func clearAllLoginAttempts() {
	loginMutex.Lock()
	loginAttempts = map[string]*loginAttempt{}
	loginLastSweep = time.Time{}
	loginMutex.Unlock()
}

// UnlockLogin POST /api/auth/unlock 超管手动解除某账号的登录锁定（清除该账号所有 IP 的锁定记录）
func UnlockLogin(c *gin.Context) {
	var req struct {
		Username string `json:"username"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.Username) == "" {
		c.JSON(400, gin.H{"error": "请提供要解锁的账号"})
		return
	}
	uname := strings.TrimSpace(req.Username)
	loginMutex.Lock()
	cleared := 0
	for k := range loginAttempts {
		if strings.HasPrefix(k, uname+"|") {
			delete(loginAttempts, k)
			cleared++
		}
	}
	loginMutex.Unlock()
	addLog(c, currentClaims(c).UserID, currentClaims(c).Username, "解除登录锁定: "+uname)
	c.JSON(200, gin.H{"ok": true, "cleared": cleared})
}

// ===================== 密码强度校验 =====================

// validPassword 密码至少 8 位，且必须同时包含字母与数字（禁止纯数字/纯字母弱密码）
func validPassword(p string) bool {
	if len(p) < 8 {
		return false
	}
	hasDigit, hasLetter := false, false
	for _, ch := range p {
		if ch >= '0' && ch <= '9' {
			hasDigit = true
		}
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') {
			hasLetter = true
		}
	}
	return hasDigit && hasLetter
}
