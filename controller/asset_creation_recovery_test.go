package controller

import (
	"context"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"gorm.io/driver/mysql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestAssetCreationReceiptSurvivesBindingTimeout(t *testing.T) {
	if dsn := os.Getenv("ASSET_RECEIPT_WORKER_TEST_DSN"); dsn != "" {
		db, err := gorm.Open(mysql.Open(dsn))
		require.NoError(t, err)
		model.DB = db
		common.UsingMySQL = true
		common.UsingSQLite = false
		model.InitColForTest()
		n, err := model.RecoverAssetCreationReceipts(context.Background(), 10)
		require.NoError(t, err)
		require.Equal(t, 1, n)
		return
	}
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"Result":{"Id":"asset-observed","GroupId":"account-A","ProjectName":"test-project","Status":"Processing"}}`)
	}))
	defer upstream.Close()
	router := assetSecurityRouter(t, upstream.URL, "volcengine-assets", "")
	seedAssetOwnershipForTest(t, 20, 1, "group", "account-A")
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
	type snapshot struct {
		Wallet, Key            int
		Consume, Items, Ledger int64
	}
	observed := func(id int) snapshot {
		var user model.User
		var token model.Token
		var result snapshot
		require.NoError(t, model.DB.First(&user, id).Error)
		require.NoError(t, model.DB.Where("user_id = ?", id).First(&token).Error)
		result.Wallet, result.Key = user.Quota, token.RemainQuota
		require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("user_id = ? AND type = ?", id, model.LogTypeConsume).Count(&result.Consume).Error)
		require.NoError(t, model.LOG_DB.Model(&model.BillingUsageItem{}).Where("user_id = ?", id).Count(&result.Items).Error)
		require.NoError(t, model.LOG_DB.Model(&model.AccountLedgerEntry{}).Where("user_id = ?", id).Count(&result.Ledger).Error)
		return result
	}
	a, b := observed(1), observed(2)
	var faults int
	require.NoError(t, model.DB.Callback().Create().Before("gorm:create").Register("observe:timeout", func(tx *gorm.DB) {
		s, ok := tx.Statement.Dest.(*model.ConfigurableResourceState)
		if ok && s.ProfileID == "asset-access-v1" && s.ResourceID == "asset" {
			faults++
			tx.AddError(context.DeadlineExceeded)
		}
	}))

	r := seedanceCall(router, "POST", "/api/assets", `{"GroupId":"account-A","ProjectName":"test-project","AssetType":"Image","URL":"https://example.com/test.png"}`, 1)
	require.Positive(t, faults)
	require.Equal(t, http.StatusAccepted, r.Code, r.Body.String())
	require.Contains(t, r.Body.String(), "asset_binding_pending")
	require.NotContains(t, r.Body.String(), "asset-observed")
	require.EqualValues(t, 1, calls.Load())
	afterA, afterB := observed(1), observed(2)
	require.Equal(t, a, afterA)
	require.Equal(t, b, afterB)
	for _, user := range []int{1, 2} {
		bindings, err := model.FindAssetBindings(user, "asset", "asset-observed")
		require.NoError(t, err)
		require.Empty(t, bindings)
	}
	require.True(t, model.PendingAssetCreationReceipts())
	require.NoError(t, model.DB.Callback().Create().Remove("observe:timeout"))
	// A fresh worker receives no HTTP request state. Its only input is the persisted receipt.
	if db, ok := model.DB.Dialector.(*mysql.Dialector); ok {
		command := exec.Command(os.Args[0], "-test.run=^TestAssetCreationReceiptSurvivesBindingTimeout$")
		command.Env = append(os.Environ(), "ASSET_RECEIPT_WORKER_TEST_DSN="+db.DSN)
		output, err := command.CombinedOutput()
		require.NoError(t, err, string(output))
		t.Log("recovery ran in a new OS process against the same MySQL database")
	} else {
		n, err := model.RecoverAssetCreationReceipts(context.Background(), 10)
		require.NoError(t, err)
		require.Equal(t, 1, n)
	}
	n, err := model.RecoverAssetCreationReceipts(context.Background(), 10)
	require.NoError(t, err)
	require.Zero(t, n)
	owned, err := model.FindAssetBindings(1, "asset", "asset-observed")
	require.NoError(t, err)
	require.Len(t, owned, 1)
	other, err := model.FindAssetBindings(2, "asset", "asset-observed")
	require.NoError(t, err)
	require.Empty(t, other)
	require.EqualValues(t, 1, calls.Load())
	denied := seedanceCall(router, "GET", "/api/assets/asset-observed", "", 2)
	require.Equal(t, http.StatusNotFound, denied.Code)
	require.EqualValues(t, 1, calls.Load())
	allowed := seedanceCall(router, "GET", "/api/assets/asset-observed", "", 1)
	require.Equal(t, http.StatusOK, allowed.Code, allowed.Body.String())
	require.Contains(t, allowed.Body.String(), "asset-observed")
	require.EqualValues(t, 2, calls.Load())
	require.Equal(t, a, observed(1))
	require.Equal(t, b, observed(2))
	t.Logf("upstream_accepts=1 http=%d recovered_A=1 recovered_B=0 replay=0 A=%+v B=%+v", r.Code, a, b)

}

func TestLateAssetCreationReceiptKeepsUser(t *testing.T) {
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	var release sync.Once
	unblock := func() { release.Do(func() { close(releaseFirst) }) }
	var accepts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", 500)
			return
		}
		group := "account-B"
		asset := "asset-receipt-B"
		if strings.Contains(string(body), "account-A") {
			group = "account-A"
			asset = "asset-receipt-A"
			close(firstEntered)
			<-releaseFirst
		} else if !strings.Contains(string(body), "account-B") {
			http.Error(w, "unknown group", 400)
			return
		}
		accepts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"Result":{"Id":"%s","GroupId":"%s","ProjectName":"test-project","Status":"Processing"}}`, asset, group)
	}))
	defer upstream.Close()
	defer unblock()
	router := assetSecurityRouter(t, upstream.URL, "volcengine-assets", "")
	seedAssetOwnershipForTest(t, 20, 1, "group", "account-A")
	seedAssetOwnershipForTest(t, 20, 2, "group", "account-B")
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.BillingUsageItem{}, &model.AccountLedgerEntry{}))
	type snapshot struct {
		Wallet, Key            int
		Consume, Items, Ledger int64
	}
	observed := func(id int) snapshot {
		var user model.User
		var token model.Token
		var result snapshot
		require.NoError(t, model.DB.First(&user, id).Error)
		require.NoError(t, model.DB.Where("user_id = ?", id).First(&token).Error)
		result.Wallet, result.Key = user.Quota, token.RemainQuota
		require.NoError(t, model.LOG_DB.Model(&model.Log{}).Where("user_id = ? AND type = ?", id, model.LogTypeConsume).Count(&result.Consume).Error)
		require.NoError(t, model.LOG_DB.Model(&model.BillingUsageItem{}).Where("user_id = ?", id).Count(&result.Items).Error)
		require.NoError(t, model.LOG_DB.Model(&model.AccountLedgerEntry{}).Where("user_id = ?", id).Count(&result.Ledger).Error)
		return result
	}
	a, b := observed(1), observed(2)
	body := func(group string) string {
		return fmt.Sprintf(`{"GroupId":"%s","ProjectName":"test-project","AssetType":"Image","URL":"https://example.com/test.png"}`, group)
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- seedanceCall(router, "POST", "/api/assets", body("account-A"), 1) }()
	select {
	case <-firstEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("A upstream not called within 5 seconds")
	}
	second := seedanceCall(router, "POST", "/api/assets", body("account-B"), 2)
	require.Equal(t, 200, second.Code, second.Body.String())
	lookup := func(user int, id string, count int) {
		bindings, err := model.FindAssetBindings(user, "asset", id)
		require.NoError(t, err)
		require.Len(t, bindings, count)
	}
	lookup(1, "asset-receipt-A", 0)
	lookup(1, "asset-receipt-B", 0)
	lookup(2, "asset-receipt-B", 1)
	unblock()
	var ar *httptest.ResponseRecorder
	select {
	case ar = <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("A response not returned within 5 seconds")
	}
	require.Equal(t, 200, ar.Code, ar.Body.String())
	lookup(1, "asset-receipt-A", 1)
	lookup(1, "asset-receipt-B", 0)
	lookup(2, "asset-receipt-A", 0)
	lookup(2, "asset-receipt-B", 1)
	require.EqualValues(t, 2, accepts.Load())
	afterA, afterB := observed(1), observed(2)
	require.Equal(t, a, afterA)
	require.Equal(t, b, afterB)
	t.Logf("upstream_accepts=2 response_order=B,A http_A=%d http_B=%d bindings_A=[A] bindings_B=[B] A_before=%+v A_after=%+v B_before=%+v B_after=%+v", ar.Code, second.Code, a, afterA, b, afterB)
}
