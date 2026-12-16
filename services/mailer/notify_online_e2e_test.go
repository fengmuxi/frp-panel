package mailer

import (
	"bufio"
	"context"
	"fmt"
	"mime"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fengmuxi/frp-panel/defs"
	"github.com/fengmuxi/frp-panel/models"
	"github.com/fengmuxi/frp-panel/services/app"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"gorm.io/gorm"
)

// fakeSMTP 是一个最小 SMTP 服务器，记录收到的所有邮件 Subject。
// 用于端到端验证通知链路确实发出了邮件，而不只是检查状态机。
type fakeSMTP struct {
	listener net.Listener
	mu       sync.Mutex
	subjects []string
	done     chan struct{}
}

func startFakeSMTP(t *testing.T) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	assert.NoError(t, err)
	f := &fakeSMTP{listener: ln, done: make(chan struct{})}
	go f.serve()
	t.Cleanup(func() { ln.Close() })
	return f
}

func (f *fakeSMTP) addr() (string, int) {
	host, portStr, _ := net.SplitHostPort(f.listener.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return host, port
}

func (f *fakeSMTP) serve() {
	for {
		conn, err := f.listener.Accept()
		if err != nil {
			return
		}
		go f.handle(conn)
	}
}

func (f *fakeSMTP) handle(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	send := func(s string) { w.WriteString(s + "\r\n"); w.Flush() }
	send("220 localhost fake smtp")

	inData := false
	var dataLines []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		if inData {
			if line == "." {
				inData = false
				full := strings.Join(dataLines, "\n")
				for _, l := range dataLines {
					if strings.HasPrefix(l, "Subject: ") {
						f.mu.Lock()
						f.subjects = append(f.subjects, strings.TrimPrefix(l, "Subject: "))
						f.mu.Unlock()
						break
					}
				}
				_ = full
				send("250 OK")
				continue
			}
			dataLines = append(dataLines, line)
			continue
		}
		upper := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(upper, "EHLO"), strings.HasPrefix(upper, "HELO"):
			send("250 localhost")
		case strings.HasPrefix(upper, "MAIL FROM"), strings.HasPrefix(upper, "RCPT TO"):
			send("250 OK")
		case strings.HasPrefix(upper, "DATA"):
			inData = true
			dataLines = nil
			send("354 End data with <CR><LF>.<CR><LF>")
		case strings.HasPrefix(upper, "QUIT"):
			send("221 Bye")
			return
		default:
			send("250 OK")
		}
	}
}

func (f *fakeSMTP) waitSubjects(t *testing.T, n int, timeout time.Duration) []string {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		got := append([]string(nil), f.subjects...)
		f.mu.Unlock()
		if len(got) >= n {
			return got
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.mu.Lock()
	got := append([]string(nil), f.subjects...)
	f.mu.Unlock()
	return got
}

// setupNotifyTestCtx 构造带 SMTP 配置、用户、节点、通知开关的测试上下文。
func setupNotifyTestCtx(t *testing.T, host string, port int) (*app.Context, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	assert.NoError(t, err)
	assert.NoError(t, db.AutoMigrate(
		&models.Server{}, &models.Client{}, &models.UserNotifySettings{},
		&models.SMTPSettings{}, &models.ResourceNotifyPrefs{}, &models.User{},
	))
	assert.NoError(t, db.Create(&models.User{UserEntity: &models.UserEntity{
		UserID: 7, UserName: "tester", Email: "tester@example.com",
	}}).Error)
	assert.NoError(t, db.Create(&models.SMTPSettings{
		Host: host, Port: port, FromAddress: "noreply@example.com",
		Encryption: EncryptionNone,
		EnableServerOffline: true, EnableServerOnline: true,
		EnableClientOffline: true, EnableClientOnline: true,
	}).Error)
	assert.NoError(t, db.Create(&models.UserNotifySettings{
		UserID: 7,
		EnableServerOffline: true, EnableServerOnline: true,
		EnableClientOffline: true, EnableClientOnline: true,
	}).Error)
	// 节点记录：NotifyNodeOnline 需先按 ID 查节点确定所属用户与开关
	assert.NoError(t, db.Create(&models.Server{ServerEntity: &models.ServerEntity{
		ServerID: "srv-online-e2e", TenantID: 1, UserID: 7, ConnectSecret: "secret",
	}}).Error)
	assert.NoError(t, db.Create(&models.Client{ClientEntity: &models.ClientEntity{
		ClientID: "cli-flap-e2e", TenantID: 1, UserID: 7, ConnectSecret: "secret",
	}}).Error)

	appInstance := app.NewApp()
	dbm := models.NewDBManager(defs.DBTypeSQLite3)
	dbm.SetDB(defs.DBTypeSQLite3, defs.DBRoleDefault, db)
	appInstance.SetDBManager(dbm)
	return app.NewContext(context.Background(), appInstance), db
}

// TestOnlineMailSentAfterConfirmedOffline 端到端验证：
// 真掉线确认后节点恢复注册，必须发出上线提醒邮件。
// 这是对用户"开了上线提醒却收不到"的回归测试。
func TestOnlineMailSentAfterConfirmedOffline(t *testing.T) {
	resetNodeOfflineState(t)
	smtp := startFakeSMTP(t)
	host, port := smtp.addr()
	ctx, db := setupNotifyTestCtx(t, host, port)

	const cliType, clientID = defs.CliTypeServer, "srv-online-e2e"
	markNodeOffline(cliType, clientID, time.Now(), time.Now().Add(-time.Minute), true)
	confirmNodeOffline(cliType, clientID) // 熬过防抖、确认真掉线

	NotifyNodeOnline(ctx, cliType, clientID)

	subjects := smtp.waitSubjects(t, 1, 3*time.Second)
	assert.Len(t, subjects, 1, "真掉线恢复后应发出一封上线邮件")
	if len(subjects) > 0 {
		// Subject 经 RFC 2047 Q 编码（中文），需解码后再断言
		decoded, err := new(mime.WordDecoder).DecodeHeader(subjects[0])
		if err != nil {
			decoded = subjects[0]
		}
		assert.Contains(t, decoded, "上线", fmt.Sprintf("subject=%s decoded=%s", subjects[0], decoded))
	}
	// 上线邮件发出后锁存器与掉线状态都被消费
	assert.False(t, consumeNodeRecovery(cliType, clientID), "上线提醒后锁存器应已消费")
	nodeOfflineMu.Lock()
	_, exists := nodeOfflineStates[nodeOfflineKey(cliType, clientID)]
	nodeOfflineMu.Unlock()
	assert.False(t, exists, "上线提醒后应清掉掉线状态")

	_ = db
}

// TestNoOnlineMailForFlap 闪断（未确认真掉线）恢复时不应发上线邮件。
func TestNoOnlineMailForFlap(t *testing.T) {
	resetNodeOfflineState(t)
	smtp := startFakeSMTP(t)
	host, port := smtp.addr()
	ctx, _ := setupNotifyTestCtx(t, host, port)

	const cliType, clientID = defs.CliTypeClient, "cli-flap-e2e"
	// 未调用 confirmNodeOffline：未熬过防抖窗口
	NotifyNodeOnline(ctx, cliType, clientID)

	subjects := smtp.waitSubjects(t, 1, 500*time.Millisecond)
	assert.Empty(t, subjects, "闪断恢复不应发上线邮件")
}
