package mailer

import (
	"context"
	"testing"
	"time"

	"github.com/fengmuxi/frp-panel/defs"
	"github.com/fengmuxi/frp-panel/models"
	"github.com/fengmuxi/frp-panel/services/app"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"gorm.io/gorm"
)

// resetNodeOfflineState 每个用例前清空全局状态，避免用例间串扰。
func resetNodeOfflineState(t *testing.T) {
	t.Helper()
	nodeOfflineMu.Lock()
	nodeOfflineStates = map[string]*nodeOfflineState{}
	nodeRecoveryPending = map[string]bool{}
	nodeOnlineMu.Lock()
	nodeOnlineLastSeen = map[string]time.Time{}
	nodeOnlineMu.Unlock()
	nodeOfflineMu.Unlock()
	t.Cleanup(func() {
		nodeOfflineMu.Lock()
		nodeOfflineStates = map[string]*nodeOfflineState{}
		nodeRecoveryPending = map[string]bool{}
		nodeOfflineMu.Unlock()
		nodeOnlineMu.Lock()
		nodeOnlineLastSeen = map[string]time.Time{}
		nodeOnlineMu.Unlock()
	})
}

func TestNodeRecoveryPendingLifecycle(t *testing.T) {
	resetNodeOfflineState(t)
	const cliType, id = defs.CliTypeServer, "srv-pending-1"

	assert.False(t, consumeNodeRecovery(cliType, id), "未确认过掉线时不应补发上线通知")

	confirmNodeOffline(cliType, id)
	assert.True(t, consumeNodeRecovery(cliType, id), "确认掉线后应补发上线通知")
	assert.False(t, consumeNodeRecovery(cliType, id), "同一轮掉线只能消费一次，避免重复提醒")
}

func TestRecoveryPendingSurvivesStateReset(t *testing.T) {
	resetNodeOfflineState(t)
	const cliType, id = defs.CliTypeClient, "cli-race-1"

	markNodeOffline(cliType, id, time.Now())
	confirmNodeOffline(cliType, id)
	// 模拟周期对账/重连先清掉防抖状态：锁存器必须独立存活，否则上线通知漏发
	clearNodeOfflineState(cliType, id)
	assert.True(t, consumeNodeRecovery(cliType, id), "清防抖状态不应擦掉待恢复锁存器")
}

func TestRecoveryPendingIsolatedByNode(t *testing.T) {
	resetNodeOfflineState(t)
	confirmNodeOffline(defs.CliTypeServer, "srv-1")

	assert.True(t, consumeNodeRecovery(defs.CliTypeServer, "srv-1"))
	assert.False(t, consumeNodeRecovery(defs.CliTypeClient, "srv-1"), "服务端与客户端同 ID 也应隔离")
	assert.False(t, consumeNodeRecovery(defs.CliTypeServer, "srv-2"), "不同节点之间应隔离")
}

// reconcileNodeOnce 在掉线提醒关闭时，仍应确认掉线（供上线提醒使用），但不发邮件。
func TestReconcileConfirmsOfflineWhenNotifyDisabled(t *testing.T) {
	resetNodeOfflineState(t)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(
		&models.Server{},
		&models.UserNotifySettings{},
		&models.SMTPSettings{},
		&models.ResourceNotifyPrefs{},
	))

	appInstance := app.NewApp()
	dbm := models.NewDBManager(defs.DBTypeSQLite3)
	dbm.SetDB(defs.DBTypeSQLite3, defs.DBRoleDefault, db)
	appInstance.SetDBManager(dbm)
	ctx := app.NewContext(context.Background(), appInstance)

	const serverID = "srv-no-offline-mail"
	assert.NoError(t, db.Create(&models.Server{ServerEntity: &models.ServerEntity{
		ServerID:      serverID,
		TenantID:      1,
		UserID:        7,
		ConnectSecret: "secret",
	}}).Error)
	// 只开上线提醒：掉线开关全关
	assert.NoError(t, db.Create(&models.UserNotifySettings{
		UserID:             7,
		EnableServerOffline: false,
		EnableServerOnline:  true,
	}).Error)

	since := time.Now().Add(-2 * time.Hour)
	markNodeOffline(defs.CliTypeServer, serverID, since)
	sent := reconcileNodeOnce(ctx, &models.SMTPSettings{Host: "smtp.test"}, defs.CliTypeServer, serverID, false, time.Now())

	assert.False(t, sent, "掉线提醒关闭时不应发掉线邮件")
	assert.True(t, consumeNodeRecovery(defs.CliTypeServer, serverID),
		"熬过防抖窗口即确认掉线，与掉线邮件开关无关")
}

// 未熬过防抖窗口的闪断不应确认，重连后不发上线提醒。
func TestReconcileDoesNotConfirmBeforeDelay(t *testing.T) {
	resetNodeOfflineState(t)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(
		&models.Server{},
		&models.UserNotifySettings{},
		&models.SMTPSettings{},
		&models.ResourceNotifyPrefs{},
	))

	appInstance := app.NewApp()
	dbm := models.NewDBManager(defs.DBTypeSQLite3)
	dbm.SetDB(defs.DBTypeSQLite3, defs.DBRoleDefault, db)
	appInstance.SetDBManager(dbm)
	ctx := app.NewContext(context.Background(), appInstance)

	const serverID = "srv-flap"
	assert.NoError(t, db.Create(&models.Server{ServerEntity: &models.ServerEntity{
		ServerID:      serverID,
		TenantID:      1,
		UserID:        7,
		ConnectSecret: "secret",
	}}).Error)
	assert.NoError(t, db.Create(&models.UserNotifySettings{
		UserID:              7,
		EnableServerOffline: true,
		OfflineDelayServer:  3600, // 1 小时防抖，模拟短时间闪断
	}).Error)

	markNodeOffline(defs.CliTypeServer, serverID, time.Now().Add(-5*time.Second))
	sent := reconcileNodeOnce(ctx, &models.SMTPSettings{Host: "smtp.test"}, defs.CliTypeServer, serverID, false, time.Now())

	assert.False(t, sent, "未熬过防抖窗口不应发掉线邮件")
	assert.False(t, consumeNodeRecovery(defs.CliTypeServer, serverID), "闪断不应确认为真掉线")
}
