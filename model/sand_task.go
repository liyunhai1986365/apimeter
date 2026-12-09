package model

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/tidwall/sjson"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var ErrAmbiguousVideoTask = errors.New("ambiguous video task ID")

const sandReceiptResource = "generation_receipt"

// SandAccountScope is independent of endpoint and safe to use as a receipt key.
// Set one account_id across credentials that share the provider's namespace.
func SandAccountScope(accountID, credential string) string {
	value := "key:" + credential
	if id := strings.TrimSpace(accountID); id != "" {
		value = "account:" + id
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

func SandChannelAccount(protocol *dto.ChannelProtocolSettings, credential string) string {
	var id string
	if protocol != nil && protocol.Sand != nil {
		id = protocol.Sand.AccountID
	}
	return SandAccountScope(id, credential)
}

// SandReadSettings selects the saved protocol while retaining the channel transport.
func (t *Task) SandReadSettings(ch *Channel) dto.ChannelSettings {
	settings := ch.GetSetting()
	if t.PrivateData.SandQueryPath != "" && relaycommon.IsSandVideoProfile(t.PrivateData.MagiProfileID) {
		settings.Protocol = &dto.ChannelProtocolSettings{ProfileID: t.PrivateData.MagiProfileID}
	}
	return settings
}

// Numeric Sand error receipts are public IDs as well as provider aliases.
// Released rows may have only the provider alias in private_data.
func GetNumericVideoTask(userID, tokenID int, id string, native bool) (*Task, bool, error) {
	upstream, official, err := taskPrivateIDExpressions()
	if err != nil {
		return nil, false, err
	}
	profile := strings.ReplaceAll(upstream, "upstream_task_id", "magi_profile_id")
	param := "?"
	if DB.Dialector.Name() == "mysql" {
		param = "BINARY ?"
	}
	direct := "task_id = " + param
	args := []any{id}
	if native {
		direct += " OR (COALESCE((" + profile + "), '') <> ? AND ((" + upstream + ") = " + param + " OR (" + official + ") = " + param + "))"
		args = append(args, relaycommon.XinglangMagiProfileID, id, id)
	}
	valid := direct + " OR ((" + profile + ") = ? AND COALESCE(NULLIF((" + upstream + "), ''),task_id) = " + param + ")"
	args = append(args, relaycommon.OfficialMagiProfileID, id)
	query := DB.Model(&Task{}).Where("user_id = ?", userID).Where(valid, args...)
	if tokenID > 0 {
		oldOwner := strings.ReplaceAll(upstream, "upstream_task_id", "token_id")
		textType := "TEXT"
		if DB.Dialector.Name() == "mysql" {
			textType = "CHAR"
		}
		query = query.Where("COALESCE(("+profile+"), '') <> ? OR token_id = ? OR (COALESCE(token_id,0) = 0 AND CAST(("+oldOwner+") AS "+textType+") = ?)", relaycommon.OfficialMagiProfileID, tokenID, strconv.Itoa(tokenID))
	}
	var rows []Task
	if err := query.Limit(2).Find(&rows).Error; err != nil {
		return nil, false, err
	}
	switch len(rows) {
	case 0:
		return nil, false, nil
	case 1:
		return &rows[0], true, nil
	default:
		return nil, false, ErrAmbiguousVideoTask
	}
}

// InsertSandTask serializes only matching upstream receipts. The receipt and
// the task commit together, including when two gateway instances receive it.
func InsertSandTask(task *Task) (existing *Task, err error) {
	return InsertSubmittedTask(task, nil)
}

// InsertSubmittedTask commits the receipt and its accounting work with the new task.
// A duplicate owns neither the new request's reservation nor a second charge.
func InsertSubmittedTask(task *Task, account func(*gorm.DB) error) (existing *Task, err error) {
	hydrateTaskTokenFields(task)
	if err := task.prepareImageRetention(common.GetTimestamp(), false); err != nil {
		return nil, err
	}
	create := func(tx *gorm.DB) error {
		if err := tx.Create(task).Error; err != nil {
			return err
		}
		if account != nil {
			return account(tx)
		}
		return nil
	}
	if task.PrivateData.SandBatch != nil {
		return insertSandBatchTask(task, create)
	}
	if !relaycommon.IsSandVideoProfile(task.PrivateData.MagiProfileID) {
		return nil, DB.Transaction(create)
	}
	base := sandReceiptBaseURL(task.PrivateData.SandBaseURL)
	receipt := task.GetUpstreamTaskID()
	scope := sandReceiptScope(task.ChannelId, base, task.PrivateData.Key, receipt)
	if task.PrivateData.SandAccount != "" {
		scope.ProfileID = task.PrivateData.MagiProfileID
		scope.StateKey = "account:" + task.PrivateData.SandAccount
	}
	err = DB.Transaction(func(tx *gorm.DB) error {
		row, err := lockSandReceipt(tx, scope)
		if err != nil {
			return err
		}
		if row.StateValue != "" {
			pk, err := strconv.ParseInt(row.StateValue, 10, 64)
			if err != nil {
				return err
			}
			var owner Task
			if err := tx.First(&owner, pk).Error; err != nil {
				return err
			}
			if owner.PrivateData.MagiProfileID != scope.ProfileID || owner.GetUpstreamTaskID() != receipt {
				return errors.New("SandAI receipt registration does not match the saved task")
			}
			if owner.PrivateData.SandAccount != "" {
				if task.PrivateData.SandAccount != owner.PrivateData.SandAccount {
					return errors.New("Sand receipt account mismatch")
				}
			} else if owner.PrivateData.Key != task.PrivateData.Key || (task.PrivateData.SandAccount == "" && owner.PrivateData.SandBaseURL != "" && sandReceiptBaseURL(owner.PrivateData.SandBaseURL) != base) {
				return errors.New("Sand receipt account mismatch")
			}
			if row.Status == ConfigurableResourceStateStatusInvalid {
				return ErrAmbiguousVideoTask
			}
			existing = &owner
			return nil
		}
		// A released gateway may have saved only the task. Resolve its original
		// receipt under the same account lock before accepting a new owner.
		historical, err := historicalSandOwner(tx, task, base, receipt)
		if err != nil {
			return err
		}
		if historical != nil {
			existing = historical
			return tx.Model(row).Update("state_value", strconv.FormatInt(existing.ID, 10)).Error
		}
		if err := create(tx); err != nil {
			return err
		}
		return tx.Model(row).Update("state_value", strconv.FormatInt(task.ID, 10)).Error
	})
	return existing, err
}

func historicalSandOwner(tx *gorm.DB, task *Task, base, receipt string) (*Task, error) {
	upstream, _, err := taskPrivateIDExpressions()
	if err != nil {
		return nil, err
	}
	profile := strings.ReplaceAll(upstream, "upstream_task_id", "magi_profile_id")
	param := "?"
	if tx.Dialector.Name() == "mysql" {
		param = "BINARY ?"
	}
	var matches []Task
	if err := tx.Where("("+profile+") = ? AND COALESCE(NULLIF(("+upstream+"), ''), task_id) = "+param, task.PrivateData.MagiProfileID, receipt).Find(&matches).Error; err != nil {
		return nil, err
	}
	var owner *Task
	for i := range matches {
		saved := &matches[i]
		if saved.GetUpstreamTaskID() != receipt {
			continue
		}
		if saved.PrivateData.SandAccount != "" {
			if saved.PrivateData.SandAccount != task.PrivateData.SandAccount {
				continue
			}
			if owner != nil {
				return nil, ErrAmbiguousVideoTask
			}
			owner = saved
			continue
		}
		if saved.PrivateData.Key != task.PrivateData.Key {
			continue
		}
		endpoint := sandReceiptBaseURL(saved.VideoBaseURL(""))
		if endpoint == "" && saved.ChannelId != task.ChannelId {
			// The historical account cannot be identified after an endpoint change.
			return nil, ErrAmbiguousVideoTask
		}
		if endpoint != "" && endpoint != base && !(task.PrivateData.SandAccount != "" && saved.ChannelId == task.ChannelId) {
			continue
		}
		if owner != nil {
			return nil, ErrAmbiguousVideoTask
		}
		owner = saved
	}
	return owner, nil
}

func sandReceiptScope(channelID int, base, credential, id string) ConfigurableResourceState {
	account := "url:" + base
	if base == "" {
		account = "channel:" + strconv.Itoa(channelID)
	}
	// The index prefix is the receipt digest, including for accounts where
	// the historical endpoint is unknown. The last column separates accounts.
	return ConfigurableResourceState{
		ProfileID: relaycommon.OfficialMagiProfileID, ResourceID: sandReceiptResource,
		PreRequestID: fmt.Sprintf("%x", sha256.Sum256([]byte(id))),
		StateKey:     fmt.Sprintf("%x", sha256.Sum256([]byte(account+"\x00"+credential))),
	}
}

// BackfillSandTaskReceipts runs after old submitters have been drained and before
// the upgraded gateway accepts traffic. The cursor and its receipt registrations
// commit as one batch. A later upgrade after a rollback picks up newer legacy rows.
func BackfillSandTaskReceipts() error {
	const batchSize = 256
	progress := ConfigurableResourceState{ProfileID: relaycommon.OfficialMagiProfileID, ResourceID: "receipt_backfill", PreRequestID: "v1", StateKey: "cursor"}
	upstream, _, err := taskPrivateIDExpressions()
	if err != nil {
		return err
	}
	profile := strings.ReplaceAll(upstream, "upstream_task_id", "magi_profile_id")
	var opts *sql.TxOptions
	if DB.Dialector.Name() == "mysql" {
		opts = &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	}
	for {
		done := false
		err := DB.Transaction(func(tx *gorm.DB) error {
			checkpoint, err := lockSandReceipt(tx, progress)
			if err != nil {
				return err
			}
			var after int64
			if checkpoint.StateValue != "" {
				after, err = strconv.ParseInt(checkpoint.StateValue, 10, 64)
				if err != nil {
					return err
				}
			}
			// First bound the batch using the primary key, without locking task rows.
			var ids []int64
			if err := tx.Model(&Task{}).Where("id > ?", after).Order("id").Limit(batchSize).Pluck("id", &ids).Error; err != nil {
				return err
			}
			if len(ids) == 0 {
				// The final visible ID can be lower than an uncommitted insert.
				if err := lockForShare(tx).Model(&Task{}).Where("id > ?", after).Order("id").Limit(1).Pluck("id", &ids).Error; err != nil {
					return err
				}
				if len(ids) == 0 {
					done = true
					return nil
				}
			}
			// MySQL can allocate IDs before they commit. Locking the matching
			// receipts in the whole range also catches late smaller IDs.
			last := ids[len(ids)-1]
			var tasks []Task
			if err := lockForShare(tx).Select("id", "task_id", "channel_id", "private_data").
				Where("id > ? AND id <= ? AND ("+profile+") = ?", after, last, relaycommon.OfficialMagiProfileID).
				Order("id").Find(&tasks).Error; err != nil {
				return err
			}
			endpoints := make(map[int]string)
			missingSnapshots := make(map[string][]int64)
			for i := range tasks {
				t := &tasks[i]
				base := sandReceiptBaseURL(t.PrivateData.SandBaseURL)
				if base == "" {
					var found bool
					if base, found = endpoints[t.ChannelId]; !found {
						var ch Channel
						err := tx.Select("id", "type", "base_url").First(&ch, t.ChannelId).Error
						if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
							return err
						}
						base = sandReceiptBaseURL(ch.GetBaseURL())
						endpoints[t.ChannelId] = base
					}
					if base != "" {
						missingSnapshots[base] = append(missingSnapshots[base], t.ID)
					}
				}
				if err := registerHistoricalSandTask(tx, t, base); err != nil {
					return err
				}
			}
			// Polling must use the same endpoint that identified the receipt.
			// Patch only this JSON path to preserve other historical metadata.
			for base, ids := range missingSnapshots {
				patch := "JSON_SET(private_data, '$.sand_base_url', ?)"
				switch tx.Dialector.Name() {
				case "postgres":
					patch = "jsonb_set(private_data::jsonb, '{sand_base_url}', to_jsonb(CAST(? AS text)))::json"
				case "sqlite":
					patch = "json_set(CAST(private_data AS TEXT), '$.sand_base_url', ?)"
				}
				if err := tx.Model(&Task{}).Where("id IN ?", ids).UpdateColumn("private_data", gorm.Expr(patch, base)).Error; err != nil {
					return err
				}
			}
			return tx.Model(checkpoint).Update("state_value", strconv.FormatInt(last, 10)).Error
		}, opts)
		if err != nil || done {
			return err
		}
	}
}

func registerHistoricalSandTask(tx *gorm.DB, task *Task, base string) error {
	scope := sandReceiptScope(task.ChannelId, base, task.PrivateData.Key, task.GetUpstreamTaskID())
	row, err := lockSandReceipt(tx, scope)
	if err != nil {
		return err
	}
	value := strconv.FormatInt(task.ID, 10)
	switch row.StateValue {
	case value:
		return nil
	case "":
		return tx.Model(row).Update("state_value", value).Error
	}
	// Keep every historical owner discoverable by the receipt prefix. A new
	// submission for this account must never choose between duplicate owners.
	if err := tx.Model(row).Update("status", ConfigurableResourceStateStatusInvalid).Error; err != nil {
		return err
	}
	scope.StateKey += ":" + value
	scope.StateValue = value
	scope.Status = ConfigurableResourceStateStatusInvalid
	return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&scope).Error
}

func sandReceiptRows(tx *gorm.DB, scope ConfigurableResourceState) *gorm.DB {
	// GORM omits zero-valued fields in struct predicates.
	return tx.Where(&scope).Where("channel_id = ? AND user_id = 0 AND token_id = 0", scope.ChannelID)
}

func lockSandReceipt(tx *gorm.DB, scope ConfigurableResourceState) (*ConfigurableResourceState, error) {
	row := scope
	row.Status = ConfigurableResourceStateStatusActive
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
		return nil, err
	}
	var locked ConfigurableResourceState
	err := sandReceiptRows(lockForUpdate(tx), scope).Take(&locked).Error
	return &locked, err
}

func sandReceiptBaseURL(raw string) string {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return base
	}
	u.Host = strings.ToLower(u.Host)
	switch u.Scheme {
	case "https":
		u.Host = strings.TrimSuffix(u.Host, ":443")
	case "http":
		u.Host = strings.TrimSuffix(u.Host, ":80")
	}
	return u.String()
}

// MigrateSandVideoRead preserves private fields understood by newer writers.
// A poll or another migration racing the probe must finish before a retry.
func MigrateSandVideoRead(t *Task, baseURL, path string) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var raw string
		if err := lockForUpdate(tx).Model(&Task{}).Where("id = ? AND image_base64_version = ?", t.ID, t.ImageBase64Version).Select("private_data").Take(&raw).Error; err != nil {
			return err
		}
		var err error
		for k, v := range map[string]string{"sand_base_url": baseURL, "sand_query_path": path} {
			raw, err = sjson.Set(raw, k, v)
			if err != nil {
				return err
			}
		}
		res := tx.Model(&Task{}).Where("id = ? AND image_base64_version = ?", t.ID, t.ImageBase64Version).UpdateColumns(map[string]any{"private_data": raw, "image_base64_version": gorm.Expr("image_base64_version + 1")})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return errors.New("task changed during migration")
		}
		return nil
	})
}
