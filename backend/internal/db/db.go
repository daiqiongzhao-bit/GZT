package db

import (
	"strings"
	"sync/atomic"
	"time"

	"shiftworkbench/internal/config"
	"shiftworkbench/internal/models"
	"shiftworkbench/internal/wecompush"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// buildDSN 构造 SQLite 连接串：开启 WAL + 忙等待，避免并发写出现 "database is locked"，
// 并提升读并发；同时限制连接池，避免句柄耗尽。
func buildDSN(path string) string {
	dsn := path
	if !strings.HasPrefix(dsn, "file:") {
		dsn = "file:" + dsn
	}
	if !strings.Contains(dsn, "_pragma") {
		dsn += "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	}
	return dsn
}

var DB *gorm.DB

func Init() error {
	var err error
	DB, err = gorm.Open(sqlite.Open(buildDSN(config.C.DBPath)), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return err
	}
	// 连接池：WAL 下允许多读 + 单写，限制连接数避免句柄耗尽
	if sqlDB, e := DB.DB(); e == nil {
		sqlDB.SetMaxOpenConns(25)
		sqlDB.SetMaxIdleConns(5)
		sqlDB.SetConnMaxLifetime(10 * time.Minute)
	}
	if err := MigrateAll(DB); err != nil {
		return err
	}
	migrateRbacEnforceToOn(DB)
	return nil
}

// migrateRbacEnforceToOn 一次性把历史库中默认的 log（观察模式）升级为 on（正式拦截）。
// 通过 rbac_on_migrated 标记保证只执行一次：之后超管在后台手动切回 log/off 不会在重启时被覆盖。
func migrateRbacEnforceToOn(d *gorm.DB) {
	d.Model(&models.Setting{}).
		Where("rbac_on_migrated = ? AND (rbac_enforce IS NULL OR rbac_enforce = '' OR rbac_enforce = 'log')", false).
		Updates(map[string]interface{}{"rbac_enforce": "on", "rbac_on_migrated": true})
	d.Model(&models.Setting{}).
		Where("rbac_on_migrated = ? AND rbac_enforce IN ('on', 'off')", false).
		Update("rbac_on_migrated", true)
}

// DSN 返回给定路径的 SQLite 连接串（与 Init 一致：WAL + 忙等待）。
// 供备份校验「演练还原」等场景按线上相同方式打开临时库。
func DSN(path string) string {
	return buildDSN(path)
}

// MigrateAll 对给定连接执行与线上完全一致的 AutoMigrate（仅新增表/列，不删不删列），
// 供 Init、备份还原演练、一致性校验等复用，避免表清单在多处分叉。
func MigrateAll(d *gorm.DB) error {
	return d.AutoMigrate(
		&models.Department{},
		&models.ShiftConfig{},
		&models.User{},
		&models.Schedule{},
		&models.Task{},
		&models.TaskCompletion{},
		&models.Webhook{},
		&models.Setting{},
		&models.Log{},
		&models.Template{},
		&models.Notification{},
		&models.ScheduledBroadcast{},
		&models.PushSubscription{},
		&models.KnowledgeEntry{},
		&models.KnowledgeAttachment{},
		&models.KnowledgeTempAttachment{},
		&models.KnowledgeChangeLog{},
		&models.KnowledgeComment{},
		&models.KnowledgeVersion{},
		&models.KnowledgeTemplate{},
		&models.KnowledgeLink{},
		// v0.31.0 知识库编辑草稿（自动保存双写，与已发布条目分离）
		&models.KnowledgeDraft{},
		&models.WorkLog{},
		&models.WorkHandover{},
		&models.WorkHandoverEvent{},
		&models.WSFileAttachment{},
		&models.SystemLog{},
		// v0.18.0 排班管理
		&models.ShiftRule{},
		&models.UserShiftPref{},
		&models.ShiftRequest{},
		&models.SpecialWorkDay{},
		&models.SpecialRestDay{},
		// v0.19.3 排班草稿（多版本暂存）
		&models.ShiftPlanDraft{},
		&wecompush.WpTask{},
		&wecompush.WpLog{},
		&wecompush.WpSetting{},
		// v0.39.0 RBAC（权限管理模块）：角色 / 菜单 / 三张关联表。
		// 只新增表，不改不删任何既有列；users.role 保留双读。
		&models.SysRole{},
		&models.SysMenu{},
		&models.SysUserRole{},
		&models.SysRoleMenu{},
		&models.SysRoleDept{},
	)
}

var restoringFlag atomic.Bool

// SetRestoring 标记/解除「数据库还原维护态」（原子变量，供 HTTP 维护守卫快速读取）。
func SetRestoring(v bool) { restoringFlag.Store(v) }

// IsRestoring 返回当前是否处于数据库还原维护态。
func IsRestoring() bool { return restoringFlag.Load() }

// CloseCurrent 关闭当前数据库底层连接池，使残留后台查询立即失败而不是继续写旧文件。
func CloseCurrent() error {
	if DB == nil {
		return nil
	}
	sqlDB, err := DB.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// Reopen 在数据库文件被替换（还原）后，关闭旧连接并基于已读取的配置重新打开，
// 使 DB 指向新的 SQLite 文件。保留 config.C 中已解析的配置。
func Reopen() error {
	sqlDB, err := DB.DB()
	if err == nil {
		_ = sqlDB.Close()
	}
	return Init()
}
