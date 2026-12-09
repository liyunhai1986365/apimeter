package model

import (
	"database/sql"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Set once during startup. The log pool still serves standalone queries.
var mysqlLogTransaction struct {
	main, logs *gorm.DB
	schema     string
}

func configureLogTransaction(main, logs *gorm.DB) error {
	mysqlLogTransaction.main, mysqlLogTransaction.logs, mysqlLogTransaction.schema = nil, nil, ""
	if main == logs || main.Dialector.Name() != common.DatabaseTypeMySQL || logs.Dialector.Name() != common.DatabaseTypeMySQL {
		return nil
	}
	type writer struct{ uuid, schema, account string }
	identity := func(db *gorm.DB) (writer, error) {
		// Compatible servers without server_uuid can use independent logging.
		var w writer
		var variable string
		err := db.Raw("SHOW VARIABLES LIKE 'server_uuid'").Row().Scan(&variable, &w.uuid)
		if err == sql.ErrNoRows {
			return w, nil
		}
		if err != nil {
			return w, err
		}
		err = db.Raw("SELECT DATABASE(), CURRENT_USER()").Row().Scan(&w.schema, &w.account)
		return w, err
	}
	primary, err := identity(main)
	if err != nil {
		return fmt.Errorf("identify main MySQL writer: %w", err)
	}
	logWriter, err := identity(logs)
	if err != nil {
		return fmt.Errorf("identify log MySQL writer: %w", err)
	}
	// Each configured account owns its writes. A separate log account uses
	// its existing durable log receipts even when both schemas share a server.
	if primary.uuid != "" && primary.uuid == logWriter.uuid && primary.account == logWriter.account && logWriter.schema != "" {
		schema := logWriter.schema
		quoted := "`" + strings.ReplaceAll(schema, "`", "``") + "`"
		var incompatible []string
		err = main.Raw("SELECT CONCAT(table_schema, '.', table_name) FROM information_schema.tables WHERE ((table_schema = ? AND table_name IN ?) OR (table_schema = ? AND table_name = 'logs')) AND engine <> 'InnoDB'",
			primary.schema, []string{"users", "tokens", "channels", "tasks", "system_tasks", "user_subscriptions", "subscription_pre_consume_records"}, schema).Scan(&incompatible).Error
		if err != nil {
			return err
		}
		if len(incompatible) != 0 {
			return fmt.Errorf("funding transaction requires InnoDB for %s", strings.Join(incompatible, ", "))
		}
		// Check the primary writer's cross-schema privileges without inserting data.
		table := quoted + ".`logs`"
		probe, err := main.Raw("EXPLAIN INSERT INTO " + table + " (`type`) SELECT `type` FROM " + table + " WHERE 1 = 0").Rows()
		if err != nil {
			return fmt.Errorf("the main MySQL writer needs SELECT and INSERT on %s: %w", table, err)
		}
		if err := probe.Close(); err != nil {
			return err
		}
		mysqlLogTransaction.main, mysqlLogTransaction.logs, mysqlLogTransaction.schema = main, logs, quoted
	}
	return nil
}

func logsShareFundingTransaction() bool {
	return DB == LOG_DB || (mysqlLogTransaction.main == DB && mysqlLogTransaction.logs == LOG_DB && mysqlLogTransaction.schema != "")
}

func fundingLogTable(tx *gorm.DB, table string) *gorm.DB {
	if DB == LOG_DB {
		return tx.Table(table)
	}
	// The table name is a gateway constant. The schema came from DATABASE().
	return tx.Table(mysqlLogTransaction.schema + ".`" + table + "`")
}

func WriteFundingLogTx(tx *gorm.DB, receiptID string, log *Log) error {
	return writeFundingLogTx(tx, receiptID, log, nil)
}

func writeFundingLogTx(tx *gorm.DB, receiptID string, log *Log, issue *TaskSubmissionIssue) error {
	if !logsShareFundingTransaction() {
		if receiptID == "" {
			return fmt.Errorf("missing task log request ID")
		}
		return LOG_DB.Transaction(func(remote *gorm.DB) error {
			return writeTaskBillingLogOnce(remote, receiptID, log, issue)
		})
	}
	if DB != LOG_DB && receiptID != "" {
		// A prior worker with separate credentials may have committed this log
		// before rolling back its funding transaction. The main request lock
		// serializes that worker and this replay across configuration changes.
		id, err := findRemoteLogReceipt(LOG_DB, receiptID)
		if err != nil {
			return err
		}
		if id != 0 {
			return LOG_DB.Transaction(func(remote *gorm.DB) error {
				return readCommittedTaskLog(remote, id, log, issue)
			})
		}
	}
	if err := fundingLogTable(tx, "logs").Create(log).Error; err != nil {
		return err
	}
	return projectFundingLog(fundingLogTable(tx, "billing_usage_items"), log)
}
