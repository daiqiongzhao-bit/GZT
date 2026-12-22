package handlers

import (
	"sort"
	"strconv"
	"strings"
	"unicode"

	"shiftworkbench/internal/db"
	"shiftworkbench/internal/middleware"
	"shiftworkbench/internal/models"
	"shiftworkbench/internal/system"

	"github.com/gin-gonic/gin"
)

// ============================================================================
// 数据范围助手（v0.39.0 起改为委托 RBAC 数据范围，方案 §3.3/§9.1）
//
// 改造要点：这些函数原来只看 `users.role` 三值枚举 + 本人部门子树；
// 现在统一走 rbac.ResolveScope —— 五档数据范围（全部/自定义/本部门/本部门及以下/仅本人）
// 与多角色并集立刻对**全部既有 handler** 生效，业务代码无需逐个改动。
//
// 语义约定（保持不变，保证既有调用方零改动）：
//   nil  -> 不受限（超级管理员 / data_scope=1 全部）
//   非 nil -> 只允许这些部门 ID
// ============================================================================

// deptScope 返回当前用户的部门锚点；0 表示不受限（超管或"全部"档）。
func deptScope(c *gin.Context) uint {
	sc, err := system.ScopeOf(c)
	if err != nil || sc.All {
		return 0
	}
	return uint(sc.DeptID)
}

// deptScopeIDs 返回当前用户可见的部门 ID 集合（含子孙）；nil 表示不受限。
func deptScopeIDs(c *gin.Context) []uint {
	return system.ScopeIDsOf(c)
}

// managedDeptIDs 返回当前用户可管理的部门 ID 集合；nil 表示不受限。
//
// 采用方案 §8.1「路径 A」：管理边界 == 数据范围（能看的数据就是能管的数据），
// 因此与 deptScopeIDs 同源。需要"可见 ≠ 可管"时改用 system.CanManageDeptStrict。
func managedDeptIDs(c *gin.Context) []uint {
	return system.ScopeIDsOf(c)
}

// canManageDept 判断当前用户能否管理目标部门（超管任意，其余须在自身数据范围内）。
func canManageDept(c *gin.Context, deptID uint) bool {
	ids := managedDeptIDs(c)
	if ids == nil {
		return true
	}
	for _, id := range ids {
		if id == deptID {
			return true
		}
	}
	return false
}

// descendantDeptIDs 返回 deptID 及其全部子孙部门 ID（含自身）。
// v0.39.0 起仅作为兜底工具保留（主路径已由 rbac 的 ancestors 子查询承担）。
func descendantDeptIDs(deptID uint) []uint {
	var all []models.Department
	db.DB.Find(&all)
	children := map[uint][]uint{}
	for _, d := range all {
		children[d.ParentID] = append(children[d.ParentID], d.ID)
	}
	out := []uint{deptID}
	queue := []uint{deptID}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, id := range children[p] {
			out = append(out, id)
			queue = append(queue, id)
		}
	}
	return out
}

// parseDeptID 从 multipart 表单读取 dept_id（导入类接口用）：
// 未传/非法/无权时回退为当前用户部门；超管可指定任意部门。
func parseDeptID(c *gin.Context) uint {
	cl := middleware.GetClaims(c)
	if cl == nil {
		return 0
	}
	s := strings.TrimSpace(c.PostForm("dept_id"))
	if s == "" {
		return cl.DeptID
	}
	id, err := strconv.ParseUint(s, 10, 32)
	if err != nil || id == 0 || !canManageDept(c, uint(id)) {
		return cl.DeptID
	}
	return uint(id)
}

// containsUint 判断切片是否包含指定值
func containsUint(list []uint, v uint) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// currentClaims 便捷获取
func currentClaims(c *gin.Context) *models.Claims {
	return middleware.GetClaims(c)
}

// realClientIP 返回真实客户端 IP。
// 部署在 Docker 端口映射（docker -p / compose ports）下，c.ClientIP() 恒为网桥网关
// 地址（如 172.18.0.1），并非真实用户 IP；若前置了反代（Cloudflare / nginx / caddy），
// 反代会透传 X-Forwarded-For（首个即原始客户端）或 X-Real-IP，优先取之，否则回退 RemoteAddr。
func realClientIP(c *gin.Context) string {
	if c == nil {
		return ""
	}
	if xff := c.GetHeader("X-Forwarded-For"); xff != "" {
		xff = strings.TrimSpace(xff)
		if i := strings.Index(xff, ","); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return xff
	}
	if xri := strings.TrimSpace(c.GetHeader("X-Real-IP")); xri != "" {
		return xri
	}
	// RemoteAddr 形如 1.2.3.4:5678 或 [::1]:5678，去掉端口
	if ra := c.Request.RemoteAddr; ra != "" {
		if i := strings.LastIndex(ra, ":"); i > 0 {
			return ra[:i]
		}
		return ra
	}
	return ""
}

// logUserNameByID 按用户ID反查姓名，用于统一审计「操作人」口径。
// v0.42.0：此前登录类操作写 user.Name（姓名），业务操作写 cl.Username（登录账号/工号），
// 同一个审计表里混着显示工号与姓名。这里统一按 userID 反查姓名，查不到则返回空串由调用方保留原值。
func logUserNameByID(userID uint) string {
	if userID == 0 {
		return ""
	}
	var name string
	row := db.DB.Model(&models.User{}).Where("id = ?", userID).Select("name").Row()
	if row == nil {
		return ""
	}
	_ = row.Scan(&name)
	return name
}

// hydrateLogUserNames 批量把日志里的操作人补成姓名（用于列表/导出展示）。
// 历史记录中 UserName 存的是登录账号（工号）的，这里按 UserID 反查覆盖为姓名；
// UserID=0（系统操作）或查不到用户的保留原值。
func hydrateLogUserNames(list []models.Log) {
	if len(list) == 0 {
		return
	}
	ids := make([]uint, 0, len(list))
	seen := map[uint]bool{}
	for _, l := range list {
		if l.UserID > 0 && !seen[l.UserID] {
			seen[l.UserID] = true
			ids = append(ids, l.UserID)
		}
	}
	if len(ids) == 0 {
		return
	}
	var users []models.User
	if err := db.DB.Where("id IN ?", ids).Find(&users).Error; err != nil {
		return
	}
	nameByID := make(map[uint]string, len(users))
	for _, u := range users {
		nameByID[u.ID] = u.Name
	}
	for i := range list {
		if n, ok := nameByID[list[i].UserID]; ok && n != "" {
			list[i].UserName = n
		}
	}
}

// addLog 记录操作日志（自动带上来源 IP 与 User-Agent；c 可为 nil）
// v0.42.0：操作人统一按 userID 反查姓名写入，消除「工号/姓名」混显。
func addLog(c *gin.Context, userID uint, userName, action string) {
	if n := logUserNameByID(userID); n != "" {
		userName = n
	}
	ip, ua, client := "", "", ""
	if c != nil {
		ip = realClientIP(c)
		ua = c.Request.UserAgent()
		if len(ua) > 255 {
			ua = ua[:255]
		}
		// v0.0.6：操作来源。鉴权请求用令牌里签发的 client（最准）；
		// 未鉴权请求（登录等）读前端显式头 X-Client-Type；再无则兜底 UA 嗅探。
		if cl := middleware.GetClaims(c); cl != nil && cl.Client != "" {
			client = string(cl.Client)
		} else if x := c.GetHeader("X-Client-Type"); x != "" {
			client = x
		} else {
			client = sniffClient(ua)
		}
	}
	_ = db.DB.Create(&models.Log{UserID: userID, UserName: userName, Action: action, IP: ip, UA: ua, Client: client}).Error
}

// clientLabel 将 client 枚举映射为界面可读的「来源」；空/未知返回空串由前端兜底。
// 注意：入库存原始枚举，仅展示时用此函数。
func clientLabel(client string) string {
	switch client {
	case "web":
		return "网页"
	case "pwa":
		return "PWA"
	case "extension":
		return "插件"
	}
	return ""
}

// sniffClient 兜底：GZTExt 是扩展插件自定义 UA 标记（插件暂无独立指纹时兜底用）
func sniffClient(ua string) string {
	if strings.Contains(ua, "GZTExt") {
		return "extension"
	}
	return "unknown"
}

// normalizeMobile 归一化手机号：去掉空格、横线、括号等分隔符，只保留数字。
// 兼容 +86 / 0086 国际区号前缀（自动剥离），保证企业微信 @ 能按纯数字匹配。
// 例：139 0000 0001 -> 13900000001；+86 139 0000 0001 -> 13900000001
func normalizeMobile(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	out := b.String()
	if len(out) == 13 && strings.HasPrefix(out, "86") {
		out = out[2:] // +86 139 7604 1855
	}
	if len(out) == 15 && strings.HasPrefix(out, "0086") {
		out = out[4:] // 0086-13900000001
	}
	return out
}

// unknownScheduleNames 返回班表中「没有系统账号」的人名（按姓名匹配 users）。
// 系统按姓名查手机号做推送 @，无账号的人不会收到任何提醒，导入时务必提示。
func unknownScheduleNames(names map[string]bool) []string {
	if len(names) == 0 {
		return nil
	}
	var users []models.User
	db.DB.Select("name").Find(&users)
	has := map[string]bool{}
	for _, u := range users {
		has[u.Name] = true
	}
	var out []string
	for n := range names {
		if !has[n] {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}
