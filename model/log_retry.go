package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const lastConsumeLogIDKey = "last_consume_log_id"

// MarkImageClientCanceled patches a committed image log without overwriting
// pricing or retry metadata written concurrently. Both writers create admin_info.
func MarkImageClientCanceled(c *gin.Context, errorLogID int) error {
	id, logType := c.GetInt(lastConsumeLogIDKey), LogTypeConsume
	if errorLogID > 0 {
		id, logType = errorLogID, LogTypeError
	}
	requestID := c.GetString(common.RequestIdKey)
	if id <= 0 || requestID == "" {
		return nil
	}
	var patch string
	switch LOG_DB.Dialector.Name() {
	case "sqlite":
		patch = "json_set(other, '$.admin_info.client_canceled', json('true'))"
	case "mysql":
		patch = "JSON_SET(other, '$.admin_info.client_canceled', JSON_EXTRACT('true', '$'))"
	case "postgres":
		patch = "jsonb_set(other::jsonb, '{admin_info,client_canceled}', 'true'::jsonb)::text"
	default:
		return fmt.Errorf("unsupported log database %q", LOG_DB.Dialector.Name())
	}
	return LOG_DB.Model(&Log{}).
		Where("id = ? AND type = ? AND request_id = ? AND user_id = ?", id, logType, requestID, common.GetContextKeyInt(c, constant.ContextKeyUserId)).
		UpdateColumn("other", gorm.Expr(patch)).Error
}

// The log database can use a different server/version from the main database.
var pgLogJSONValidation sync.Map // *gorm.DB -> func() bool

func postgresCanValidateLogJSON(db *gorm.DB) bool {
	if cached, ok := pgLogJSONValidation.Load(db); ok {
		return cached.(func() bool)()
	}
	probe, _ := pgLogJSONValidation.LoadOrStore(db, sync.OnceValue(func() bool {
		var supported bool
		return db.Raw("SELECT to_regprocedure('pg_catalog.pg_input_is_valid(text,text)') IS NOT NULL").Scan(&supported).Error == nil && supported
	}))
	return probe.(func() bool)()
}

// Only the latest failed attempt needs a marker when success has no later consumption log.
func MarkRetryErrorRecovered(c *gin.Context, logID int) error {
	if c.GetInt(lastConsumeLogIDKey) > logID && c.GetString(common.RequestIdKey) != "" {
		return nil
	}
	// Relay errors are written with object metadata. Older writers also used NULL, empty text or JSON null.
	const object = "COALESCE(NULLIF(NULLIF(TRIM(other), ''), 'null'), '{}')"
	var patch string
	switch LOG_DB.Dialector.Name() {
	case "sqlite":
		patch = "json_set(" + object + ", '$.retry_recovered', json('true'))"
	case "mysql":
		patch = "JSON_SET(" + object + ", '$.retry_recovered', JSON_EXTRACT('true', '$'))"
	case "postgres":
		patch = "jsonb_set((" + object + ")::jsonb, '{retry_recovered}', 'true'::jsonb)::text"
	default:
		return fmt.Errorf("unsupported log database %q", LOG_DB.Dialector.Name())
	}
	return LOG_DB.Model(&Log{}).Where("id = ? AND type = ?", logID, LogTypeError).
		UpdateColumn("other", gorm.Expr(patch)).Error
}

// Count and paginate after applying the same visibility rules. Newer attempts can be
// outside the requested page, time range or model filter.
func readVisibleLogs(base *gorm.DB, logType int, read func(*gorm.DB) error) error {
	if logType != LogTypeUnknown && logType != LogTypeError {
		return read(base)
	}
	// A violation fee or a Sand error receipt can be billed after the final
	// client error, including on a separate log server after replay.
	var billedFailure string
	switch base.Dialector.Name() {
	case "mysql":
		billedFailure = "CASE WHEN JSON_VALID(newer.other) THEN CAST(JSON_EXTRACT(newer.other, '$.task_submit_error_receipt') AS CHAR) = 'true' OR CAST(JSON_EXTRACT(newer.other, '$.violation_fee') AS CHAR) = 'true' END"
	case "sqlite":
		billedFailure = "CASE WHEN json_valid(newer.other) THEN json_type(newer.other, '$.task_submit_error_receipt') = 'true' OR json_type(newer.other, '$.violation_fee') = 'true' END"
	case "postgres":
		// The gateway writes this marker at the top level as a JSON boolean.
		// Older PostgreSQL cannot safely cast arbitrary legacy log text.
		billedFailure = `newer.other ~ '(^|[,{])[[:space:]]*"(task_submit_error_receipt|violation_fee)"[[:space:]]*:[[:space:]]*true[[:space:]]*[,}]'`
	default:
		return fmt.Errorf("unsupported log database %q", base.Dialector.Name())
	}
	newer := LOG_DB.Table("logs AS newer").Select("1").
		Where("(newer.type = ? OR (newer.type = ? AND ("+billedFailure+") IS NOT TRUE))", LogTypeError, LogTypeConsume).
		Where("newer.request_id = logs.request_id").
		Where("newer.user_id = logs.user_id").
		Where("newer.id > logs.id").
		Limit(1)
	base = base.Where("NOT (logs.type = ? AND logs.request_id <> '' AND EXISTS (?))", LogTypeError, newer).
		Session(&gorm.Session{})

	var recovered string
	switch base.Dialector.Name() {
	case "sqlite":
		recovered = "CASE WHEN json_valid(logs.other) THEN json_type(logs.other, '$.retry_recovered') = 'true' END"
	case "mysql":
		// Comparing the serialized JSON distinguishes true from 1, "true", and [true].
		recovered = "CASE WHEN JSON_VALID(logs.other) THEN CAST(JSON_EXTRACT(logs.other, '$.retry_recovered') AS CHAR) = 'true' END"
	case "postgres":
		if postgresCanValidateLogJSON(LOG_DB) {
			recovered = "CASE WHEN " + pgRetryMarkerCandidate + " AND pg_input_is_valid(logs.other, 'jsonb') THEN logs.other::jsonb -> 'retry_recovered' = 'true'::jsonb END"
		} else {
			recovered = "CASE WHEN " + pgRetryMarkerCandidate + " THEN (logs.other::json -> 'retry_recovered')::text = 'true' END"
		}
	default:
		return fmt.Errorf("unsupported log database %q", base.Dialector.Name())
	}
	err := read(base.Where("logs.type <> ? OR ("+recovered+") IS NOT TRUE", LogTypeError))
	var pgErr interface{ SQLState() string }
	if base.Dialector.Name() != "postgres" || !errors.As(err, &pgErr) ||
		(pgErr.SQLState() != "22P02" && pgErr.SQLState() != "22P05") {
		return err
	}

	return readLegacyPostgresLogs(base, recovered, read)
}

// Escaped JSON keys can also spell retry_recovered.
const pgRetryMarkerCandidate = `(strpos(logs.other, '"retry_recovered"') > 0 OR strpos(logs.other, chr(92) || 'u') > 0)`

// Older PostgreSQL versions have no non-throwing JSON cast. Supply a value for
// malformed or non-convertible documents only. The normal predicate still sees
// log rows inserted or updated between this scan and the page/count query.
func readLegacyPostgresLogs(base *gorm.DB, recovered string, read func(*gorm.DB) error) error {
	rows, err := base.Select("logs.other").Where("logs.type = ? AND "+pgRetryMarkerCandidate, LogTypeError).Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	exceptions := make(map[string]bool)
	for rows.Next() {
		var text string
		if err := rows.Scan(&text); err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if err := common.UnmarshalJsonStr(text, &fields); err != nil {
			exceptions[text] = false
		} else if strings.Contains(text, `\u`) {
			// PostgreSQL can reject Unicode escapes even when the JSON is valid.
			exceptions[text] = string(fields["retry_recovered"]) == "true"
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	values, err := common.Marshal(exceptions)
	if err != nil {
		return err
	}
	return read(base.Where("logs.type <> ? OR COALESCE((?::jsonb ->> logs.other)::boolean, ("+recovered+")) IS NOT TRUE", LogTypeError, string(values)))
}
