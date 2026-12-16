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
	nodeOfflineMu.Unlock()
	t.Cleanup(func() {
		nodeOfflineMu.Lock()
		nodeOfflineStates = map[string]*nodeOfflineState{}
		nodeRecoveryPending = map[string]bool{}
		nodeOfflineMu.Unlock()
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

	markNodeOffline(cliType, id, time.Now(), time.Now().Add(-time.Minute), true)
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
	markNodeOffline(defs.CliTypeServer, serverID, since, time.Time{}, false)
	sent := reconcileNodeOnce(ctx, &models.SMTPSettings{Host: "smtp.test"}, defs.CliTypeServer, serverID, time.Time{}, false, time.Now())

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

	markNodeOffline(defs.CliTypeServer, serverID, time.Now().Add(-5*time.Second), time.Time{}, false)
	sent := reconcileNodeOnce(ctx, &models.SMTPSettings{Host: "smtp.test"}, defs.CliTypeServer, serverID, time.Time{}, false, time.Now())

	assert.False(t, sent, "未熬过防抖窗口不应发掉线邮件")
	assert.False(t, consumeNodeRecovery(defs.CliTypeServer, serverID), "闪断不应确认为真掉线")
}

// 并发的断连确认与周期对账，同一轮掉线只能有一个拿到发送资格。
// 这正是"频繁掉线邮件"的根源：旧的 check-then-set 分两把锁，并发时多个都能读到 false。
func TestTryMarkOfflineNotifiedIsAtomic(t *testing.T) {
	resetNodeOfflineState(t)
	const cliType, id = defs.CliTypeClient, "cli-atomic"
	markNodeOffline(cliType, id, time.Now(), time.Now().Add(-time.Minute), true)

	const goroutines = 50
	start := make(chan struct{})
	results := make(chan bool, goroutines)
	for i := 0; i < goroutines; i++ {
		go func() {
			<-start
			results <- tryMarkNodeOfflineNotified(cliType, id)
		}()
	}
	close(start)
	winners := 0
	for i := 0; i < goroutines; i++ {
		if <-results {
			winners++
		}
	}
	assert.Equal(t, 1, winners, "同一轮掉线只允许一个调用方发送，避免并发刷屏")
}

// 已通知过的节点不再获得发送资格（对账与断连确认共享同一去重状态）
func TestTryMarkOfflineNotifiedOnce(t *testing.T) {
	resetNodeOfflineState(t)
	const cliType, id = defs.CliTypeServer, "srv-once"
	markNodeOffline(cliType, id, time.Now(), time.Now().Add(-time.Minute), true)

	assert.True(t, tryMarkNodeOfflineNotified(cliType, id))
	assert.False(t, tryMarkNodeOfflineNotified(cliType, id), "第二轮 check-set 必须被拒绝")
}

// 对账判据：连接时间晚于离线起点 → 判定真重连、清状态，不判掉线。
// 连接时间早于起点（旧连接残留）→ 仍按掉线处理。
func TestReconcileConnectTimeSemantics(t *testing.T) {
	resetNodeOfflineState(t)

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(
		&models.Server{}, &models.UserNotifySettings{},
		&models.SMTPSettings{}, &models.ResourceNotifyPrefs{},
		&models.User{},
	))
	assert.NoError(t, db.Create(&models.User{UserEntity: &models.UserEntity{
		UserID: 7, UserName: "tester", Email: "tester@example.com",
	}}).Error)

	appInstance := app.NewApp()
	dbm := models.NewDBManager(defs.DBTypeSQLite3)
	dbm.SetDB(defs.DBTypeSQLite3, defs.DBRoleDefault, db)
	appInstance.SetDBManager(dbm)
	ctx := app.NewContext(context.Background(), appInstance)

	const serverID = "srv-conn-time"
	assert.NoError(t, db.Create(&models.Server{ServerEntity: &models.ServerEntity{
		ServerID: serverID, TenantID: 1, UserID: 7, ConnectSecret: "secret",
	}}).Error)
	assert.NoError(t, db.Create(&models.UserNotifySettings{
		UserID: 7, EnableServerOffline: true, OfflineDelayServer: 10,
	}).Error)
	cfg := &models.SMTPSettings{Host: "smtp.test"}

	t.Run("断连后真重连则清状态不判掉线", func(t *testing.T) {
		disconnectedAt := time.Now().Add(-2 * time.Hour)
		connAtDisconnect := time.Now().Add(-2*time.Hour - time.Minute) // 断连时的注册时间
		markNodeOffline(defs.CliTypeServer, serverID, disconnectedAt, connAtDisconnect, true)
		reconnectedAt := time.Now().Add(-time.Hour) // 晚于断连时的注册时间 → 真重连
		sent := reconcileNodeOnce(ctx, cfg, defs.CliTypeServer, serverID, reconnectedAt, true, time.Now())
		assert.False(t, sent)
		nodeOfflineMu.Lock()
		_, exists := nodeOfflineStates[nodeOfflineKey(defs.CliTypeServer, serverID)]
		nodeOfflineMu.Unlock()
		assert.False(t, exists, "真重连应清掉防抖状态")
	})

	t.Run("在线节点从未断连不应被对账误判掉线", func(t *testing.T) {
		// 真实场景：节点 10 分钟前注册后一直在线，从未断连 → 从未登记离线状态。
		// 对账任务遍历到它时必须跳过，绝不能凭空建状态、熬过防抖后误发邮件。
		registeredAt := time.Now().Add(-10 * time.Minute)
		firstRun := registeredAt.Add(time.Second)

		sent1 := reconcileNodeOnce(ctx, cfg, defs.CliTypeServer, serverID, registeredAt, true, firstRun)
		assert.False(t, sent1, "首次对账不应发掉线")

		sent2 := reconcileNodeOnce(ctx, cfg, defs.CliTypeServer, serverID, registeredAt, true, firstRun.Add(time.Minute))
		assert.False(t, sent2, "在线节点无断连事件，不应被误判为掉线")

		nodeOfflineMu.Lock()
		_, exists := nodeOfflineStates[nodeOfflineKey(defs.CliTypeServer, serverID)]
		nodeOfflineMu.Unlock()
		assert.False(t, exists, "对账不应为在线节点凭空创建离线状态")
	})
}
