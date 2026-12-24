package db

import (
	"testing"

	"shiftworkbench/internal/models"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMigrateRbacEnforceToOnOnce(t *testing.T) {
	d, err := gorm.Open(sqlite.Open("file:rbac_mig_once_test?mode=memory&cache=shared"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.AutoMigrate(&models.Setting{}); err != nil {
		t.Fatal(err)
	}
	// 模拟历史默认 log 的库
	if err := d.Exec("INSERT INTO settings (id, company_name, rbac_enforce, rbac_on_migrated) VALUES (1, 'test', 'log', 0)").Error; err != nil {
		t.Fatal(err)
	}
	migrateRbacEnforceToOn(d)
	var st models.Setting
	if err := d.First(&st, 1).Error; err != nil {
		t.Fatal(err)
	}
	if st.RbacEnforce != "on" || !st.RbacOnMigrated {
		t.Fatalf("expected migrated to on, got %s migrated=%v", st.RbacEnforce, st.RbacOnMigrated)
	}

	// 模拟超管之后手动切回 log，再次执行迁移（如重启）不能覆盖
	d.Model(&models.Setting{}).Where("id = 1").Update("rbac_enforce", "log")
	migrateRbacEnforceToOn(d)
	d.First(&st, 1)
	if st.RbacEnforce != "log" {
		t.Fatalf("admin manual log choice overwritten: %s", st.RbacEnforce)
	}
}
