package handlers

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"shiftworkbench/internal/db"
	"shiftworkbench/internal/middleware"
	"shiftworkbench/internal/models"
	"shiftworkbench/internal/session"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

type loginReq struct {
	Username   string `json:"username"`
	Password   string `json:"password"`
	ClientType string `json:"client_type"` // 可选：web/pwa/extension，默认 web
}

// Login 账号密码登录
func Login(c *gin.Context) {
	var req loginReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	clientIP := realClientIP(c)
	throttleKey := req.Username + "|" + clientIP
	if locked, left := checkLoginThrottle(throttleKey); locked {
		c.JSON(http.StatusTooManyRequests, gin.H{"error": "尝试次数过多，账号已临时锁定，请 " + left + " 秒后再试"})
		return
	}
	var user models.User
	if err := db.DB.Preload("Dept").Where("username = ?", req.Username).First(&user).Error; err != nil {
		// 用户不存在时也做一次等成本的 bcrypt 校验，避免通过响应时间枚举有效用户名
		_ = bcrypt.CompareHashAndPassword([]byte("$2a$10$N9qo8uLOickgx2ZMRZoMyeIjZAgcfl7p92ldGxad68LJZdL17lhWy"), []byte(req.Password))
		recordLoginFailure(throttleKey)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "用户名或密码错误"})
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.Password)); err != nil {
		recordLoginFailure(throttleKey)
		addLog(c, user.ID, user.Name, "登录失败（密码错误）来自 "+clientIP)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "用户名或密码错误"})
		return
	}
	if user.Frozen {
		c.JSON(http.StatusForbidden, gin.H{"error": "账号已被冻结，请联系管理员"})
		return
	}
	resetLoginFailure(throttleKey)
	// 记录最近登录时间（持久化，供个人中心展示）
	now := time.Now()
	db.DB.Model(&user).Update("last_login_at", now)
	user.LastLoginAt = &now
	claims := &models.Claims{
		UserID:   user.ID,
		Username: user.Username,
		Role:     user.Role,
		DeptID:   user.DeptID,
	}
	client := models.ClientWeb
	if req.ClientType != "" {
		client = models.ClientType(req.ClientType)
	}
	token, err := middleware.GenerateToken(claims, client)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "令牌生成失败"})
		return
	}
	// 会话跟踪：登录即记录在线（登录方式 / IP / UA）
	session.Track(token, user.ID, user.Username, user.Name, user.DeptID, string(client), clientIP, c.Request.UserAgent())
	addLog(c, user.ID, user.Name, "登录系统")
	c.JSON(http.StatusOK, gin.H{
		"token": token,
		"user":  user,
	})
}

// Logout 退出登录：令当前令牌的会话下线，并记录「退出登录」审计。
// v0.40.8：此前后端没有 /auth/logout，前端通知失效令牌的请求 404 被吞，
// 既没踢会话也没登出留痕——员工管理的登录/登出时间线因此缺一半。
func Logout(c *gin.Context) {
	cl := middleware.GetClaims(c)
	if cl == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "未认证"})
		return
	}
	// 从 Authorization 头取原始令牌（AuthRequired 已保证存在且有效）
	token := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
	// 自增 token_version：AuthRequired 校验的是 token_version，只有它变了旧令牌才真正失效
	// （仅删会话不够——AuthRequired 每次请求会重新 Track，不查会话表）。
	if err := db.DB.Model(&models.User{}).Where("id = ?", cl.UserID).
		Update("token_version", gorm.Expr("token_version + 1")).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "登出失败"})
		return
	}
	session.RemoveByToken(token)
	session.RemoveByUser(cl.UserID)
	var user models.User
	name := ""
	if err := db.DB.First(&user, cl.UserID).Error; err == nil {
		name = user.Name
	}
	addLog(c, cl.UserID, name, "退出登录")
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// UserAuthLogs 某用户的登录/登出时间线（取自操作审计 Log，action 为 登录系统/退出登录）。
// v0.40.8：员工管理「最近登录时间」只有最后一次；这里给每次登录与登出的完整记录。
func UserAuthLogs(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "用户 ID 不合法"})
		return
	}
	limit := 50
	if v := c.Query("limit"); v != "" {
		if n, e := strconv.Atoi(v); e == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	var list []models.Log
	if err := db.DB.Where("user_id = ? AND action IN ?", id, []string{"登录系统", "退出登录"}).
		Order("created_at desc").Limit(limit).Find(&list).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, list)
}

// Me 当前用户信息
func Me(c *gin.Context) {
	cl := middleware.GetClaims(c)
	if cl == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "未认证"})
		return
	}
	var user models.User
	if err := db.DB.Preload("Dept").First(&user, cl.UserID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "用户不存在"})
		return
	}
	c.JSON(http.StatusOK, user)
}

type changePasswordReq struct {
	OldPassword string `json:"old_password"`
	NewPassword string `json:"new_password"`
}

// ChangePassword 自助修改密码（需验证旧密码）
func ChangePassword(c *gin.Context) {
	cl := middleware.GetClaims(c)
	if cl == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "未认证"})
		return
	}
	var req changePasswordReq
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	if !validPassword(req.NewPassword) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "新密码至少 8 位，且需同时包含字母和数字"})
		return
	}
	var user models.User
	if err := db.DB.First(&user, cl.UserID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "用户不存在"})
		return
	}
	if err := bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(req.OldPassword)); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "当前密码不正确"})
		return
	}
	hash, _ := bcrypt.GenerateFromPassword([]byte(req.NewPassword), bcrypt.DefaultCost)
	// 更新密码，同时若处于"必须改密"状态则一并解除（强制改密流程靠此复位）
	updates := map[string]interface{}{"password_hash": string(hash)}
	if user.MustChangePwd {
		updates["must_change_pwd"] = false
	}
	if err := db.DB.Model(&user).Updates(updates).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	addLog(c, user.ID, user.Name, "修改个人密码")
	c.JSON(http.StatusOK, gin.H{"ok": true})
}
