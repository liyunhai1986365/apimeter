package service

import (
	"context"
	"database/sql"
	"errors"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/internal/testdb"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"

	"gorm.io/gorm"
	"os"
	"os/exec"
	"testing"
	"time"
)

type imageAccountingPool struct {
	gorm.ConnPool

	stage string
}
type imageAccountingTx struct {
	gorm.Tx
	fault *imageAccountingPool
}

func (p *imageAccountingPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.ConnPool.(gorm.ConnPoolBeginner).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &imageAccountingTx{tx.(gorm.Tx), p}, nil
}
func (x *imageAccountingTx) Commit() error {
	s := x.fault.stage
	if s == "before-commit" {
		os.Exit(71)
	}
	if e := x.Tx.Commit(); e != nil {
		return e
	}
	if s == "after-commit" {
		os.Exit(71)
	}
	if s == "lost-ack" {
		x.fault.stage = ""
		return errors.New("audit: lost acknowledgement")
	}
	return nil
}
func TestImageAccountingCrash(t *testing.T) {
	if child := os.Getenv("IMAGE_POST_CHILD"); child != "" {
		constant.TaskQueryLimit, constant.TaskTimeoutMinutes, common.MemoryCacheEnabled = 33, 1440, false
		db := testdb.OpenChild(t)
		model.DB, model.LOG_DB = db, db
		model.InitColForTest()
		if child == "restart" {
			for range 2 {
				_, e := runTaskPollPage(t.Context(), new(model.TaskPollCursor), nil)
				require.NoError(t, e)
			}
			return
		}
		var task model.Task
		require.NoError(t, db.First(&task).Error)
		if child == "after-receipt" {
			os.Exit(71)
		}

		fault := &imageAccountingPool{db.Statement.ConnPool, child}
		model.DB = db.Session(&gorm.Session{NewDB: true, Context: t.Context()})
		model.DB.Statement.ConnPool = fault
		model.LOG_DB = model.DB
		require.NoError(t, db.Callback().Create().Before("gorm:create").Register("test:crash", func(q *gorm.DB) {
			if q.Statement.Table == "logs" {
				if child == "before-log" {
					os.Exit(71)
				}
				if child == "log-error" {
					q.AddError(errors.New("log DB unavailable"))
				}
			}
		}))
		if os.Getenv("IMAGE_POST_KIND") == "failure" {
			task.Status = model.TaskStatusFailure
			won, e := PersistPolledTask(t.Context(), &task, model.TaskStatusInProgress)
			require.NoError(t, e)
			require.True(t, won)
		} else {
			won, e := RetryImageSettlement(t.Context(), &task)
			require.NoError(t, e)
			require.True(t, won)
		}
		return
	}
	for _, pair := range [][2]string{{"debit", "after-receipt"}, {"debit", "before-commit"}, {"debit", "after-commit"}, {"debit", "lost-ack"}, {"debit", "before-log"}, {"debit", "log-error"}, {"debit", "ok"}, {"difference-refund", "after-commit"}, {"failure", "after-commit"}} {
		kind, stage := pair[0], pair[1]
		t.Run(kind+"-"+stage, func(t *testing.T) {
			pollRecoveryFixture(t)
			task := makeTask(12, 35, 100, 42, BillingSourceWallet, 0)
			task.PrivateData.AsyncImage = true
			task.SubmitTime = time.Now().Unix()
			require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", 12).Updates(map[string]any{"used_quota": 0, "request_count": 0}).Error)
			require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 35).Update("used_quota", 0).Error)
			task.TaskID = "audit6"
			price := 160
			if kind == "difference-refund" {
				price = 60
			}
			if kind != "failure" {
				task.PrivateData.PendingImageSettlement = &model.ImageSettlement{Quota: price, Data: []byte(`{"state":"succeeded","receipt":"intact"}`), Usage: &dto.Usage{InputTokens: 20, OutputTokens: 40, TotalTokens: 60}}
			} else {
				price = 0
			}
			require.NoError(t, model.DB.Create(task).Error)
			run := func(s string) int {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestImageAccountingCrash$", "-test.count=1")
				cmd.Env = append(testdb.ChildEnv(t, model.DB), "IMAGE_POST_CHILD="+s, "IMAGE_POST_KIND="+kind)
				out, e := cmd.CombinedOutput()
				if e != nil && cmd.ProcessState.ExitCode() != 71 {
					t.Fatalf("%v %s", e, out)
				}
				return cmd.ProcessState.ExitCode()
			}
			want := 71
			if stage == "ok" || stage == "log-error" || stage == "lost-ack" {
				want = 0
			}
			require.Equal(t, want, run(stage))
			before := getUserQuota(t, 12)
			require.Equal(t, 0, run("restart"))
			var got model.Task
			require.NoError(t, model.DB.First(&got, task.ID).Error)
			var items, ledger, issues int64
			for v, n := range map[any]*int64{&model.BillingUsageItem{}: &items, &model.AccountLedgerEntry{}: &ledger, &model.SystemTask{}: &issues} {
				require.NoError(t, model.DB.Model(v).Count(n).Error)
			}
			var u model.User
			require.NoError(t, model.DB.First(&u, 12).Error)
			t.Logf("kind=%s stage=%s exit=%d prior=%d after=%d token=%d used=%d logs=%d usage=%d ledger=%d system_tasks=%d receipt=%t status=%s quota=%d settled=%t\n", kind, stage, want, before, u.Quota, getTokenRemainQuota(t, 42), u.UsedQuota, countLogs(t), items, ledger, issues, got.PrivateData.PendingImageSettlement != nil, got.Status, got.Quota, got.ImageQuotaSettled())
			require.Equal(t, 10000-price, u.Quota)
			require.Equal(t, u.Quota, getTokenRemainQuota(t, 42))
			require.Nil(t, got.PrivateData.PendingImageSettlement)
			if kind != "failure" {
				require.EqualValues(t, model.TaskStatusSuccess, got.Status)
				require.Contains(t, string(got.Data), "intact")
			}
			require.EqualValues(t, price, u.UsedQuota)
			require.EqualValues(t, 1, items)
			require.Zero(t, issues)
			require.EqualValues(t, 1, countLogs(t), "exactly one usage/refund log after restart")
		})
	}
}
