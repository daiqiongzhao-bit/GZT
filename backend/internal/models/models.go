package models

import (
	"time"

	"github.com/golang-jwt/jwt/v5"
	"gorm.io/gorm"
)

// Role 角色：super_admin 超级管理员 / dept_admin 部门管理员 / executor 执行者
type Role string

const (
	RoleSuperAdmin Role = "super_admin"
	RoleDeptAdmin  Role = "dept_admin"
	RoleExecutor   Role = "executor"
)

// ClientType 令牌客户端类型，用于多端令牌隔离（架构预留，当前仅 web 使用）
type ClientType string

const (
	ClientWeb       ClientType = "web"
	ClientPWA       ClientType = "pwa"
	ClientExtension ClientType = "extension"
)

// 任务类型
const (
	TaskTypeDaily   = "daily"
	TaskTypeMonthly = "monthly"
	TaskTypeOnce    = "once"
)

// 任务状态
const (
	TaskStatusTodo = "todo"
	TaskStatusDone = "done"
)

type Department struct {
	ID       uint   `json:"id" gorm:"primaryKey"`
	Name     string `json:"name" gorm:"size:64;not null"`
	ParentID uint   `json:"parent_id" gorm:"default:0;index"` // 上级部门：0=顶级部门
	// 以下 5 项为 v0.39.0 RBAC 数据权限新增（方案 §6.2）。
	// Ancestors 存"从根到父节点"的路径（逗号分隔含前导 0），用于快速查「本部门及以下」；
	// 原 name 单列唯一索引（idx_departments_name）已改为 (parent_id, name) 联合唯一，见 system.Migrate。
	Ancestors string    `json:"ancestors" gorm:"size:255;default:'0'"`
	Status    int       `json:"status" gorm:"default:0"` // 0 正常 / 1 停用（停用不缩小存量用户数据范围）
	Leader    string    `json:"leader" gorm:"size:64"`   // 负责人
	OrderNum  int       `json:"order_num" gorm:"default:0"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ShiftConfig 部门班次定义：班次名称 + 上下班时间（各部门可不同）
type ShiftConfig struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	DeptID    uint      `json:"dept_id" gorm:"index"`
	Name      string    `json:"name" gorm:"size:16;not null"` // 早班 / 晚班 / 中班 ...
	StartTime string    `json:"start_time" gorm:"size:5"`     // 09:00
	EndTime   string    `json:"end_time" gorm:"size:5"`       // 18:00
	ColorKey  string    `json:"color_key" gorm:"size:20"`     // matrix color key
	CreatedAt time.Time `json:"created_at"`
}

type User struct {
	ID            uint        `json:"id" gorm:"primaryKey"`
	Username      string      `json:"username" gorm:"size:64;not null;uniqueIndex"`
	PasswordHash  string      `json:"-" gorm:"size:128;not null"`
	Name          string      `json:"name" gorm:"size:64;not null"`
	EmpNo         string      `json:"emp_no" gorm:"size:32;index"` // 工号：通知与名单展示用
	Mobile        string      `json:"mobile" gorm:"size:20"`       // 手机号：企业微信@提醒用
	Role          Role        `json:"role" gorm:"size:24;not null;default:executor"`
	DeptID        uint        `json:"dept_id"`
	Frozen        bool        `json:"frozen"`                               // 冻结：禁止登录
	OnLeave       bool        `json:"on_leave" gorm:"default:false"`        // 休假/停职：不计入「全员」当班与推送
	MustChangePwd bool        `json:"must_change_pwd" gorm:"default:false"` // 必须修改密码：弱密码/管理员重置后登录强制改密
	InGroup       bool        `json:"in_group" gorm:"default:false"`        // 已加入企业微信通知群：推送@对象，名单中不重复列出
	TokenVersion  uint        `json:"token_version"`                        // 令牌版本：自增即令所有已签发token失效
	LastLoginAt   *time.Time  `json:"last_login_at"`                        // 最近登录时间（登录成功时写入）
	Dept          *Department `json:"dept,omitempty"`
	CreatedAt     time.Time   `json:"created_at"`
}

// Schedule 班表：某日某部门某班次的多名当班人员
type Schedule struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	Date      string    `json:"date" gorm:"size:10;not null;index"` // YYYY-MM-DD
	Shift     string    `json:"shift" gorm:"size:32;not null"`
	People    string    `json:"people" gorm:"type:text"` // JSON 数组：["林晓","陈默"]
	DeptID    uint      `json:"dept_id" gorm:"index"`
	CreatedAt time.Time `json:"created_at"`
}

// ============ 排班管理（v0.18.0）：规则 / 员工偏好 / 休假需求 / 特殊工作日 ============

// 员工排班模式
const (
	ShiftModeRotate = "rotate" // 参与倒班（默认）
	ShiftModeFixed  = "fixed"  // 固定班次，不参与倒班（如 A 固定行政班）
)

// 员工需求类型
const (
	PrefTypeRest = "rest" // 申请休假（指定日期/区间/每周固定）
	PrefTypeWork = "work" // 申请上班（指定日期/区间/每周固定）
)

// 员工需求重复方式
const (
	PrefRepeatOnce = "once"   // 单次：指定日期或区间
	PrefRepeatWeek = "weekly" // 每周重复：指定星期几
)

// 员工需求状态
const (
	PrefStatusLocked  = "locked"  // 已锁定：员工确认提交，不可自行修改（需管理员解锁）
	PrefStatusPending = "pending" // 待确认（草稿）
)

// ShiftRule 排班规则配置：按部门一行（各部门独立配置）
type ShiftRule struct {
	ID     uint `json:"id" gorm:"primaryKey"`
	DeptID uint `json:"dept_id" gorm:"uniqueIndex"` // 一个部门一条规则
	// 规则2：连续上限。最高连续休息天数 / 最高连续上班天数
	MaxRestStreak int `json:"max_rest_streak" gorm:"default:3"` // 默认 3
	MaxWorkStreak int `json:"max_work_streak" gorm:"default:6"` // 默认 6
	// 规则3：月度出勤天数。默认 22 天班；0 = 不按此约束（只是参考值）
	MonthWorkDays int `json:"month_work_days" gorm:"default:22"`
	// 规则5：休假前后班次约束
	RequireMorningBeforeRest bool   `json:"require_morning_before_rest" gorm:"default:false"` // 休假前一天必须早班
	RequireEveningAfterRest  bool   `json:"require_evening_after_rest" gorm:"default:false"`  // 休假后第一天必须晚班
	MorningShiftName         string `json:"morning_shift_name" gorm:"size:32"`                // 「早班」的班次名（默认取第一个班次或"早班"）
	EveningShiftName         string `json:"evening_shift_name" gorm:"size:32"`                // 「晚班」的班次名
	// 规则7：每班次最少人数
	MinPerShift int `json:"min_per_shift" gorm:"default:0"` // 0 = 不约束
	// 规则9：跨月衔接。开启后读取【上月末已发布班表】的连续上班天数，
	// 若已达 MaxWorkStreak 上限，则本月月初必须安排休息，不能接着连上。
	//
	// 取值语义：nil = 未显式配置 → 交由代码按「默认开启」处理；
	// true = 开启；false = 关闭。
	//
	// 为什么用 *bool 而不是 bool + gorm:"default:true"：
	//	GORM 创建记录时，对于带 default 标签的字段，若 Go 侧零值(false)
	//	会被【默认值覆盖】——即显式写入 false 也会被改成 true，开关永远关不掉。
	//	改用指针后：nil 走默认开启、显式 false 如实落库、显式 true 落库为 true，
	//	语义清晰且可精确控制。读取端统一用 CarryOverEnabled() 归一化。
	CarryOverPrevMonth *bool `json:"carry_over_prev_month"`
	// 规则3 补充：是否允许超出月度出勤天数（0 不允许 / 1 允许）
	AllowExceedMonthDays bool      `json:"allow_exceed_month_days" gorm:"default:true"`
	UpdatedBy            string    `json:"updated_by" gorm:"size:64"`
	CreatedAt            time.Time `json:"created_at"`
	UpdatedAt            time.Time `json:"updated_at"`
}

// CarryOverEnabled 返回「跨月衔接」开关的最终取值。
//
// 规则9 默认开启（用户诉求：「上个月连续上6天，这个月初就要最少休一天」），
// 因此未显式配置（nil）时视为开启；只有显式写入 false 才关闭。
// 生成器与校验器都必须走本方法，避免各处对 nil 的理解不一致。
func (r ShiftRule) CarryOverEnabled() bool {
	return r.CarryOverPrevMonth == nil || *r.CarryOverPrevMonth
}

// UserShiftPref 员工排班偏好：固定班次 / 不参与倒班
// 对应规则1：可设置固定人员班次，比如 A 固定行政班，不参与倒班
type UserShiftPref struct {
	ID     uint `json:"id" gorm:"primaryKey"`
	UserID uint `json:"user_id" gorm:"uniqueIndex;not null"`
	DeptID uint `json:"dept_id" gorm:"index"`
	// Mode: rotate 参与倒班 / fixed 固定班次
	Mode string `json:"mode" gorm:"size:16;default:rotate"`
	// FixedShift: Mode=fixed 时生效，该员工的固定班次名（如「行政班」）
	FixedShift string `json:"fixed_shift" gorm:"size:32"`
	// FixedWeekDays: 固定班次的生效星期（逗号分隔 1-7，空=每天）；支持"周一至周五行政班"
	FixedWeekDays string    `json:"fixed_week_days" gorm:"size:32"`
	Note          string    `json:"note" gorm:"size:255"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// ShiftRequest 员工休假/上班需求申请。
// 对应规则4：员工可以提需求，确认后锁定不可更改（管理员可解锁）。
// 对应规则4 例：B 员工申请每个周末固定休；C 员工申请本月 25-28 休。
type ShiftRequest struct {
	ID       uint   `json:"id" gorm:"primaryKey"`
	UserID   uint   `json:"user_id" gorm:"index;not null"`
	UserName string `json:"user_name" gorm:"size:64"`
	DeptID   uint   `json:"dept_id" gorm:"index"`
	// Type: rest 休假 / work 指定上班
	Type string `json:"type" gorm:"size:8;default:rest"`
	// Repeat: once 单次（用 StartDate~EndDate）/ weekly 每周固定（用 WeekDays）
	Repeat string `json:"repeat" gorm:"size:8;default:once"`
	// StartDate/EndDate: YYYY-MM-DD，Repeat=once 时生效（同一天时两者相等）
	StartDate string `json:"start_date" gorm:"size:10;index"`
	EndDate   string `json:"end_date" gorm:"size:10"`
	// WeekDays: Repeat=weekly 时生效，逗号分隔 1-7（1=周一…7=周日），如 "6,7" = 每周末
	WeekDays string `json:"week_days" gorm:"size:32"`
	Reason   string `json:"reason" gorm:"size:255"`
	// Status: locked 已锁定不可改 / pending 草稿
	Status string `json:"status" gorm:"size:16;default:locked"`
	// LockedAt: 锁定时间（员工提交或首次被排班引用）
	LockedAt  *time.Time `json:"locked_at"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
}

// SpecialWorkDay 特殊工作日（全员上班日）。
// 对应规则6：可设置某一天全员上班（如店庆、节假日），员工无需求则默认上班。
type SpecialWorkDay struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	Date      string    `json:"date" gorm:"size:10;index;not null"` // YYYY-MM-DD
	DeptID    uint      `json:"dept_id" gorm:"index"`               // 0 = 全部部门
	Name      string    `json:"name" gorm:"size:64"`                // 事由：店庆 / 节假日
	AllStaff  bool      `json:"all_staff" gorm:"default:true"`      // 是否全员上班
	Note      string    `json:"note" gorm:"size:255"`
	CreatedAt time.Time `json:"created_at"`
}

// SpecialRestDay 特殊休息日（全员休息日）。
// 与 SpecialWorkDay（规则6 全员上班日）对称：可设置某一天全员休息（如法定节假日、店休日），
// 员工无特殊上班需求则默认休息；生成器强制休息、校验器对仍排班者报错。
type SpecialRestDay struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	Date      string    `json:"date" gorm:"size:10;index;not null"` // YYYY-MM-DD
	DeptID    uint      `json:"dept_id" gorm:"index"`               // 0 = 全部部门
	Name      string    `json:"name" gorm:"size:64"`                // 事由：国庆 / 元旦
	AllStaff  bool      `json:"all_staff" gorm:"default:true"`      // 是否全员休息
	Note      string    `json:"note" gorm:"size:255"`
	CreatedAt time.Time `json:"created_at"`
}

// Task 任务：每日/每周/每月/临时单次，支持逾期。
// Shift 班次归属：早班/中班/晚班/早晚/全员（谁当班谁负责）
// WeekDays 为「按周执行」：Type=daily 时可勾选星期几触发（1=周一…7=周日，空=每天都执行）
type Task struct {
	ID          uint      `json:"id" gorm:"primaryKey"`
	Title       string    `json:"title" gorm:"size:255;not null"`
	Type        string    `json:"type" gorm:"size:16;not null"`
	Shift       string    `json:"shift" gorm:"size:255;default:all"` // 班次：可多值（逗号分隔，如"早班,中班"）；兼容 早班/中班/晚班/早晚/全员
	Time        string    `json:"time" gorm:"size:8"`                // 每日任务执行时间 HH:MM
	Deadline    string    `json:"deadline" gorm:"size:16"`           // 截止时间 YYYY-MM-DDTHH:MM
	WeekDays    string    `json:"week_days" gorm:"size:32"`          // 按周执行：逗号分隔的星期，如 "1,3,5"（1=周一…7=周日）；空=每天
	Assignee    string    `json:"assignee" gorm:"size:64"`           // 负责人姓名展示（多人用顿号连接；兼容旧数据）
	AssigneeID  uint      `json:"assignee_id"`                       // 负责人用户ID（首个，0=未分配/部门公共；权限判断用）
	Assignees   string    `json:"assignees" gorm:"type:text"`        // 负责人（单人/多人）姓名：JSON 数组 ["甲","乙"]
	AssigneeIDs string    `json:"assignee_ids" gorm:"type:text"`     // 负责人用户ID：JSON 数组 [1,2]
	CompletedBy string    `json:"completed_by" gorm:"size:64"`       // 完成人姓名（谁打的☑️）
	CompletedAt time.Time `json:"completed_at"`                      // 最近一次完成时间
	Status      string    `json:"status" gorm:"size:16;not null;default:todo"`
	// v0.21.16 冻结：暂停该任务的一切提醒与通知（到点推送 / 每日汇总 / 手动推送 / 邮件 / 导航角标）
	Frozen       bool      `json:"frozen" gorm:"default:false;index"`
	FrozenAt     time.Time `json:"frozen_at"`
	FrozenBy     string    `json:"frozen_by" gorm:"size:64"`
	Priority     string    `json:"priority" gorm:"size:16;default:medium"` // high/medium/low
	Note         string    `json:"note" gorm:"type:text"`
	DeptID       uint      `json:"dept_id" gorm:"index"`
	Overdue      bool      `json:"overdue" gorm:"-"`        // 瞬态：是否逾期
	DueToday     bool      `json:"due_today" gorm:"-"`      // 瞬态：今日是否应处理
	DueThisMonth bool      `json:"due_this_month" gorm:"-"` // 瞬态：本月是否应处理
	SoonOverdue  bool      `json:"soon_overdue" gorm:"-"`   // v0.9.2 瞬态：30 分钟内将逾期（橙色提醒）
	Running      bool      `json:"running" gorm:"-"`        // v0.14.0 瞬态：已到点且处于宽限期内，正在执行中（蓝色提醒）
	RunningLeft  int       `json:"running_left" gorm:"-"`   // v0.14.0 瞬态：正在执行时距逾期还剩多少分钟（0 = 无宽限期或未在执行）
	Starting     bool      `json:"starting" gorm:"-"`       // v0.14.1 瞬态：距开始 ≤ 30 分钟但尚未到点（青色「即将开始」提醒）
	StartingIn   int       `json:"starting_in" gorm:"-"`    // v0.14.1 瞬态：距开始还有多少分钟（0 = 已到点或无开始时间）
	// v0.17.0 瞬态：供插件/前端直接展示，避免各端重复解析负责人与班次时间段
	AssigneeNames []string  `json:"assignee_names,omitempty" gorm:"-"` // 负责人姓名数组
	AssigneeText  string    `json:"assignee_text,omitempty" gorm:"-"`  // 「张三（YY001）、李四（YY002）」
	ShiftTime     string    `json:"shift_time,omitempty" gorm:"-"`     // 班次时间段，如 "09:00-17:00"
	CreatedAt     time.Time `json:"created_at"`
}

// Webhook 部门机器人推送地址（AES 加密存储）
// Type: wecom 企业微信 / dingtalk 钉钉 / feishu 飞书；Secret 为对应加签密钥（加密存储）
type Webhook struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	Name      string    `json:"name" gorm:"size:64;not null"`
	Type      string    `json:"type" gorm:"size:16;not null;default:wecom"` // wecom|dingtalk|feishu
	URL       string    `json:"url" gorm:"type:text;not null"`              // 加密后
	Secret    string    `json:"-" gorm:"type:text"`                         // 加密后（加签密钥）
	DeptID    uint      `json:"dept_id" gorm:"index"`
	CreatedAt time.Time `json:"created_at"`
}

// Template 导入模板（任务 / 班表）：超管可修改，管理员可查看下载
type Template struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	Type      string    `json:"type" gorm:"size:16;not null;index"` // task | schedule
	Name      string    `json:"name" gorm:"size:128;not null"`
	Content   string    `json:"content" gorm:"type:text"` // CSV 文本内容
	DeptID    uint      `json:"dept_id" gorm:"index"`
	CreatedBy string    `json:"created_by" gorm:"size:64"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// TaskCompletion 任务完成记录（审计日志：谁在何时完成）
type TaskCompletion struct {
	ID          uint      `json:"id" gorm:"primaryKey"`
	TaskID      uint      `json:"task_id" gorm:"index"`
	TaskTitle   string    `json:"task_title" gorm:"size:255"`
	UserID      uint      `json:"user_id"`
	UserName    string    `json:"user_name" gorm:"size:64"`
	DeptID      uint      `json:"dept_id" gorm:"index"`
	CompletedAt time.Time `json:"completed_at"`
}

// Setting 企业品牌设置（单行）
type Setting struct {
	ID          uint   `json:"-" gorm:"primaryKey"`
	CompanyName string `json:"company_name" gorm:"size:128"`
	Slogan      string `json:"slogan" gorm:"size:255"`
	Version     string `json:"version" gorm:"size:16"`
	Copyright   string `json:"copyright" gorm:"size:255"`
	Logo        string `json:"logo" gorm:"size:128"` // 企业 Logo 文件名，存于数据目录下
	// 邮件通知（SMTP）配置
	SmtpHost     string `json:"smtp_host" gorm:"size:128"`
	SmtpPort     int    `json:"smtp_port"`
	SmtpUser     string `json:"smtp_user" gorm:"size:128"`
	SmtpPass     string `json:"-"`
	SmtpFrom     string `json:"smtp_from" gorm:"size:128"`
	NotifyEmails string `json:"notify_emails" gorm:"type:text"` // 逗号分隔的接收邮箱
	// 审计日志保留天数（0 表示永久保留）
	LogRetentionDays int `json:"log_retention_days" gorm:"default:90"`
	// 系统时区（影响任务逾期/今日判定/到点推送）
	Timezone string `json:"timezone" gorm:"size:64;default:Asia/Shanghai"`
	// 每日任务汇总推送：每天 09:00 自动向所有 Webhook 推送今日任务汇总的开关（默认开）
	DailySummaryEnabled bool `json:"daily_summary_enabled" gorm:"default:true"`
	// 逾期宽限期（分钟）：每日/月度定时任务的「开始时间」+ 宽限后才算逾期；0=到点即逾期（默认 30）
	OverdueGraceMinutes int `json:"overdue_grace_minutes" gorm:"default:30"`
	// 手册已种入知识库的 App 版本（v0.16.0）：等于当前 AppVersion 时不再重复种入，
	// 于是管理员删除该知识条目后不会在同一版本内被自动重建，升级到新版本时才会重新补齐。
	ManualSeededVersion string `json:"manual_seeded_version" gorm:"size:16"`
	// RBAC 权限拦截模式（v0.39.0）：off 不校验且不记录 / log 只记录不拦截（观察期）/ on 正式拦截。
	// 默认 on（正式拦截），超管可在后台显式切到 log/off；环境变量 RBAC_ENFORCE 可临时强制覆盖。
	RbacEnforce string `json:"rbac_enforce" gorm:"size:8;default:'on'"`
	// RbacOnMigrated 标记历史默认 log 到 on 的一次性升级是否已执行（防止每次重启覆盖超管手动切回的 log）。
	RbacOnMigrated bool `json:"-" gorm:"default:false"`
}

// Log 系统操作日志
type Log struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	Action    string    `json:"action" gorm:"size:255"`
	UserID    uint      `json:"user_id"`
	UserName  string    `json:"user_name" gorm:"size:64"`
	IP        string    `json:"ip" gorm:"size:64"`     // 操作来源 IP（全部操作留痕）
	UA        string    `json:"ua" gorm:"size:255"`    // 操作来源 User-Agent
	Client    string    `json:"client" gorm:"size:16"` // 操作来源: web/pwa/extension（v0.0.6）
	CreatedAt time.Time `json:"created_at"`
}

// SystemLog 系统运行日志：记录服务端运行期事件，重点用于「系统崩溃/异常」排查。
// 与 Log（用户操作审计）不同，这里记录的是程序自身的信息/告警/错误/堆栈。
type SystemLog struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	Level     string    `json:"level" gorm:"size:16;index"`  // INFO / WARN / ERROR / FATAL
	Source    string    `json:"source" gorm:"size:32;index"` // server / scheduler / handler / backup / import ...
	Message   string    `json:"message" gorm:"size:512"`
	Detail    string    `json:"detail" gorm:"type:text"` // 堆栈 / 原始错误
	CreatedAt time.Time `json:"created_at"`
}

// NotifAttachment 通知附件（广播通知可携带，永久保存）
type NotifAttachment struct {
	FileName   string `json:"file_name"`
	StoredName string `json:"stored_name"` // 不可猜测的文件名，下载端点据此定位
	Mime       string `json:"mime"`
	Size       int64  `json:"size"`
}

// Notification 站内通知：管理员修改与用户相关信息时推送给当事人
type Notification struct {
	ID          uint       `json:"id" gorm:"primaryKey"`
	UserID      uint       `json:"user_id" gorm:"index"`              // 接收人
	Kind        string     `json:"kind" gorm:"size:16"`               // schedule / user / password / broadcast
	Title       string     `json:"title" gorm:"size:128"`             // 短标题
	Content     string     `json:"content" gorm:"size:512"`           // 详情：谁、何时、改了啥
	Link        string     `json:"link" gorm:"size:512"`              // 附带的超链接（广播/定向发送可选）
	Attachments string     `json:"attachments" gorm:"type:text"`      // JSON 数组：[]NotifAttachment（广播附件）
	ActorID     uint       `json:"actor_id"`                          // 操作人
	ActorName   string     `json:"actor_name" gorm:"size:64"`         // 操作人姓名
	BroadcastID string     `json:"broadcast_id" gorm:"size:32;index"` // 同一次广播聚合键；空=非广播通知
	RequireAck  bool       `json:"require_ack" gorm:"default:false"`  // 广播要求接收人「确认收到」
	Ack         bool       `json:"ack" gorm:"default:false"`          // 接收人是否已确认收到
	AckedAt     *time.Time `json:"acked_at"`                          // 确认时间
	Read        bool       `json:"read" gorm:"default:false"`         // 是否已读
	CreatedAt   time.Time  `json:"created_at"`
}

// Claims JWT 载荷
type Claims struct {
	jwt.RegisteredClaims
	UserID   uint       `json:"uid"`
	Username string     `json:"username"`
	Role     Role       `json:"role"`
	DeptID   uint       `json:"dept_id"`
	Version  uint       `json:"ver"`    // 令牌版本，需与 user.token_version 一致
	Client   ClientType `json:"client"` // 客户端类型：web/pwa/extension
}

// ============ 工作台：知识库 / 工作日志 / 交接接力 ============

// WorkspaceScope 可见范围
type WorkspaceScope string

const (
	ScopePrivate    WorkspaceScope = "private"    // 仅创建者本人可见
	ScopeDepartment WorkspaceScope = "department" // 同部门用户共享可见
	ScopePublic     WorkspaceScope = "public"     // 全公司可见（仅超级管理员可设置，v0.16.0）
)

// WorkItem 工作台通用条目（知识库 / 工作日志 / 交接单共用基础字段）
// 三种类型在各自专属表中（见下），此处仅做通用状态约定。
const (
	WorkTypeKnowledge = "knowledge" // 迷你知识库
	WorkTypeLog       = "log"       // 工作日志
	WorkTypeHandover  = "handover"  // 交接接力
)

// HandoverStatus 交接单状态
const (
	HandoverPending    = "pending"     // 已发出，等待接收人处理
	HandoverInProgress = "in_progress" // 接收人已接手处理中
	HandoverDone       = "done"        // 已完成
	HandoverReturned   = "returned"    // v0.16.0：接收人退回（附原因），由发送人重新指派或撤单
)

// HandoverPriority 交接优先级（v0.16.0）
const (
	HandoverNormal = "normal" // 普通
	HandoverUrgent = "urgent" // 紧急
)

// KnowledgeEntry 迷你知识库条目：方法/流程/制度等长期内容
type KnowledgeEntry struct {
	ID       uint   `json:"id" gorm:"primaryKey"`
	Title    string `json:"title" gorm:"size:255;not null"`
	Category string `json:"category" gorm:"size:64"`  // 分类标签（可自由填）
	Content  string `json:"content" gorm:"type:text"` // 正文（doc=HTML；mind/flow=图形库 JSON）
	// —— 内容类型（v0.30.0）——
	// doc  = 富文本文档（默认，历史数据自动落此值）
	// mind = 思维导图（Content 存 mind-elixir 的 MindElixirData JSON）
	// flow = 流程图（Content 存 LogicFlow 的 GraphData JSON）
	// ⚠️ 图形条目的 Content 不是 HTML：检索/变更记录/导出/预览一律按「大纲纯文本」处理，
	//    统一入口见 knowledge_diagram.go 的 knowledgePlainText()。
	Kind      string         `json:"kind" gorm:"size:16;default:doc"`
	Scope     WorkspaceScope `json:"scope" gorm:"size:16;default:department"`
	OwnerID   uint           `json:"owner_id" gorm:"index"`     // 创建者
	OwnerName string         `json:"owner_name" gorm:"size:64"` // 创建者姓名（展示用）
	DeptID    uint           `json:"dept_id" gorm:"index"`      // 所属部门（隔离范围）
	// —— 知识库升级字段（v0.15.0，全部可空/有默认，向后兼容） ——
	Tags      string `json:"tags" gorm:"type:text"`                   // 多维标签：JSON 数组字符串，如 ["SOP","排班"]
	ParentID  uint   `json:"parent_id" gorm:"index;default:0"`        // 目录树父节点，0=根
	Status    string `json:"status" gorm:"size:16;default:published"` // draft / published
	Pinned    int    `json:"pinned" gorm:"default:0"`                 // 置顶（1=置顶）
	Starred   int    `json:"starred" gorm:"default:0"`                // 收藏（1=已收藏）
	ViewCount int    `json:"view_count" gorm:"default:0"`             // 阅读量
	Summary   string `json:"summary" gorm:"type:text"`                // AI 摘要（可选，P3 预留）
	// SeedKey 系统自动种入标记（如 "manual"）；空 = 用户自行创建。
	// 用显式、持久且客户端不可注入的标记来识别自动种入条目，
	// 避免按 title/category/owner 等可变属性推断带来的误删（误判为用户条目）与漏删（漏判为孤儿）。
	SeedKey string `json:"seed_key,omitempty" gorm:"index"`
	// —— 协作者（v0.27.0）：额外获得本条目「可见 + 编辑」权的人员 ——
	// EditorIDs / EditorNames 存 JSON 数组字符串（如 [3,7] / ["张三","李四"]），与 WorkHandover.AssigneeIDs 同风格；
	// EditorIDList 是查询时回填的瞬态字段（gorm:"-"），前端据此直接判断编辑权，无需自行解析 JSON。
	EditorIDs    string         `json:"editor_ids" gorm:"type:text"`
	EditorNames  string         `json:"editor_names" gorm:"type:text"`
	EditorIDList []uint         `json:"editor_id_list" gorm:"-"`
	DeletedAt    gorm.DeletedAt `json:"-" gorm:"index"` // 软删除（回收站）
	UpdatedAt    time.Time      `json:"updated_at"`
	CreatedAt    time.Time      `json:"created_at"`
}

// KnowledgeDraft 知识库编辑草稿（v0.31.0）：自动保存的工作缓存，与已发布条目完全分离。
//
// 设计目标：用户在编辑器里写一半时崩溃 / 误关网页 / 清了浏览器缓存，下次打开能找回。
// 双写策略：
//   - 本地草稿：浏览器 IndexedDB，按 entry_id（已有条目）或 client_draft_id（新建条目，
//     由前端生成的稳定会话键）保存，崩溃秒恢复、零后端依赖。
//   - 服务端草稿：本表，按 (user_id, entry_id|client_draft_id) 唯一，跨设备 / 清缓存也不丢。
//
// 与 KnowledgeEntry.Status(draft|published) 的区别：后者是条目自身的「显式存为草稿」生命周期，
// 本表是「编辑过程中自动暂存的内容缓存」，saveK 成功后即删除，不进入列表 / 检索 / 导出。
//
// 权限：草稿归属当前用户（user_id 隔离）；已有条目的草稿还要求对该条目可编辑（kCanEdit），
// 读者不能往别人的条目塞草稿。新建条目的草稿只需登录即可（client_draft_id 自生成）。
type KnowledgeDraft struct {
	ID            uint      `json:"id" gorm:"primaryKey"`
	UserID        uint      `json:"user_id" gorm:"index"`                 // 草稿归属人（隔离）
	EntryID       uint      `json:"entry_id" gorm:"index;default:0"`      // 0 = 尚未创建条目（用 client_draft_id 定位）
	ClientDraftID string    `json:"client_draft_id" gorm:"size:64;index"` // 新建条目的客户端稳定键
	Kind          string    `json:"kind" gorm:"size:16;default:doc"`      // doc | mind | flow
	Content       string    `json:"content" gorm:"type:text"`             // doc=HTML；mind/flow=绘图库 JSON
	Title         string    `json:"title" gorm:"size:255"`
	Category      string    `json:"category" gorm:"size:64"`
	Scope         string    `json:"scope" gorm:"size:16"`
	Tags          string    `json:"tags" gorm:"type:text"`       // JSON 数组字符串，如 ["SOP"]
	ParentID      uint      `json:"parent_id" gorm:"default:0"`  // 目录树父节点
	Status        string    `json:"status" gorm:"size:16"`       // 暂存的条目状态（draft|published）
	EditorIDs     string    `json:"editor_ids" gorm:"type:text"` // JSON 数组字符串
	SavedAt       time.Time `json:"saved_at"`                    // 最近一次自动保存时间（恢复时取最新）
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// KnowledgeAttachment 知识条目附件：文件存服务器磁盘（与数据库同盘目录），仅存元数据
type KnowledgeAttachment struct {
	ID         uint      `json:"id" gorm:"primaryKey"`
	EntryID    uint      `json:"entry_id" gorm:"index;not null"` // 所属知识条目
	FileName   string    `json:"file_name" gorm:"size:255"`      // 原始文件名（下载展示用）
	StoredName string    `json:"stored_name" gorm:"size:128"`    // 磁盘存储文件名（唯一）
	Mime       string    `json:"mime" gorm:"size:64"`            // Content-Type
	Size       int64     `json:"size"`                           // 字节
	OwnerID    uint      `json:"owner_id" gorm:"index"`          // 上传者
	OwnerName  string    `json:"owner_name" gorm:"size:64"`
	CreatedAt  time.Time `json:"created_at"`
}

// KnowledgeTempAttachment 知识附件「中转缓存」：条目尚未保存（新建）时，
// 富文本粘贴/选择的图片与文件先落到此表与临时目录；待用户确认「保存」新建条目时，
// 由 CreateKnowledge/UpdateKnowledge 把它们「转正」为正式 KnowledgeAttachment。
// 这样新建条目也能在保存前就粘贴/上传图片，且误关页面不会留孤儿（由懒清理回收）。
type KnowledgeTempAttachment struct {
	ID         uint      `json:"id" gorm:"primaryKey"`
	FileName   string    `json:"file_name" gorm:"size:255"`
	StoredName string    `json:"stored_name" gorm:"size:128"`
	Mime       string    `json:"mime" gorm:"size:64"`
	Size       int64     `json:"size"`
	OwnerID    uint      `json:"owner_id" gorm:"index"`
	OwnerName  string    `json:"owner_name" gorm:"size:64"`
	CreatedAt  time.Time `json:"created_at"`
}

// KnowledgeChangeLog 知识条目变更/协作日志：完整记录操作人、操作时间、修改前后内容（审计追溯）
type KnowledgeChangeLog struct {
	ID           uint      `json:"id" gorm:"primaryKey"`
	EntryID      uint      `json:"entry_id" gorm:"index;not null"` // 所属知识条目
	Action       string    `json:"action" gorm:"size:24"`          // create / update / delete / attachment_upload / attachment_delete
	OperatorID   uint      `json:"operator_id" gorm:"index"`       // 操作人
	OperatorName string    `json:"operator_name" gorm:"size:64"`
	DeptID       uint      `json:"dept_id" gorm:"index"`    // 操作人所属部门
	Detail       string    `json:"detail" gorm:"type:text"` // 变更说明：修改了哪些字段、修改前/修改后内容
	CreatedAt    time.Time `json:"created_at"`
}

// KnowledgeComment 知识条目协作评论（支持 @成员触发通知、楼中楼回复）
type KnowledgeComment struct {
	ID        uint           `json:"id" gorm:"primaryKey"`
	EntryID   uint           `json:"entry_id" gorm:"index;not null"` // 所属知识条目
	ParentID  uint           `json:"parent_id" gorm:"default:0"`     // 0=顶层评论；非0=对某条评论的回复
	UserID    uint           `json:"user_id" gorm:"index"`           // 评论人
	UserName  string         `json:"user_name" gorm:"size:64"`
	Content   string         `json:"content" gorm:"type:text"` // 评论内容（纯文本，@成员以 @姓名 形式）
	DeletedAt gorm.DeletedAt `json:"-" gorm:"index"`
	CreatedAt time.Time      `json:"created_at"`
}

// KnowledgeVersion 知识条目版本快照（每次保存存一份，可回滚）
type KnowledgeVersion struct {
	ID           uint      `json:"id" gorm:"primaryKey"`
	EntryID      uint      `json:"entry_id" gorm:"index;not null"`
	Version      int       `json:"version"` // 快照序号，从 1 递增
	Title        string    `json:"title" gorm:"size:255"`
	Content      string    `json:"content" gorm:"type:text"`
	Tags         string    `json:"tags" gorm:"type:text"`
	Category     string    `json:"category" gorm:"size:64"`
	OperatorID   uint      `json:"operator_id"`
	OperatorName string    `json:"operator_name" gorm:"size:64"`
	CreatedAt    time.Time `json:"created_at"`
}

// KnowledgeTemplate 知识模板：预置 SOP/排班规则/交接模板 + 用户自建
type KnowledgeTemplate struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	Title     string    `json:"title" gorm:"size:255;not null"`
	Category  string    `json:"category" gorm:"size:64"`  // 模板归类（如：SOP/排班/交接）
	Content   string    `json:"content" gorm:"type:text"` // 模板正文（HTML）
	Tags      string    `json:"tags" gorm:"type:text"`    // 应用模板时默认带上的标签
	Builtin   int       `json:"builtin" gorm:"default:0"` // 1=系统预置（不可删）
	OwnerID   uint      `json:"owner_id" gorm:"index"`    // 自建模板的创建者
	OwnerName string    `json:"owner_name" gorm:"size:64"`
	CreatedAt time.Time `json:"created_at"`
}

// KnowledgeLink 知识条目间引用关系（双向链接）：source 在正文以 [[target 标题]] 引用 target
type KnowledgeLink struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	SourceID  uint      `json:"source_id" gorm:"index;not null"`
	TargetID  uint      `json:"target_id" gorm:"index;not null"`
	CreatedAt time.Time `json:"created_at"`
}

// WorkLog 工作日志：某日记录当天做了什么 / 还没做完的（一天可多篇）
type WorkLog struct {
	ID        uint           `json:"id" gorm:"primaryKey"`
	LogDate   string         `json:"log_date" gorm:"size:10;index"` // YYYY-MM-DD
	Title     string         `json:"title" gorm:"size:255"`         // 本篇主题（如"早班开档""活动跟进"）
	Done      string         `json:"done" gorm:"type:text"`         // 今天做了什么
	Pending   string         `json:"pending" gorm:"type:text"`      // 还没做完的 / 待办遗留
	Scope     WorkspaceScope `json:"scope" gorm:"size:16;default:private"`
	OwnerID   uint           `json:"owner_id" gorm:"index"`
	OwnerName string         `json:"owner_name" gorm:"size:64"`
	DeptID    uint           `json:"dept_id" gorm:"index"`
	UpdatedAt time.Time      `json:"updated_at"`
	CreatedAt time.Time      `json:"created_at"`
	// v0.16.0 补齐：编辑留痕。日志是可追溯记录，"被谁在什么时候改过"是必要信息。
	EditCount      int    `json:"edit_count" gorm:"default:0"`     // 被编辑次数（>0 时前端显示「已编辑」）
	LastEditorName string `json:"last_editor_name" gorm:"size:64"` // 最后一次编辑人
	// 瞬态字段（不入库，查询时回填）
	AttachCount   int `json:"attach_count" gorm:"-"`
	HandoverCount int `json:"handover_count" gorm:"-"` // 由本篇日志转出的交接单数量（>0 时前端显示「已转交接」）
}

// WorkHandover 交接接力：把"做到哪 + 还没做完"转给接收人继续
// 支持多人接收：AssigneeIDs 存全部接收人 ID（JSON 数组），AssigneeID 保留为第一个接收人（兼容旧数据/旧版接口）
type WorkHandover struct {
	ID            uint           `json:"id" gorm:"primaryKey"`
	Title         string         `json:"title" gorm:"size:255;not null"`
	FromProgress  string         `json:"from_progress" gorm:"type:text"` // 当前进展（已完成 / 进行到哪）
	Todo          string         `json:"todo" gorm:"type:text"`          // 需要接收人继续做的事
	Scope         WorkspaceScope `json:"scope" gorm:"size:16;default:department"`
	SenderID      uint           `json:"sender_id" gorm:"index"` // 发出人
	SenderName    string         `json:"sender_name" gorm:"size:64"`
	AssigneeID    uint           `json:"assignee_id" gorm:"index"`        // 主接收人（第一个，兼容）
	AssigneeName  string         `json:"assignee_name" gorm:"size:64"`    // 主接收人姓名
	AssigneeIDs   string         `json:"assignee_ids" gorm:"type:text"`   // 全部接收人 ID（JSON 数组）
	AssigneeNames string         `json:"assignee_names" gorm:"type:text"` // 全部接收人姓名（JSON 数组，给前端直接展示）
	DeptID        uint           `json:"dept_id" gorm:"index"`            // 发出人所属部门
	Status        string         `json:"status" gorm:"size:16;default:pending"`
	Note          string         `json:"note" gorm:"type:text"` // 接收人完成时的备注（最新一条，历史见 WorkHandoverEvent）
	CompletedAt   *time.Time     `json:"completed_at"`
	CreatedAt     time.Time      `json:"created_at"`
	// ===== v0.16.0 补齐：优先级 / 截止 / 接手与退回 / 催办 =====
	Priority       string     `json:"priority" gorm:"size:8;default:normal"` // normal 普通 / urgent 紧急
	DueAt          *time.Time `json:"due_at"`                                // 期望完成时间（逾期判定基准）
	AcceptedAt     *time.Time `json:"accepted_at"`                           // 首次被接手时间
	AcceptedBy     uint       `json:"accepted_by"`                           // 首次接手人 ID
	AcceptedByName string     `json:"accepted_by_name" gorm:"size:64"`       // 首次接手人姓名
	ReturnReason   string     `json:"return_reason" gorm:"type:text"`        // 退回原因（status=returned 时）
	UrgeCount      int        `json:"urge_count" gorm:"default:0"`           // 被催办次数
	LastUrgeAt     *time.Time `json:"last_urge_at"`                          // 最近一次催办时间
	// v0.16.0：来源日志（由某篇工作日志的"还没做完的"一键转出时记录，便于双向追溯）
	SourceLogID uint `json:"source_log_id" gorm:"index;default:0"`
	// 瞬态字段（不入库，查询时回填）
	AttachCount int  `json:"attach_count" gorm:"-"`
	EventCount  int  `json:"event_count" gorm:"-"`
	Overdue     bool `json:"overdue" gorm:"-"` // 未完成且已过 DueAt
}

// WorkHandoverEvent 交接处理时间线（v0.16.0 新增）。
// 修复的缺口：此前只有覆盖式的 Note 单字段，无法回答"这件事经过谁的手、什么时候接手、
// 为什么被退回"。每次状态流转都追加一条事件，形成不可篡改的处理轨迹。
type WorkHandoverEvent struct {
	ID         uint      `json:"id" gorm:"primaryKey"`
	HandoverID uint      `json:"handover_id" gorm:"index;not null"` // 所属交接单
	Action     string    `json:"action" gorm:"size:24"`             // create/accept/note/done/return/reopen/urge
	ActorID    uint      `json:"actor_id" gorm:"index"`             // 操作人
	ActorName  string    `json:"actor_name" gorm:"size:64"`
	Note       string    `json:"note" gorm:"type:text"` // 本次说明（进度备注 / 完成说明 / 退回原因）
	CreatedAt  time.Time `json:"created_at"`
}

// WSFileAttachment 工作台通用附件（工作日志 / 交接接力共用，以 Module 区分归属，v0.16.0 新增）。
// 知识库另有独立的 KnowledgeAttachment，此处刻意不复用，避免改动既有表结构影响存量数据。
type WSFileAttachment struct {
	ID         uint      `json:"id" gorm:"primaryKey"`
	Module     string    `json:"module" gorm:"size:16;index;not null"` // log / handover
	RefID      uint      `json:"ref_id" gorm:"index;not null"`         // 所属日志 / 交接 ID
	FileName   string    `json:"file_name" gorm:"size:255"`            // 原始文件名（展示与下载用）
	StoredName string    `json:"stored_name" gorm:"size:128"`          // 磁盘存储名（含纳秒串，同时作为下载 key，杜绝枚举）
	Mime       string    `json:"mime" gorm:"size:64"`
	Size       int64     `json:"size"`
	OwnerID    uint      `json:"owner_id" gorm:"index"`
	OwnerName  string    `json:"owner_name" gorm:"size:64"`
	CreatedAt  time.Time `json:"created_at"`
}

// ============ 通知增强：定时广播 / 浏览器推送（v0.13.0） ============

// ScheduledBroadcast 定时广播：到点自动向目标部门发送站内广播（可单次/每日/按周）。
// Repeat: once 单次（发送后停用） / daily 每天 / weekly 按周（WeekDays 逗号分隔 1-7）
type ScheduledBroadcast struct {
	ID          uint      `json:"id" gorm:"primaryKey"`
	Title       string    `json:"title" gorm:"size:128;not null"`
	Content     string    `json:"content" gorm:"size:512;not null"`
	Link        string    `json:"link" gorm:"size:512"`
	RequireAck  bool      `json:"require_ack" gorm:"default:false"`
	AllDepts    bool      `json:"all_depts" gorm:"default:false"`    // 全部部门
	DeptIDs     string    `json:"dept_ids" gorm:"type:text"`         // JSON []uint：目标部门（顶层/用户所选，发送时含子孙）
	Repeat      string    `json:"repeat" gorm:"size:8;default:once"` // once|daily|weekly
	WeekDays    string    `json:"week_days" gorm:"size:32"`          // weekly：逗号分隔 1-7（1=周一…7=周日）
	SendAt      time.Time `json:"send_at"`                           // 下次触发时间（发送成功后按 repeat 前移到下一次）
	CreatorID   uint      `json:"creator_id"`
	CreatorName string    `json:"creator_name" gorm:"size:64"`
	Active      bool      `json:"active" gorm:"default:true"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PushSubscription 浏览器 Web Push 订阅（每个用户可多设备）
type PushSubscription struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	UserID    uint      `json:"user_id" gorm:"index;not null"`
	Endpoint  string    `json:"endpoint" gorm:"type:text;not null"`
	P256dh    string    `json:"p256dh" gorm:"type:text;not null"`
	Auth      string    `json:"auth" gorm:"type:text;not null"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// ============ 排班版本（v0.19.3 草稿 → v0.37.0 升级为版本管理）============
//
// 场景：排班生成后往往还要人工微调，没定稿前不该直接覆盖正式班表。
// v0.19.3：暂存多个版本 → 选定后再推送到正式班表。
// v0.37.0：升级为「版本管理」——改动后自动留档（同窗口内的连续改动合并），
// 版本可改名/备注/互相差异对比，并支持「只补差异」回滚到某个旧版本。
type ShiftPlanDraft struct {
	ID        uint      `json:"id" gorm:"primaryKey"`
	DeptID    uint      `json:"dept_id" gorm:"index;not null"`
	Year      int       `json:"year" gorm:"not null"`
	Month     int       `json:"month" gorm:"not null"`
	Name      string    `json:"name" gorm:"size:64;not null"`      // 版本名，如「方案A」「初稿」
	Note      string    `json:"note" gorm:"size:512"`              // 备注
	Content   string    `json:"content" gorm:"type:text;not null"` // JSON：{ "2026-09-01": {"张三":"早班", ...}, ... }
	Stats     string    `json:"stats" gorm:"type:text"`            // JSON：违规数等信息快照
	Applied   bool      `json:"applied" gorm:"default:false"`      // 是否已推送到正式班表（= 当前生效版本）
	CreatorID uint      `json:"creator_id"`
	Creator   string    `json:"creator" gorm:"size:64"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	// ---- v0.37.0 版本管理 ----
	// 来源：generate=生成班表 / adjust=手动微调 / manual=手动存版
	//      / apply=发布前存档 / rollback=回滚产生的版本
	Source string `json:"source" gorm:"size:24"`
	// 是否系统自动留档。自动版可被「同部门+同月+同人+5 分钟内」的后续改动合并覆盖，
	// 且每部门每月仅保留最近 maxAutoVersions 条；手动版永不自动清理。
	Auto bool `json:"auto" gorm:"column:is_auto;default:false"`
	// 同部门同月的版本序号（从 1 递增），界面上显示为 v1 / v2 …，便于口头指代
	Rev int `json:"rev" gorm:"default:0"`
}
