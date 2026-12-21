package model

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

var commonGroupCol string
var commonKeyCol string
var commonTrueVal string
var commonFalseVal string

var logKeyCol string
var logGroupCol string

func CommonGroupCol() string {
	if commonGroupCol == "" {
		if common.UsingPostgreSQL {
			return `"group"`
		}
		return "`group`"
	}
	return commonGroupCol
}

func CommonLogGroupCol() string {
	if logGroupCol == "" {
		if common.LogSqlType == common.DatabaseTypePostgreSQL || (common.LogSqlType == "" && common.UsingPostgreSQL) {
			return `"group"`
		}
		return "`group`"
	}
	return logGroupCol
}

func initCol() {
	// init common column names
	if common.UsingPostgreSQL {
		commonGroupCol = `"group"`
		commonKeyCol = `"key"`
		commonTrueVal = "true"
		commonFalseVal = "false"
	} else {
		commonGroupCol = "`group`"
		commonKeyCol = "`key`"
		commonTrueVal = "1"
		commonFalseVal = "0"
	}
	if os.Getenv("LOG_SQL_DSN") != "" {
		switch common.LogSqlType {
		case common.DatabaseTypePostgreSQL:
			logGroupCol = `"group"`
			logKeyCol = `"key"`
		default:
			logGroupCol = commonGroupCol
			logKeyCol = commonKeyCol
		}
	} else {
		// LOG_SQL_DSN 为空时，日志数据库与主数据库相同
		if common.UsingPostgreSQL {
			logGroupCol = `"group"`
			logKeyCol = `"key"`
		} else {
			logGroupCol = commonGroupCol
			logKeyCol = commonKeyCol
		}
	}
	// log sql type and database type
	//common.SysLog("Using Log SQL Type: " + common.LogSqlType)
}

func InitColForTest() {
	initCol()
}

var DB *gorm.DB

var LOG_DB *gorm.DB

const LogTokenMetricsBackfillWatermarkOption = "LogTokenMetricsBackfillWatermark"

func createRootAccountIfNeed() error {
	var user User
	//if user.Status != common.UserStatusEnabled {
	if err := DB.First(&user).Error; err != nil {
		common.SysLog("no user exists, create a root user for you: username is root, password is 123456")
		hashedPassword, err := common.Password2Hash("123456")
		if err != nil {
			return err
		}
		rootUser := User{
			Username:    "root",
			Password:    hashedPassword,
			Role:        common.RoleRootUser,
			Status:      common.UserStatusEnabled,
			DisplayName: "Root User",
			AccessToken: nil,
			Quota:       100000000,
		}
		DB.Create(&rootUser)
	}
	return nil
}

func CheckSetup() {
	setup := GetSetup()
	if setup == nil {
		// No setup record exists, check if we have a root user
		if RootUserExists() {
			common.SysLog("system is not initialized, but root user exists")
			// Create setup record
			newSetup := Setup{
				Version:       common.Version,
				InitializedAt: time.Now().Unix(),
			}
			err := DB.Create(&newSetup).Error
			if err != nil {
				common.SysLog("failed to create setup record: " + err.Error())
			}
			constant.Setup = true
		} else {
			common.SysLog("system is not initialized and no root user exists")
			constant.Setup = false
		}
	} else {
		// Setup record exists, system is initialized
		common.SysLog("system is already initialized at: " + time.Unix(setup.InitializedAt, 0).String())
		constant.Setup = true
	}
}

func chooseDB(envName string, isLog bool) (*gorm.DB, error) {
	defer func() {
		initCol()
	}()
	dsn := os.Getenv(envName)
	if dsn != "" {
		if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
			// Use PostgreSQL
			common.SysLog("using PostgreSQL as database")
			if !isLog {
				common.UsingPostgreSQL = true
			} else {
				common.LogSqlType = common.DatabaseTypePostgreSQL
			}
			return gorm.Open(postgres.New(postgres.Config{
				DSN:                  dsn,
				PreferSimpleProtocol: true, // disables implicit prepared statement usage
			}), &gorm.Config{
				PrepareStmt: true, // precompile SQL
			})
		}
		if strings.HasPrefix(dsn, "local") {
			common.SysLog("SQL_DSN not set, using SQLite as database")
			if !isLog {
				common.UsingSQLite = true
			} else {
				common.LogSqlType = common.DatabaseTypeSQLite
			}
			return gorm.Open(sqlite.Open(common.SQLitePath), &gorm.Config{
				PrepareStmt: true, // precompile SQL
			})
		}
		// Use MySQL
		common.SysLog("using MySQL as database")
		// check parseTime
		if !strings.Contains(dsn, "parseTime") {
			if strings.Contains(dsn, "?") {
				dsn += "&parseTime=true"
			} else {
				dsn += "?parseTime=true"
			}
		}
		if !isLog {
			common.UsingMySQL = true
		} else {
			common.LogSqlType = common.DatabaseTypeMySQL
		}
		return gorm.Open(mysql.Open(dsn), &gorm.Config{
			PrepareStmt: true, // precompile SQL
		})
	}
	// Use SQLite
	common.SysLog("SQL_DSN not set, using SQLite as database")
	common.UsingSQLite = true
	return gorm.Open(sqlite.Open(common.SQLitePath), &gorm.Config{
		PrepareStmt: true, // precompile SQL
	})
}

func InitDB() (err error) {
	db, err := chooseDB("SQL_DSN", false)
	if err == nil {
		if common.DebugEnabled {
			db = db.Debug()
		}
		DB = db
		// MySQL charset/collation startup check: ensure Chinese-capable charset
		if common.UsingMySQL {
			if err := checkMySQLChineseSupport(DB); err != nil {
				panic(err)
			}
		}
		sqlDB, err := DB.DB()
		if err != nil {
			return err
		}
		sqlDB.SetMaxIdleConns(common.GetEnvOrDefault("SQL_MAX_IDLE_CONNS", 100))
		sqlDB.SetMaxOpenConns(common.GetEnvOrDefault("SQL_MAX_OPEN_CONNS", 1000))
		sqlDB.SetConnMaxLifetime(time.Second * time.Duration(common.GetEnvOrDefault("SQL_MAX_LIFETIME", 60)))

		if !common.IsMasterNode {
			return nil
		}
		if common.UsingMySQL {
			//_, _ = sqlDB.Exec("ALTER TABLE channels MODIFY model_mapping TEXT;") // TODO: delete this line when most users have upgraded
		}
		common.SysLog("database migration started")
		err = migrateDB()
		return err
	} else {
		common.FatalLog(err)
	}
	return err
}

func InitLogDB() (err error) {
	if os.Getenv("LOG_SQL_DSN") == "" {
		LOG_DB = DB
		if !common.IsMasterNode {
			return nil
		}
		if err := migrateBillingStatementWorkflow(); err != nil {
			return err
		}
		if err := restoreArchivedLogID(); err != nil {
			return err
		}
		return migrateLogTokenMetrics()
	}
	db, err := chooseDB("LOG_SQL_DSN", true)
	if err == nil {
		if common.DebugEnabled {
			db = db.Debug()
		}
		LOG_DB = db
		// If log DB is MySQL, also ensure Chinese-capable charset
		if common.LogSqlType == common.DatabaseTypeMySQL {
			if err := checkMySQLChineseSupport(LOG_DB); err != nil {
				panic(err)
			}
		}
		sqlDB, err := LOG_DB.DB()
		if err != nil {
			return err
		}
		sqlDB.SetMaxIdleConns(common.GetEnvOrDefault("SQL_MAX_IDLE_CONNS", 100))
		sqlDB.SetMaxOpenConns(common.GetEnvOrDefault("SQL_MAX_OPEN_CONNS", 1000))
		sqlDB.SetConnMaxLifetime(time.Second * time.Duration(common.GetEnvOrDefault("SQL_MAX_LIFETIME", 60)))

		if common.IsMasterNode {
			common.SysLog("database migration started")
			if err := migrateLOGDB(); err != nil {
				return err
			}
		}
		return configureLogTransaction(DB, LOG_DB)
	} else {
		common.FatalLog(err)
	}
	return err
}

func migrateDB() error {
	if err := migrateCreditQuotaStorageToBigint(); err != nil {
		return err
	}
	// Migrate price_amount column from float/double to decimal for existing tables
	migrateSubscriptionPlanPriceAmount()
	// Migrate model_limits column from varchar to text for existing tables
	if err := migrateTokenModelLimitsToText(); err != nil {
		return err
	}
	if err := normalizeAgentDecimalTablesForSQLite(); err != nil {
		return err
	}
	if err := migrateAgentGroupRatiosMappingColumns(); err != nil {
		return err
	}
	if err := migrateAgentUserGroupColumn(); err != nil {
		return err
	}
	err := DB.AutoMigrate(
		&Channel{},
		&Workspace{},
		&WorkspaceMember{},
		&Token{},
		&User{},
		&UserSession{},
		&AuthFlow{},
		&ExternalIdentityClaim{},
		&CreditQuotaRecord{},
		&PasskeyCredential{},
		&Option{},
		&Redemption{},
		&Ability{},
		&Log{},
		&Midjourney{},
		&TopUp{},
		&StripeAutoRecharge{},
		&BalanceForecast{},
		&CryptoPayment{},
		&AffiliateTopUpReward{},
		&AffiliateConsumeReward{},
		&AffiliateWithdrawal{},
		&QuotaData{},
		&QuotaFlushReceipt{},
		&Task{},
		&Model{},
		&Vendor{},
		&NewAPISupplier{},
		&NewAPISupplierChannel{},
		&ModelChannelTestResult{},
		&ChannelOperationRecord{},
		&RetryRouteEvent{},
		&PrefillGroup{},
		&Setup{},
		&TwoFA{},
		&TwoFABackupCode{},
		&Checkin{},
		&SubscriptionOrder{},
		&UserSubscription{},
		&SubscriptionPreConsumeRecord{},
		&CustomOAuthProvider{},
		&UserOAuthBinding{},
		&OpenMosaicSSOTokenBinding{},
		&OpenMosaicSSOAuthorizationCode{},
		&PerfMetric{},
		&Agent{},
		&AgentDomain{},
		&AgentUser{},
		&AgentPricingRule{},
		&AgentGroupRatio{},
		&AgentUserGroupConfig{},
		&AgentAnnouncement{},
		&AgentLedger{},
		&AgentWithdrawal{},
		&BillingUsageItem{},
		&AccountLedgerEntry{},
		&BillingStatement{},
		&BillingStatementSummary{},
		&BillingBalanceAdjustmentOperation{},
		&ConfigurableResourceState{},
		&SystemTask{},
		&SystemTaskLock{},
		&SystemInstance{},
		&RoutingStrategySnapshot{},
		&CasbinRule{},
		&AuthzRole{},
	)
	if err != nil {
		return err
	}
	if err := InitializeUserAuthVersions(); err != nil {
		return err
	}
	if err := InitializeExternalIdentityClaims(); err != nil {
		return err
	}
	if common.UsingSQLite {
		if err := ensureSubscriptionPlanTableSQLite(); err != nil {
			return err
		}
	} else {
		if err := DB.AutoMigrate(&SubscriptionPlan{}); err != nil {
			return err
		}
	}
	if err := activateLegacyPendingAgentDomains(); err != nil {
		return err
	}
	if err := migrateWorkspaceMembers(); err != nil {
		return err
	}
	if err := BackfillTaskTokenFields(); err != nil {
		return err
	}
	return nil
}

func migrateDBFast() error {
	if err := migrateCreditQuotaStorageToBigint(); err != nil {
		return err
	}
	var wg sync.WaitGroup

	migrations := []struct {
		model interface{}
		name  string
	}{
		{&Channel{}, "Channel"},
		{&Workspace{}, "Workspace"},
		{&WorkspaceMember{}, "WorkspaceMember"},
		{&Token{}, "Token"},
		{&User{}, "User"},
		{&UserSession{}, "UserSession"},
		{&AuthFlow{}, "AuthFlow"},
		{&ExternalIdentityClaim{}, "ExternalIdentityClaim"},
		{&CreditQuotaRecord{}, "CreditQuotaRecord"},
		{&PasskeyCredential{}, "PasskeyCredential"},
		{&Option{}, "Option"},
		{&Redemption{}, "Redemption"},
		{&Ability{}, "Ability"},
		{&Log{}, "Log"},
		{&Midjourney{}, "Midjourney"},
		{&TopUp{}, "TopUp"},
		{&StripeAutoRecharge{}, "StripeAutoRecharge"},
		{&BalanceForecast{}, "BalanceForecast"},
		{&CryptoPayment{}, "CryptoPayment"},
		{&AffiliateTopUpReward{}, "AffiliateTopUpReward"},
		{&AffiliateConsumeReward{}, "AffiliateConsumeReward"},
		{&AffiliateWithdrawal{}, "AffiliateWithdrawal"},
		{&QuotaData{}, "QuotaData"},
		{&QuotaFlushReceipt{}, "QuotaFlushReceipt"},
		{&Task{}, "Task"},
		{&Model{}, "Model"},
		{&Vendor{}, "Vendor"},
		{&NewAPISupplier{}, "NewAPISupplier"},
		{&NewAPISupplierChannel{}, "NewAPISupplierChannel"},
		{&ModelChannelTestResult{}, "ModelChannelTestResult"},
		{&ChannelOperationRecord{}, "ChannelOperationRecord"},
		{&RetryRouteEvent{}, "RetryRouteEvent"},
		{&PrefillGroup{}, "PrefillGroup"},
		{&Setup{}, "Setup"},
		{&TwoFA{}, "TwoFA"},
		{&TwoFABackupCode{}, "TwoFABackupCode"},
		{&Checkin{}, "Checkin"},
		{&SubscriptionOrder{}, "SubscriptionOrder"},
		{&UserSubscription{}, "UserSubscription"},
		{&SubscriptionPreConsumeRecord{}, "SubscriptionPreConsumeRecord"},
		{&CustomOAuthProvider{}, "CustomOAuthProvider"},
		{&UserOAuthBinding{}, "UserOAuthBinding"},
		{&OpenMosaicSSOTokenBinding{}, "OpenMosaicSSOTokenBinding"},
		{&OpenMosaicSSOAuthorizationCode{}, "OpenMosaicSSOAuthorizationCode"},
		{&PerfMetric{}, "PerfMetric"},
		{&Agent{}, "Agent"},
		{&AgentDomain{}, "AgentDomain"},
		{&AgentUser{}, "AgentUser"},
		{&AgentPricingRule{}, "AgentPricingRule"},
		{&AgentGroupRatio{}, "AgentGroupRatio"},
		{&AgentUserGroupConfig{}, "AgentUserGroupConfig"},
		{&AgentAnnouncement{}, "AgentAnnouncement"},
		{&AgentLedger{}, "AgentLedger"},
		{&AgentWithdrawal{}, "AgentWithdrawal"},
		{&BillingUsageItem{}, "BillingUsageItem"},
		{&AccountLedgerEntry{}, "AccountLedgerEntry"},
		{&BillingStatement{}, "BillingStatement"},
		{&BillingStatementSummary{}, "BillingStatementSummary"},
		{&BillingBalanceAdjustmentOperation{}, "BillingBalanceAdjustmentOperation"},
		{&ConfigurableResourceState{}, "ConfigurableResourceState"},
		{&CasbinRule{}, "CasbinRule"},
		{&AuthzRole{}, "AuthzRole"},
	}
	// 动态计算migration数量，确保errChan缓冲区足够大
	errChan := make(chan error, len(migrations))

	for _, m := range migrations {
		wg.Add(1)
		go func(model interface{}, name string) {
			defer wg.Done()
			if err := DB.AutoMigrate(model); err != nil {
				errChan <- fmt.Errorf("failed to migrate %s: %v", name, err)
			}
		}(m.model, m.name)
	}

	// Wait for all migrations to complete
	wg.Wait()
	close(errChan)

	// Check for any errors
	for err := range errChan {
		if err != nil {
			return err
		}
	}
	if err := InitializeUserAuthVersions(); err != nil {
		return err
	}
	if err := InitializeExternalIdentityClaims(); err != nil {
		return err
	}
	if common.UsingSQLite {
		if err := ensureSubscriptionPlanTableSQLite(); err != nil {
			return err
		}
	} else {
		if err := DB.AutoMigrate(&SubscriptionPlan{}); err != nil {
			return err
		}
	}
	if err := migrateAgentGroupRatiosMappingColumns(); err != nil {
		return err
	}
	if err := migrateAgentUserGroupColumn(); err != nil {
		return err
	}
	if err := activateLegacyPendingAgentDomains(); err != nil {
		return err
	}
	if err := migrateWorkspaceMembers(); err != nil {
		return err
	}
	if err := BackfillTaskTokenFields(); err != nil {
		return err
	}
	common.SysLog("database migrated")
	return nil
}

func activateLegacyPendingAgentDomains() error {
	if DB == nil || !DB.Migrator().HasTable(&AgentDomain{}) {
		return nil
	}
	return DB.Model(&AgentDomain{}).
		Where("status = ?", AgentDomainStatusPending).
		Update("status", AgentDomainStatusActive).Error
}

func migrateAgentGroupRatiosMappingColumns() error {
	if DB == nil || !DB.Migrator().HasTable(&AgentGroupRatio{}) {
		return nil
	}
	if !DB.Migrator().HasColumn(&AgentGroupRatio{}, "system_group_name") {
		if err := DB.Migrator().AddColumn(&AgentGroupRatio{}, "SystemGroupName"); err != nil {
			return err
		}
	}
	if !DB.Migrator().HasColumn(&AgentGroupRatio{}, "visible") {
		if err := DB.Migrator().AddColumn(&AgentGroupRatio{}, "Visible"); err != nil {
			return err
		}
	}
	if !DB.Migrator().HasColumn(&AgentGroupRatio{}, "description") {
		if err := DB.Migrator().AddColumn(&AgentGroupRatio{}, "Description"); err != nil {
			return err
		}
	}
	if err := DB.Model(&AgentGroupRatio{}).
		Where("system_group_name = '' OR system_group_name IS NULL").
		Update("system_group_name", gorm.Expr("group_name")).Error; err != nil {
		return err
	}
	return DB.Model(&AgentGroupRatio{}).
		Where("visible IS NULL").
		Update("visible", true).Error
}

func migrateAgentUserGroupColumn() error {
	if DB == nil {
		return nil
	}
	if DB.Migrator().HasTable(&AgentUser{}) && !DB.Migrator().HasColumn(&AgentUser{}, "group") {
		if err := DB.Migrator().AddColumn(&AgentUser{}, "Group"); err != nil {
			return err
		}
	}
	if DB.Migrator().HasTable(&AgentUserGroupConfig{}) && !DB.Migrator().HasColumn(&AgentUserGroupConfig{}, "group_ratios") {
		if err := DB.Migrator().AddColumn(&AgentUserGroupConfig{}, "GroupRatios"); err != nil {
			return err
		}
	}
	return nil
}

func migrateLOGDB() error {
	var err error
	if err = LOG_DB.AutoMigrate(&Log{}); err != nil {
		return err
	}
	if err = LOG_DB.AutoMigrate(&BillingUsageItem{}, &AccountLedgerEntry{}, &BillingStatement{}, &BillingStatementSummary{}); err != nil {
		return err
	}
	if err = migrateBillingStatementWorkflow(); err != nil {
		return err
	}
	if err := restoreArchivedLogID(); err != nil {
		return err
	}
	return migrateLogTokenMetrics()
}

func migrateLogTokenMetrics() error {
	common.OptionMapRWMutex.RLock()
	value, exists := common.OptionMap[LogTokenMetricsBackfillWatermarkOption]
	common.OptionMapRWMutex.RUnlock()

	watermark := 0
	if exists {
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || parsed < 0 {
			return fmt.Errorf("invalid %s value %q", LogTokenMetricsBackfillWatermarkOption, value)
		}
		watermark = parsed
	}

	nextWatermark, err := BackfillLogTokenMetricsAfter(watermark)
	if err != nil {
		return err
	}
	if err := UpdateOption(LogTokenMetricsBackfillWatermarkOption, strconv.Itoa(nextWatermark)); err != nil {
		return fmt.Errorf("persist %s: %w", LogTokenMetricsBackfillWatermarkOption, err)
	}
	common.SysLog(fmt.Sprintf("log token metrics backfill completed: watermark %d -> %d", watermark, nextWatermark))
	return nil
}

type sqliteColumnDef struct {
	Name string
	DDL  string
}

func normalizeAgentDecimalTablesForSQLite() error {
	if !common.UsingSQLite {
		return nil
	}
	tables := map[string]map[string]string{
		"agents": {
			"default_markup":    "real DEFAULT 1",
			"withdraw_fee_rate": "real DEFAULT 0",
		},
		"agent_pricing_rules": {
			"markup": "real DEFAULT 1",
		},
		"agent_group_ratios": {
			"ratio": "real DEFAULT 1",
		},
		"agent_withdrawals": {
			"amount_money": "real DEFAULT 0",
			"fee":          "real DEFAULT 0",
		},
	}
	for tableName, replacements := range tables {
		if err := normalizeSQLiteDecimalColumns(tableName, replacements); err != nil {
			return err
		}
	}
	return nil
}

func normalizeSQLiteDecimalColumns(tableName string, replacements map[string]string) error {
	if !DB.Migrator().HasTable(tableName) {
		return nil
	}
	var createSQL string
	if err := DB.Raw("SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?", tableName).Scan(&createSQL).Error; err != nil {
		return err
	}
	if !strings.Contains(strings.ToLower(createSQL), "decimal(") {
		return nil
	}

	var cols []struct {
		Cid       int    `gorm:"column:cid"`
		Name      string `gorm:"column:name"`
		Type      string `gorm:"column:type"`
		NotNull   int    `gorm:"column:notnull"`
		DfltValue string `gorm:"column:dflt_value"`
		PK        int    `gorm:"column:pk"`
	}
	if err := DB.Raw("PRAGMA table_info(`" + tableName + "`)").Scan(&cols).Error; err != nil {
		return err
	}
	if len(cols) == 0 {
		return nil
	}

	tempTable := tableName + "__decimal_fix"
	columnDefs := make([]string, 0, len(cols))
	columnNames := make([]string, 0, len(cols))
	primaryKeys := make([]string, 0)
	for _, col := range cols {
		quotedName := "`" + col.Name + "`"
		columnType := col.Type
		if replacement, ok := replacements[col.Name]; ok {
			columnType = replacement
		}
		def := quotedName + " " + columnType
		if col.NotNull != 0 {
			def += " NOT NULL"
		}
		if col.DfltValue != "" && !strings.Contains(strings.ToLower(columnType), " default ") {
			def += " DEFAULT " + col.DfltValue
		}
		if col.PK > 0 {
			primaryKeys = append(primaryKeys, quotedName)
		}
		columnDefs = append(columnDefs, def)
		columnNames = append(columnNames, quotedName)
	}
	if len(primaryKeys) > 0 {
		columnDefs = append(columnDefs, "PRIMARY KEY ("+strings.Join(primaryKeys, ",")+")")
	}

	return DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("DROP TABLE IF EXISTS `" + tempTable + "`").Error; err != nil {
			return err
		}
		if err := tx.Exec("CREATE TABLE `" + tempTable + "` (" + strings.Join(columnDefs, ",") + ")").Error; err != nil {
			return err
		}
		columns := strings.Join(columnNames, ",")
		if err := tx.Exec("INSERT INTO `" + tempTable + "` (" + columns + ") SELECT " + columns + " FROM `" + tableName + "`").Error; err != nil {
			return err
		}
		if err := tx.Exec("DROP TABLE `" + tableName + "`").Error; err != nil {
			return err
		}
		if err := tx.Exec("ALTER TABLE `" + tempTable + "` RENAME TO `" + tableName + "`").Error; err != nil {
			return err
		}
		return nil
	})
}

func ensureSubscriptionPlanTableSQLite() error {
	if !common.UsingSQLite {
		return nil
	}
	tableName := "subscription_plans"
	if !DB.Migrator().HasTable(tableName) {
		createSQL := `CREATE TABLE ` + "`" + tableName + "`" + ` (
` + "`id`" + ` integer,
` + "`title`" + ` varchar(128) NOT NULL,
` + "`subtitle`" + ` varchar(255) DEFAULT '',
` + "`price_amount`" + ` decimal(10,6) NOT NULL,
` + "`currency`" + ` varchar(8) NOT NULL DEFAULT 'USD',
` + "`duration_unit`" + ` varchar(16) NOT NULL DEFAULT 'month',
` + "`duration_value`" + ` integer NOT NULL DEFAULT 1,
` + "`custom_seconds`" + ` bigint NOT NULL DEFAULT 0,
` + "`enabled`" + ` numeric DEFAULT 1,
` + "`sort_order`" + ` integer DEFAULT 0,
` + "`discount_description`" + ` varchar(64) DEFAULT '',
` + "`stripe_price_id`" + ` varchar(128) DEFAULT '',
` + "`creem_product_id`" + ` varchar(128) DEFAULT '',
` + "`waffo_pancake_product_id`" + ` varchar(128) DEFAULT '',
` + "`max_purchase_per_user`" + ` integer DEFAULT 0,
` + "`upgrade_group`" + ` varchar(64) DEFAULT '',
` + "`token_group`" + ` varchar(64) DEFAULT 'auto',
` + "`total_amount`" + ` bigint NOT NULL DEFAULT 0,
` + "`quota_reset_amount`" + ` bigint NOT NULL DEFAULT 0,
` + "`model_limits_enabled`" + ` numeric DEFAULT 0,
` + "`model_limits`" + ` text,
` + "`quota_reset_period`" + ` varchar(16) DEFAULT 'never',
` + "`quota_reset_custom_seconds`" + ` bigint DEFAULT 0,
` + "`created_at`" + ` bigint,
` + "`updated_at`" + ` bigint,
PRIMARY KEY (` + "`id`" + `)
)`
		return DB.Exec(createSQL).Error
	}
	var cols []struct {
		Name string `gorm:"column:name"`
	}
	if err := DB.Raw("PRAGMA table_info(`" + tableName + "`)").Scan(&cols).Error; err != nil {
		return err
	}
	existing := make(map[string]struct{}, len(cols))
	for _, c := range cols {
		existing[c.Name] = struct{}{}
	}
	required := []sqliteColumnDef{
		{Name: "title", DDL: "`title` varchar(128) NOT NULL"},
		{Name: "subtitle", DDL: "`subtitle` varchar(255) DEFAULT ''"},
		{Name: "price_amount", DDL: "`price_amount` decimal(10,6) NOT NULL"},
		{Name: "currency", DDL: "`currency` varchar(8) NOT NULL DEFAULT 'USD'"},
		{Name: "duration_unit", DDL: "`duration_unit` varchar(16) NOT NULL DEFAULT 'month'"},
		{Name: "duration_value", DDL: "`duration_value` integer NOT NULL DEFAULT 1"},
		{Name: "custom_seconds", DDL: "`custom_seconds` bigint NOT NULL DEFAULT 0"},
		{Name: "enabled", DDL: "`enabled` numeric DEFAULT 1"},
		{Name: "sort_order", DDL: "`sort_order` integer DEFAULT 0"},
		{Name: "discount_description", DDL: "`discount_description` varchar(64) DEFAULT ''"},
		{Name: "stripe_price_id", DDL: "`stripe_price_id` varchar(128) DEFAULT ''"},
		{Name: "creem_product_id", DDL: "`creem_product_id` varchar(128) DEFAULT ''"},
		{Name: "waffo_pancake_product_id", DDL: "`waffo_pancake_product_id` varchar(128) DEFAULT ''"},
		{Name: "max_purchase_per_user", DDL: "`max_purchase_per_user` integer DEFAULT 0"},
		{Name: "upgrade_group", DDL: "`upgrade_group` varchar(64) DEFAULT ''"},
		{Name: "token_group", DDL: "`token_group` varchar(64) DEFAULT 'auto'"},
		{Name: "total_amount", DDL: "`total_amount` bigint NOT NULL DEFAULT 0"},
		{Name: "quota_reset_amount", DDL: "`quota_reset_amount` bigint NOT NULL DEFAULT 0"},
		{Name: "model_limits_enabled", DDL: "`model_limits_enabled` numeric DEFAULT 0"},
		{Name: "model_limits", DDL: "`model_limits` text"},
		{Name: "quota_reset_period", DDL: "`quota_reset_period` varchar(16) DEFAULT 'never'"},
		{Name: "quota_reset_custom_seconds", DDL: "`quota_reset_custom_seconds` bigint DEFAULT 0"},
		{Name: "created_at", DDL: "`created_at` bigint"},
		{Name: "updated_at", DDL: "`updated_at` bigint"},
	}
	for _, col := range required {
		if _, ok := existing[col.Name]; ok {
			continue
		}
		if err := DB.Exec("ALTER TABLE `" + tableName + "` ADD COLUMN " + col.DDL).Error; err != nil {
			return err
		}
	}
	return nil
}

// migrateTokenModelLimitsToText migrates model_limits column from varchar(1024) to text
// This is safe to run multiple times - it checks the column type first
func migrateTokenModelLimitsToText() error {
	// SQLite uses type affinity, so TEXT and VARCHAR are effectively the same — no migration needed
	if common.UsingSQLite {
		return nil
	}

	tableName := "tokens"
	columnName := "model_limits"

	if !DB.Migrator().HasTable(tableName) {
		return nil
	}

	if !DB.Migrator().HasColumn(&Token{}, columnName) {
		return nil
	}

	var alterSQL string
	if common.UsingPostgreSQL {
		var dataType string
		if err := DB.Raw(`SELECT data_type FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?`,
			tableName, columnName).Scan(&dataType).Error; err != nil {
			common.SysLog(fmt.Sprintf("Warning: failed to query metadata for %s.%s: %v", tableName, columnName, err))
		} else if dataType == "text" {
			return nil
		}
		alterSQL = fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s TYPE text`, tableName, columnName)
	} else if common.UsingMySQL {
		var columnType string
		if err := DB.Raw(`SELECT COLUMN_TYPE FROM information_schema.columns
				WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
			tableName, columnName).Scan(&columnType).Error; err != nil {
			common.SysLog(fmt.Sprintf("Warning: failed to query metadata for %s.%s: %v", tableName, columnName, err))
		} else if strings.ToLower(columnType) == "text" {
			return nil
		}
		alterSQL = fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s text", tableName, columnName)
	} else {
		return nil
	}

	if alterSQL != "" {
		if err := DB.Exec(alterSQL).Error; err != nil {
			return fmt.Errorf("failed to migrate %s.%s to text: %w", tableName, columnName, err)
		}
		common.SysLog(fmt.Sprintf("Successfully migrated %s.%s to text", tableName, columnName))
	}
	return nil
}

// migrateCreditQuotaStorageToBigint widens only the persisted values that can
// receive a credit grant. SQLite INTEGER already stores signed 64-bit values,
// while MySQL/PostgreSQL need an explicit, idempotent type migration.
func migrateCreditQuotaStorageToBigint() error {
	if DB == nil || common.UsingSQLite {
		return nil
	}

	tables := []struct {
		name    string
		model   interface{}
		columns []string
	}{
		{
			name:    "users",
			model:   &User{},
			columns: []string{"quota", "credit_quota"},
		},
		{
			name:  "credit_quota_records",
			model: &CreditQuotaRecord{},
			columns: []string{
				"amount",
				"credit_before",
				"credit_after",
				"balance_before",
				"balance_after",
			},
		},
	}

	for _, table := range tables {
		if !DB.Migrator().HasTable(table.model) {
			continue
		}
		for _, columnName := range table.columns {
			if !DB.Migrator().HasColumn(table.model, columnName) {
				continue
			}

			var alterSQL string
			switch {
			case common.UsingPostgreSQL:
				var dataType string
				if err := DB.Raw(`SELECT data_type FROM information_schema.columns
					WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?`,
					table.name, columnName).Scan(&dataType).Error; err != nil {
					return fmt.Errorf("failed to inspect %s.%s type: %w", table.name, columnName, err)
				}
				if strings.EqualFold(dataType, "bigint") {
					continue
				}
				alterSQL = fmt.Sprintf(
					`ALTER TABLE %s ALTER COLUMN %s TYPE bigint USING %s::bigint`,
					table.name,
					columnName,
					columnName,
				)
			case common.UsingMySQL:
				var columnType string
				if err := DB.Raw(`SELECT COLUMN_TYPE FROM information_schema.columns
					WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
					table.name, columnName).Scan(&columnType).Error; err != nil {
					return fmt.Errorf("failed to inspect %s.%s type: %w", table.name, columnName, err)
				}
				if strings.HasPrefix(strings.ToLower(columnType), "bigint") {
					continue
				}
				alterSQL = fmt.Sprintf(
					"ALTER TABLE %s MODIFY COLUMN %s BIGINT DEFAULT 0",
					table.name,
					columnName,
				)
			default:
				continue
			}

			if err := DB.Exec(alterSQL).Error; err != nil {
				return fmt.Errorf("failed to migrate %s.%s to bigint: %w", table.name, columnName, err)
			}
			common.SysLog(fmt.Sprintf("Successfully migrated %s.%s to bigint", table.name, columnName))
		}
	}
	return nil
}

// migrateSubscriptionPlanPriceAmount migrates price_amount column from float/double to decimal(10,6)
// This is safe to run multiple times - it checks the column type first
func migrateSubscriptionPlanPriceAmount() {
	// SQLite doesn't support ALTER COLUMN, and its type affinity handles this automatically
	// Skip early to avoid GORM parsing the existing table DDL which may cause issues
	if common.UsingSQLite {
		return
	}

	tableName := "subscription_plans"
	columnName := "price_amount"

	// Check if table exists first
	if !DB.Migrator().HasTable(tableName) {
		return
	}

	// Check if column exists
	if !DB.Migrator().HasColumn(&SubscriptionPlan{}, columnName) {
		return
	}

	var alterSQL string
	if common.UsingPostgreSQL {
		// PostgreSQL: Check if already decimal/numeric
		var dataType string
		if err := DB.Raw(`SELECT data_type FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = ? AND column_name = ?`,
			tableName, columnName).Scan(&dataType).Error; err != nil {
			common.SysLog(fmt.Sprintf("Warning: failed to query metadata for %s.%s: %v", tableName, columnName, err))
		} else if dataType == "numeric" {
			return // Already decimal/numeric
		}
		alterSQL = fmt.Sprintf(`ALTER TABLE %s ALTER COLUMN %s TYPE decimal(10,6) USING %s::decimal(10,6)`,
			tableName, columnName, columnName)
	} else if common.UsingMySQL {
		// MySQL: Check if already decimal
		var columnType string
		if err := DB.Raw(`SELECT COLUMN_TYPE FROM information_schema.columns
				WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
			tableName, columnName).Scan(&columnType).Error; err != nil {
			common.SysLog(fmt.Sprintf("Warning: failed to query metadata for %s.%s: %v", tableName, columnName, err))
		} else if strings.HasPrefix(strings.ToLower(columnType), "decimal") {
			return // Already decimal
		}
		alterSQL = fmt.Sprintf("ALTER TABLE %s MODIFY COLUMN %s decimal(10,6) NOT NULL DEFAULT 0",
			tableName, columnName)
	} else {
		return
	}

	if alterSQL != "" {
		if err := DB.Exec(alterSQL).Error; err != nil {
			common.SysLog(fmt.Sprintf("Warning: failed to migrate %s.%s to decimal: %v", tableName, columnName, err))
		} else {
			common.SysLog(fmt.Sprintf("Successfully migrated %s.%s to decimal(10,6)", tableName, columnName))
		}
	}
}

func closeDB(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	err = sqlDB.Close()
	return err
}

func CloseDB() error {
	if LOG_DB != DB {
		err := closeDB(LOG_DB)
		if err != nil {
			return err
		}
	}
	return closeDB(DB)
}

// checkMySQLChineseSupport ensures the MySQL connection and current schema
// default charset/collation can store Chinese characters. It allows common
// Chinese-capable charsets (utf8mb4, utf8, gbk, big5, gb18030) and panics otherwise.
func checkMySQLChineseSupport(db *gorm.DB) error {
	// 仅检测：当前库默认字符集/排序规则 + 各表的排序规则（隐含字符集）

	// Read current schema defaults
	var schemaCharset, schemaCollation string
	err := db.Raw("SELECT DEFAULT_CHARACTER_SET_NAME, DEFAULT_COLLATION_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = DATABASE()").Row().Scan(&schemaCharset, &schemaCollation)
	if err != nil {
		return fmt.Errorf("读取当前库默认字符集/排序规则失败 / Failed to read schema default charset/collation: %v", err)
	}

	toLower := func(s string) string { return strings.ToLower(s) }
	// Allowed charsets that can store Chinese text
	allowedCharsets := map[string]string{
		"utf8mb4": "utf8mb4_",
		"utf8":    "utf8_",
		"gbk":     "gbk_",
		"big5":    "big5_",
		"gb18030": "gb18030_",
	}
	isChineseCapable := func(cs, cl string) bool {
		csLower := toLower(cs)
		clLower := toLower(cl)
		if prefix, ok := allowedCharsets[csLower]; ok {
			if clLower == "" {
				return true
			}
			return strings.HasPrefix(clLower, prefix)
		}
		// 如果仅提供了排序规则，尝试按排序规则前缀判断
		for _, prefix := range allowedCharsets {
			if strings.HasPrefix(clLower, prefix) {
				return true
			}
		}
		return false
	}

	// 1) 当前库默认值必须支持中文
	if !isChineseCapable(schemaCharset, schemaCollation) {
		return fmt.Errorf("当前库默认字符集/排序规则不支持中文：schema(%s/%s)。请将库设置为 utf8mb4/utf8/gbk/big5/gb18030 / Schema default charset/collation is not Chinese-capable: schema(%s/%s). Please set to utf8mb4/utf8/gbk/big5/gb18030",
			schemaCharset, schemaCollation, schemaCharset, schemaCollation)
	}

	// 2) 所有物理表的排序规则（隐含字符集）必须支持中文
	type tableInfo struct {
		Name      string
		Collation *string
	}
	var tables []tableInfo
	if err := db.Raw("SELECT TABLE_NAME, TABLE_COLLATION FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE'").Scan(&tables).Error; err != nil {
		return fmt.Errorf("读取表排序规则失败 / Failed to read table collations: %v", err)
	}

	var badTables []string
	for _, t := range tables {
		// NULL 或空表示继承库默认设置，已在上面校验库默认，视为通过
		if t.Collation == nil || *t.Collation == "" {
			continue
		}
		cl := *t.Collation
		// 仅凭排序规则判断是否中文可用
		ok := false
		lower := strings.ToLower(cl)
		for _, prefix := range allowedCharsets {
			if strings.HasPrefix(lower, prefix) {
				ok = true
				break
			}
		}
		if !ok {
			badTables = append(badTables, fmt.Sprintf("%s(%s)", t.Name, cl))
		}
	}

	if len(badTables) > 0 {
		// 限制输出数量以避免日志过长
		maxShow := 20
		shown := badTables
		if len(shown) > maxShow {
			shown = shown[:maxShow]
		}
		return fmt.Errorf(
			"存在不支持中文的表，请修复其排序规则/字符集。示例（最多展示 %d 项）：%v / Found tables not Chinese-capable. Please fix their collation/charset. Examples (showing up to %d): %v",
			maxShow, shown, maxShow, shown,
		)
	}
	return nil
}

var (
	lastPingTime time.Time
	pingMutex    sync.Mutex
)

func PingDB() error {
	pingMutex.Lock()
	defer pingMutex.Unlock()

	if time.Since(lastPingTime) < time.Second*10 {
		return nil
	}

	sqlDB, err := DB.DB()
	if err != nil {
		log.Printf("Error getting sql.DB from GORM: %v", err)
		return err
	}

	err = sqlDB.Ping()
	if err != nil {
		log.Printf("Error pinging DB: %v", err)
		return err
	}

	lastPingTime = time.Now()
	common.SysLog("Database pinged successfully")
	return nil
}
