package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"shiftworkbench/internal/config"
	"shiftworkbench/internal/db"
	"shiftworkbench/internal/logger"
	"shiftworkbench/internal/models"
	"shiftworkbench/internal/session"
	"shiftworkbench/internal/system"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// backupLock 保护备份创建过程，避免定时器与手动备份并发写同一目录
var backupLock sync.Mutex

// BackupInfo 备份文件元数据
type BackupInfo struct {
	ID        string `json:"id"`         // 文件名（含 .db）
	Name      string `json:"name"`       // 文件名（含 .db）
	CreatedAt string `json:"created_at"` // 文件修改时间
	Size      int64  `json:"size"`       // 本地文件字节数
	Type      string `json:"type"`       // manual | auto
	Scope     string `json:"scope"`      // all|schedule|task|user（备份内容范围，v0.2.0）
	Remote    bool   `json:"remote"`     // 是否额外复制到异地
}

// backupScopeTag 备份范围 → 文件名中的短标签；校验合法范围，非法回退 all。
func backupScopeTag(scope string) string {
	switch scope {
	case "schedule", "task", "user", "knowledge":
		return scope
	default:
		return "all"
	}
}

// parseScopeTag 从文件名解析备份范围标签（兼容旧版本无标签的文件，回退 all）
func parseScopeTag(name string) string {
	// 形如 swb-backup-schedule-auto-2026...db 或 swb-backup-schedule-2026...db
	rest := name
	if len(rest) > len(backupPrefix) && rest[:len(backupPrefix)] == backupPrefix {
		rest = rest[len(backupPrefix):]
	}
	// rest 开头是 scope 或直接是 auto-/时间戳（旧版）
	for _, s := range []string{"schedule", "task", "user", "knowledge", "all"} {
		if len(rest) > len(s) && rest[:len(s)] == s && (rest[len(s)] == '-' || rest[len(s)] == '_') {
			return s
		}
	}
	return "all"
}

// backupConfig 自动备份配置，持久化于 <BackupDir>/config.json
type backupConfig struct {
	Frequency string `json:"frequency"`  // none | daily | weekly
	Retention int    `json:"retention"`  // 保留份数（含 local）
	RemoteDir string `json:"remote_dir"` // 异地备份目录（可选）
}

const backupPrefix = "swb-backup-"
const backupExt = ".db"

// backupDir 返回本地备份目录并确保存在
func backupDir() (string, error) {
	dir := config.C.BackupDir
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// configPath 返回 config.json 路径
func configPath() string {
	return filepath.Join(config.C.BackupDir, "config.json")
}

// readBackupConfig 读取自动备份配置（不存在返回默认 none）
func readBackupConfig() backupConfig {
	cfg := backupConfig{Frequency: "none", Retention: 7, RemoteDir: ""}
	b, err := os.ReadFile(configPath())
	if err == nil {
		_ = json.Unmarshal(b, &cfg)
	}
	if cfg.Retention <= 0 {
		cfg.Retention = 7
	}
	// WebDAV 地址加密存储，读取时解密
	if strings.HasPrefix(cfg.RemoteDir, "dav:") {
		if dec, e := db.Decrypt(strings.TrimPrefix(cfg.RemoteDir, "dav:")); e == nil {
			cfg.RemoteDir = dec
		} else {
			cfg.RemoteDir = ""
		}
	}
	return cfg
}

// writeBackupConfig 写入自动备份配置
func writeBackupConfig(cfg backupConfig) error {
	if _, err := backupDir(); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(configPath(), b, 0o644)
}

// checkpoint 尝试将 WAL 落盘，确保文件复制时数据完整（best-effort）
func checkpoint() {
	_ = db.DB.Exec("PRAGMA wal_checkpoint(TRUNCATE)").Error
}

// snapshotDB 通过 SQLite VACUUM INTO 在单一事务内导出一致性数据库副本，
// 取代「wal_checkpoint + 复制在线文件」，避免复制出撕裂（半写）的 -wal/-shm 导致还原失败（P1-4 修复）。
// dst 必须不存在；调用方传入的是带时间戳的全新路径。
func snapshotDB(dst string) error {
	if _, err := os.Stat(dst); err == nil {
		_ = os.Remove(dst)
	}
	if err := db.DB.Exec(fmt.Sprintf("VACUUM INTO %q", dst)).Error; err != nil {
		_ = os.Remove(dst)
		return fmt.Errorf("数据库快照失败: %w", err)
	}
	return nil
}

// copyFile 整文件复制（直接文件复制，最可靠）
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err = io.Copy(out, in); err != nil {
		return err
	}
	return out.Sync()
}

// dirExists 判断目录是否存在
func dirExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

// copyDir 递归复制目录（用于把知识库附件目录一并打包进备份）。
// 目标已存在的文件会被覆盖；目标多出的文件保留（还原不刻意删当前多余文件）。
func copyDir(src, dst string) error {
	if !dirExists(src) {
		return nil
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, e := range entries {
		sp := filepath.Join(src, e.Name())
		dp := filepath.Join(dst, e.Name())
		if e.IsDir() {
			if err := copyDir(sp, dp); err != nil {
				return err
			}
			continue
		}
		if err := copyFile(sp, dp); err != nil {
			return err
		}
	}
	return nil
}

// CreateBackup 生成一份当前数据库的备份。bType 为 manual/auto；scope 为 all|schedule|task|user。
// 说明：底层为整库 SQLite 快照，保证还原可靠且不破坏其他数据；scope 作为备份范围标签组织区分，
// 跨类型细分数据可另用各模块的 CSV/Excel 导出。scope 非法时回退 all。
func CreateBackup(bType, scope string) (*BackupInfo, error) {
	backupLock.Lock()
	defer backupLock.Unlock()

	dir, err := backupDir()
	if err != nil {
		return nil, err
	}
	checkpoint()

	src := config.C.DBPath
	if _, err := os.Stat(src); err != nil {
		return nil, fmt.Errorf("源数据库不存在: %w", err)
	}

	scopeTag := backupScopeTag(scope)
	ts := time.Now().Format("2006-01-02-150405")
	now := time.Now()
	typeTag := ""
	if bType == "auto" {
		typeTag = "auto-"
	}
	// 形如 swb-backup-<scope>-<auto-><ts>.db（旧版无 scope 段，列表解析时回退 all）
	name := backupPrefix + scopeTag + "-" + typeTag + ts + backupExt
	localPath := filepath.Join(dir, name)
	if err := snapshotDB(localPath); err != nil {
		return nil, err
	}

	// 知识库附件（图片/文档等磁盘文件）随数据库一起打包，否则还原后图片失效。
	// 以 <备份名>.att 目录形式放在备份旁；还原时整体拷回附件目录。
	if attSrc := kAttachmentDir(); dirExists(attSrc) {
		_ = copyDir(attSrc, localPath+".att")
	}

	info := &BackupInfo{
		ID:        name,
		Name:      name,
		CreatedAt: now.Format("2006-01-02 15:04:05"),
		Size:      0, // 由 ListBackups 从文件信息填充
		Type:      bType,
		Scope:     scopeTag,
		Remote:    false,
	}

	// 异地备份：WebDAV 上传 或 本地另一目录（兼容旧配置）
	cfg := readBackupConfig()
	if cfg.RemoteDir != "" {
		if isWebDAVURL(cfg.RemoteDir) {
			if err := uploadToWebDAV(cfg.RemoteDir, localPath, name); err == nil {
				info.Remote = true
				cleanupRemoteRetention(cfg.RemoteDir, cfg.Retention)
			} else {
				// 上传失败记录日志，不中断本地备份
				_ = db.DB.Create(&models.Log{Action: "异地备份失败: " + err.Error()}).Error
			}
		} else {
			if err := os.MkdirAll(cfg.RemoteDir, 0o755); err == nil {
				if rerr := copyFile(localPath, filepath.Join(cfg.RemoteDir, name)); rerr == nil {
					info.Remote = true
				}
			}
		}
	}

	// 自动清理：保留份数超出则删最旧的（按文件名时间排序）
	enforceRetentionLocked(cfg.Retention)
	return info, nil
}

// enforceRetentionLocked 在已持有 backupLock 时清理最旧备份
func enforceRetentionLocked(retention int) {
	dir, err := backupDir()
	if err != nil || retention <= 0 {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var files []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if len(e.Name()) > len(backupPrefix) && e.Name()[:len(backupPrefix)] == backupPrefix && filepath.Ext(e.Name()) == backupExt {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files) // 文件名含时间戳，字典序即时间序
	if len(files) > retention {
		for _, old := range files[:len(files)-retention] {
			_ = os.Remove(filepath.Join(dir, old))
			_ = os.RemoveAll(filepath.Join(dir, old+".att"))
		}
	}
}

// ListBackups 列出本地已有备份
func ListBackups() ([]BackupInfo, error) {
	dir, err := backupDir()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	cfg := readBackupConfig()
	var list []BackupInfo
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		nm := e.Name()
		if len(nm) <= len(backupPrefix) || nm[:len(backupPrefix)] != backupPrefix || filepath.Ext(nm) != backupExt {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		// 类型：文件名含 "-auto-" 段视为 auto，否则 manual
		bType := "manual"
		if strings.Contains(nm, "-auto-") {
			bType = "auto"
		}
		list = append(list, BackupInfo{
			ID:        nm,
			Name:      nm,
			CreatedAt: fi.ModTime().Format("2006-01-02 15:04:05"),
			Size:      fi.Size(),
			Type:      bType,
			Scope:     parseScopeTag(nm),
			Remote:    cfg.RemoteDir != "",
		})
	}
	// 按名称倒序（最新在前）
	sort.Slice(list, func(i, j int) bool { return list[i].Name > list[j].Name })
	return list, nil
}

// DownloadBackup 返回备份文件供前端下载
func DownloadBackup(c *gin.Context, id string) {
	dir, err := backupDir()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "备份目录不可用"})
		return
	}
	path := filepath.Join(dir, filepath.Base(id))
	if _, err := os.Stat(path); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "备份不存在"})
		return
	}
	c.FileAttachment(path, filepath.Base(id))
}

// 测试注入点：用于模拟还原后重开数据库失败的场景，生产保持默认 db.Reopen。
var restoreReopenDB = db.Reopen

// RestoreMaintenanceGuard 在数据库还原窗口内对 /api 普通请求快速返回 503，防止并发读写旧连接或半成品状态。
func RestoreMaintenanceGuard() gin.HandlerFunc {
	return func(c *gin.Context) {
		if db.IsRestoring() && strings.HasPrefix(c.Request.URL.Path, "/api/") {
			p := c.Request.URL.Path
			if p != "/api/health" && p != "/api/version" {
				c.Header("Retry-After", "3")
				c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
					"error":       "系统正在还原备份，请稍后重试",
					"maintenance": true,
				})
				return
			}
		}
		c.Next()
	}
}

// RestoreBackup 原子还原备份：
//  1. 先对源备份做完整性与演练迁移校验，不通过则线上库不动；
//  2. 用 VACUUM INTO 导出当前库一致性回滚快照（原子替换 .bak-before-restore）；
//  3. 进入维护态（其余 /api 返回 503）→ 先关闭数据库连接池 → 同目录临时文件 + os.Rename 原子替换主库；
//  4. 重开连接并迁移 schema；任一步失败自动用回滚快照原子换回并恢复连接；
//  5. 成功后重载 RBAC 权限种子与缓存、系统时区，清空旧会话/登录锁定内存，并原子替换知识库附件目录。
func RestoreBackup(id string) error {
	backupLock.Lock()
	defer backupLock.Unlock()

	dir, err := backupDir()
	if err != nil {
		return err
	}
	base := filepath.Base(id)
	if strings.Contains(base, string(os.PathSeparator)) || filepath.Ext(base) != backupExt {
		return fmt.Errorf("备份文件名不合法")
	}
	src := filepath.Join(dir, base)
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("备份不存在")
	}
	if db.DB == nil {
		return fmt.Errorf("当前数据库连接未初始化")
	}

	// 1) 源备份预检（不改线上库）
	vr, err := verifyBackupFile(src, db.DB)
	if err != nil {
		return fmt.Errorf("备份校验失败（未改动线上数据）: %w", err)
	}
	if vr == nil || vr.Verdict == "fail" {
		msg := "未知原因"
		if vr != nil && vr.Message != "" {
			msg = vr.Message
		}
		return fmt.Errorf("备份文件校验未通过（未改动线上数据）: %s", msg)
	}

	// 进入维护态（HTTP 请求守卫据此拦截新写入）
	db.SetRestoring(true)
	defer db.SetRestoring(false)

	// 2) 一致性回滚快照（VACUUM INTO 单事务导出，非裸拷文件）
	rollbackTmp := config.C.DBPath + ".rb-tmp-" + randHex(4) + ".db"
	defer os.Remove(rollbackTmp)
	if err := snapshotDB(rollbackTmp); err != nil {
		return fmt.Errorf("创建还原前回滚快照失败（已中止）: %w", err)
	}
	rollbackPath := config.C.DBPath + ".bak-before-restore"
	_ = os.Remove(rollbackPath)
	if err := os.Rename(rollbackTmp, rollbackPath); err != nil {
		return fmt.Errorf("保存回滚快照失败（已中止）: %w", err)
	}

	// 3) 附件先暂存到目标同盘临时目录（复制失败直接中止，线上库未动）
	var attStage, attDst string
	if attSrc := src + ".att"; dirExists(attSrc) {
		attDst = kAttachmentDir()
		if attDst != "" {
			attStage = attDst + ".restore-stage-" + randHex(4)
			_ = os.RemoveAll(attStage)
			defer os.RemoveAll(attStage)
			if err := copyDir(attSrc, attStage); err != nil {
				return fmt.Errorf("暂存知识库附件失败（未改动线上数据）: %w", err)
			}
		}
	}

	// 4) 先关连接池，再同目录 staging + 原子 Rename 替换主库文件
	db.CloseCurrent()
	_ = os.Remove(config.C.DBPath + "-wal")
	_ = os.Remove(config.C.DBPath + "-shm")

	staged := config.C.DBPath + ".restore-new-" + randHex(4) + ".db"
	defer os.Remove(staged)
	if err := copyFile(src, staged); err != nil {
		_ = restoreReopenDB() // 线上原库文件尚未动过，直接重开
		return fmt.Errorf("写入待替换数据库失败，已恢复原连接: %w", err)
	}
	if err := os.Rename(staged, config.C.DBPath); err != nil {
		_ = restoreReopenDB()
		return fmt.Errorf("原子替换数据库文件失败，已恢复原连接: %w", err)
	}

	// 5) 重开新库并做 schema 迁移；失败则原子换回回滚快照
	if err := restoreReopenDB(); err != nil {
		logger.Error("backup", "还原后重开数据库失败: %v，执行自动回滚", err)
		db.CloseCurrent()
		_ = os.Remove(config.C.DBPath + "-wal")
		_ = os.Remove(config.C.DBPath + "-shm")
		if rerr := os.Rename(rollbackPath, config.C.DBPath); rerr != nil {
			_ = copyFile(rollbackPath, config.C.DBPath)
		}
		if rbErr := restoreReopenDB(); rbErr != nil {
			return fmt.Errorf("还原失败（%v），且自动回滚重开失败（%v），请用备份目录/数据目录下的 .bak-before-restore 手动恢复", err, rbErr)
		}
		return fmt.Errorf("还原失败，已自动回滚到原数据库: %w", err)
	}

	// 6) 刷新内存态：权限缓存与新版权限树、时区、在线会话、登录锁定
	system.ResetRuntimeCaches()
	if _, serr := system.Seed(); serr != nil {
		logger.Warn("backup", "还原后补齐 RBAC 菜单/权限种子出现告警: %v", serr)
	}
	var st models.Setting
	if db.DB.FirstOrCreate(&st, models.Setting{ID: 1}).Error == nil && st.Timezone != "" {
		if loc, lerr := time.LoadLocation(st.Timezone); lerr == nil {
			config.SetTZ(loc) // 仅更新受锁内部时区，不写 time.Local
		}
	}
	session.ClearAll()
	clearAllLoginAttempts()

	// 7) 原子切换附件目录（有备份附件时整体替换，不留新旧混杂文件）
	if attStage != "" && attDst != "" {
		oldDir := attDst + ".old-" + randHex(3)
		hadOld := dirExists(attDst)
		if hadOld {
			_ = os.Rename(attDst, oldDir)
		}
		if err := os.Rename(attStage, attDst); err != nil {
			if hadOld {
				_ = os.Rename(oldDir, attDst)
			}
			logger.Error("backup", "数据库已还原，但附件目录原子切换失败: %v（暂存目录 %s 已保留）", err, attStage)
		} else {
			_ = os.RemoveAll(oldDir)
		}
	}
	logger.Info("backup", "数据库还原完成：%s（回滚快照保留于 %s）", base, rollbackPath)
	return nil
}

// DeleteBackup 删除某个备份
func DeleteBackup(id string) error {
	backupLock.Lock()
	defer backupLock.Unlock()
	dir, err := backupDir()
	if err != nil {
		return err
	}
	path := filepath.Join(dir, filepath.Base(id))
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("备份不存在")
	}
	_ = os.RemoveAll(path + ".att")
	return os.Remove(path)
}

// ---- HTTP handlers ----

// ListBackupsHandler GET /backups
func ListBackupsHandler(c *gin.Context) {
	list, err := ListBackups()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, list)
}

// CreateBackupHandler POST /backups 立即手动备份（支持 ?scope=all|schedule|task|user，默认 all）
func CreateBackupHandler(c *gin.Context) {
	scope := backupScopeTag(strings.ToLower(strings.TrimSpace(c.Query("scope"))))
	info, err := CreateBackup("manual", scope)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	addLog(c, currentClaims(c).UserID, currentClaims(c).Username, "创建手动备份 "+info.Name)
	c.JSON(http.StatusOK, info)
}

// DownloadBackupHandler GET /backups/:id/download
func DownloadBackupHandler(c *gin.Context) {
	DownloadBackup(c, c.Param("id"))
}

// RestoreBackupHandler POST /backups/:id/restore
func RestoreBackupHandler(c *gin.Context) {
	if err := RestoreBackup(c.Param("id")); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	addLog(c, currentClaims(c).UserID, currentClaims(c).Username, "还原备份 "+c.Param("id"))
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// DeleteBackupHandler DELETE /backups/:id
func DeleteBackupHandler(c *gin.Context) {
	if err := DeleteBackup(c.Param("id")); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	addLog(c, currentClaims(c).UserID, currentClaims(c).Username, "删除备份 "+c.Param("id"))
	c.JSON(http.StatusOK, gin.H{"ok": true})
}

// BackupTableStat 单表行数统计
type BackupTableStat struct {
	Name string `json:"name"`
	Rows int64  `json:"rows"`
}

// BackupVerifyResult 备份校验（演练还原）结果
type BackupVerifyResult struct {
	ID            string            `json:"id"`             // 备份文件名
	Verdict       string            `json:"verdict"`        // ok | warning | fail
	Integrity     string            `json:"integrity"`      // ok | 错误描述
	DrillOK       bool              `json:"drill_ok"`       // 演练还原是否成功
	Tables        []BackupTableStat `json:"tables"`         // 备份内各表行数
	MissingTables []string          `json:"missing_tables"` // 线上应有但备份缺失的表
	Message       string            `json:"message"`        // 结论摘要
}

// tableRows 统计给定库各业务表的行数（排除 sqlite_ 内部表）
func tableRows(d *gorm.DB) ([]BackupTableStat, error) {
	var names []string
	if err := d.Raw("SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name").Scan(&names).Error; err != nil {
		return nil, err
	}
	var stats []BackupTableStat
	for _, n := range names {
		var c int64
		// 表名取自库内 sqlite_master（白名单），加引号防止特殊字符
		if err := d.Raw("SELECT COUNT(*) FROM \"" + n + "\"").Scan(&c).Error; err != nil {
			c = -1
		}
		stats = append(stats, BackupTableStat{Name: n, Rows: c})
	}
	return stats, nil
}

// closeGorm 安全关闭一个 gorm 连接
func closeGorm(d *gorm.DB) {
	if d == nil {
		return
	}
	if sqlDB, e := d.DB(); e == nil {
		_ = sqlDB.Close()
	}
}

// verifyBackupFile 在不触碰线上数据的前提下校验备份可恢复性：
//  1. 将备份复制到临时文件（避免对线上备份文件产生任何副作用）；
//  2. 以只读方式对副本做 PRAGMA integrity_check；
//  3. 演练还原：用与线上相同的连接参数打开副本并 AutoMigrate，
//     验证 schema 一致、可正常打开；再将副本表集合与线上表集合做差集比对。
//
// liveDB 用于获知「线上应有表集合」；src 为已存在的备份文件绝对路径。
// 无论成功失败，都会清理临时文件（-wal/-shm）。
func verifyBackupFile(src string, liveDB *gorm.DB) (*BackupVerifyResult, error) {
	res := &BackupVerifyResult{ID: filepath.Base(src), Verdict: "ok"}

	tmp := filepath.Join(os.TempDir(), fmt.Sprintf("swb-verify-%d.db", time.Now().UnixNano()))
	_ = os.Remove(tmp)
	if err := copyFile(src, tmp); err != nil {
		res.Verdict = "fail"
		res.Integrity = "无法读取备份: " + err.Error()
		res.Message = "备份文件无法读取"
		return res, nil
	}
	defer func() {
		_ = os.Remove(tmp)
		_ = os.Remove(tmp + "-wal")
		_ = os.Remove(tmp + "-shm")
	}()

	// 1) 只读完整性检查
	ro, err := gorm.Open(sqlite.Open("file:"+tmp+"?mode=ro"), &gorm.Config{})
	if err != nil {
		res.Verdict = "fail"
		res.Integrity = "无法打开备份: " + err.Error()
		res.Message = "备份文件损坏或格式不兼容，无法打开"
		return res, nil
	}
	var integrity string
	if e := ro.Raw("PRAGMA integrity_check").Scan(&integrity).Error; e != nil {
		res.Verdict = "fail"
		res.Integrity = e.Error()
	} else if integrity != "ok" {
		res.Verdict = "fail"
		res.Integrity = integrity
		res.Message = "备份存在数据完整性问题"
	} else {
		res.Integrity = "ok"
	}
	if res.Verdict == "fail" {
		closeGorm(ro)
		return res, nil
	}
	bkTables, _ := tableRows(ro)
	res.Tables = bkTables
	closeGorm(ro)

	// 2) 演练还原：用线上相同方式打开副本并迁移
	drill, dErr := gorm.Open(sqlite.Open(db.DSN(tmp)), &gorm.Config{})
	if dErr != nil {
		res.Verdict = "fail"
		res.Message = "演练还原失败（打开临时库）: " + dErr.Error()
		return res, nil
	}
	if mErr := db.MigrateAll(drill); mErr != nil {
		res.Verdict = "fail"
		res.Message = "演练还原失败（schema 校验）: " + mErr.Error()
		closeGorm(drill)
		return res, nil
	}
	closeGorm(drill)

	// 3) 表集合差集比对（备份表 vs 线上应有表）
	liveTables, _ := tableRows(liveDB)
	liveSet := make(map[string]bool, len(liveTables))
	for _, t := range liveTables {
		liveSet[t.Name] = true
	}
	var missing []string
	for _, t := range bkTables {
		if !liveSet[t.Name] {
			missing = append(missing, t.Name)
		}
	}
	res.MissingTables = missing
	if len(missing) > 0 {
		res.Verdict = "warning"
		res.Message = "完整性校验通过、演练还原成功，但备份缺少部分表（可能来自旧版本）: " + strings.Join(missing, ", ")
	} else {
		res.DrillOK = true
		res.Message = "完整性校验通过，演练还原成功"
	}
	return res, nil
}

// VerifyBackupHandler POST /backups/:id/verify 校验指定备份（演练还原，不改动线上数据）
func VerifyBackupHandler(c *gin.Context) {
	dir, err := backupDir()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "备份目录不可用"})
		return
	}
	src := filepath.Join(dir, filepath.Base(c.Param("id")))
	if _, err := os.Stat(src); err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "备份不存在"})
		return
	}
	res, err := verifyBackupFile(src, db.DB)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	addLog(c, currentClaims(c).UserID, currentClaims(c).Username, "校验备份 "+c.Param("id")+" -> "+res.Verdict)
	c.JSON(http.StatusOK, res)
}

// maxBackupImportBytes 导入备份上传体积上限（默认 2 GiB；包内 var 便于测试调整）。
var maxBackupImportBytes int64 = 2 << 30

// ImportBackupHandler POST /backups/import 接收上传的 .db 备份文件，先落临时文件并预检通过后再原子还原。
func ImportBackupHandler(c *gin.Context) {
	// 限制整个 multipart 请求体大小，防止超大上传撑满磁盘
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxBackupImportBytes)
	file, err := c.FormFile("file")
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("读取备份文件失败（或超过 %d GB 上限）: %v", maxBackupImportBytes>>30, err)})
		return
	}
	if !strings.EqualFold(filepath.Ext(file.Filename), backupExt) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "仅支持 .db 备份文件（可通过备份列表的「下载」获得）"})
		return
	}
	if file.Size <= 0 || file.Size > maxBackupImportBytes {
		c.JSON(http.StatusBadRequest, gin.H{"error": "备份文件大小不合法或超过大小上限"})
		return
	}
	f, err := file.Open()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "文件读取失败"})
		return
	}
	defer f.Close()
	dir, err := backupDir()
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "备份目录不可用"})
		return
	}
	// 随机后缀 + O_EXCL 排他创建，杜绝同秒时间戳覆盖已有备份
	dstName := fmt.Sprintf("%simport-%s-%s%s", backupPrefix, time.Now().Format("20060102-150405"), randHex(4), backupExt)
	dst := filepath.Join(dir, dstName)
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "创建备份临时文件失败: " + err.Error()})
		return
	}
	_, cpErr := io.Copy(out, io.LimitReader(f, maxBackupImportBytes+1))
	syncErr := out.Sync()
	closeErr := out.Close()
	if cpErr != nil || syncErr != nil || closeErr != nil {
		_ = os.Remove(dst)
		c.JSON(http.StatusBadRequest, gin.H{"error": "保存备份文件失败（可能超出大小限制或写入错误）"})
		return
	}

	// 还原前先做完整性/演练预检，坏文件直接拒绝并清理，绝不进入换库流程
	if vr, verr := verifyBackupFile(dst, db.DB); verr != nil || vr == nil || vr.Verdict == "fail" {
		_ = os.Remove(dst)
		msg := "备份文件不是有效的 SQLite 数据库或完整性检查未通过"
		if verr != nil {
			msg = verr.Error()
		} else if vr != nil && vr.Message != "" {
			msg = vr.Message
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": "备份校验未通过（未改动当前数据）: " + msg})
		return
	}

	// RestoreBackup 内部还会原子替换并留好回滚快照
	if err := RestoreBackup(dstName); err != nil {
		_ = os.Remove(dst)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "导入还原失败: " + err.Error()})
		return
	}
	addLog(c, currentClaims(c).UserID, currentClaims(c).Username, "导入并还原备份 "+dstName)
	c.JSON(http.StatusOK, gin.H{"ok": true, "file": dstName})
}

// GetBackupConfigHandler GET /backup-config
func GetBackupConfigHandler(c *gin.Context) {
	cfg := readBackupConfig()
	c.JSON(http.StatusOK, cfg)
}

// SaveBackupConfigHandler POST /backup-config
func SaveBackupConfigHandler(c *gin.Context) {
	var req backupConfig
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "请求格式错误"})
		return
	}
	// 前端按钮文案为「关闭」时提交 off，归一为后端约定值 none
	if req.Frequency == "off" {
		req.Frequency = "none"
	}
	if req.Frequency != "none" && req.Frequency != "daily" && req.Frequency != "weekly" {
		req.Frequency = "none"
	}
	if req.Retention <= 0 {
		req.Retention = 7
	}
	// 异地备份：WebDAV 地址保存前先校验连通性，失败则不保存；凭据加密存储（本地路径保持明文兼容）
	if req.RemoteDir != "" && isWebDAVURL(req.RemoteDir) {
		if err := webdavTestConnect(req.RemoteDir); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "异地备份校验失败（未保存）: " + err.Error()})
			return
		}
		if enc, e := db.Encrypt(req.RemoteDir); e == nil {
			req.RemoteDir = "dav:" + enc
		}
	}
	if err := writeBackupConfig(req); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	addLog(c, currentClaims(c).UserID, currentClaims(c).Username, "更新备份配置")
	// 返回解密后的配置，避免前端拿到加密串
	c.JSON(http.StatusOK, readBackupConfig())
}

// StartBackupScheduler 在 main 中 service.Seed() 之后启动自动备份定时器。
// 不依赖系统 cron，纯 Go 后台 goroutine，每分钟检查是否到达计划时间。
// daily：每日 02:30 执行；weekly：每周日 02:30 执行。
func StartBackupScheduler() {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("backup", "自动备份调度器发生 panic: %v", r)
			}
		}()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		var nextRun time.Time
		recompute := func() {
			cfg := readBackupConfig()
			now := time.Now()
			switch cfg.Frequency {
			case "daily":
				next := time.Date(now.Year(), now.Month(), now.Day(), 2, 30, 0, 0, now.Location())
				if !next.After(now) {
					next = next.Add(24 * time.Hour)
				}
				nextRun = next
			case "weekly":
				next := time.Date(now.Year(), now.Month(), now.Day(), 2, 30, 0, 0, now.Location())
				// 找到下一个周日
				for next.Weekday() != time.Sunday || !next.After(now) {
					next = next.Add(24 * time.Hour)
				}
				nextRun = next
			default:
				nextRun = time.Time{} // 关闭
			}
		}
		recompute()
		for range ticker.C {
			if nextRun.IsZero() {
				recompute()
				continue
			}
			if time.Now().Before(nextRun) {
				continue
			}
			// 到达计划时间：执行自动备份（默认全量）
			if _, err := CreateBackup("auto", "all"); err != nil {
				// 仅记录，不中断调度
				logger.Error("backup", "自动备份失败: %v", err)
				_ = db.DB.Create(&models.Log{Action: "自动备份失败: " + err.Error()}).Error
			}
			recompute()
		}
	}()
}

// StartLogRetentionScheduler 审计日志保留策略：每日清理超过保留天数的日志（0=永久保留）。
// 读取 Setting.LogRetentionDays，启动时先清理一次，之后每 24 小时检查。
func StartLogRetentionScheduler() {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("backup", "审计日志清理调度器发生 panic: %v", r)
			}
		}()
		cleanup := func() {
			var s models.Setting
			db.DB.FirstOrCreate(&s, models.Setting{ID: 1})
			if s.LogRetentionDays <= 0 {
				return
			}
			cutoff := time.Now().AddDate(0, 0, -s.LogRetentionDays)
			res := db.DB.Where("created_at < ?", cutoff).Delete(&models.Log{})
			if res.Error != nil {
				logger.Error("backup", "审计日志清理失败: %v", res.Error)
				return
			}
			if res.RowsAffected > 0 {
				_ = db.DB.Create(&models.Log{Action: fmt.Sprintf("自动清理审计日志 %d 条（保留 %d 天）", res.RowsAffected, s.LogRetentionDays)}).Error
			}
		}
		cleanup()
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			cleanup()
		}
	}()
}
