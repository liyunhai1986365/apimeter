package model

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/types"
	"gorm.io/gorm"
)

const SandBatchPlatform = "sand_batch"
const SandOfficialBatch = "sand_v2"
const SandXinglangBatch = "xinglang_v1"

type SandBatchRead struct {
	Models     []string `json:"models,omitempty"`
	Profile    string   `json:"profile"`
	Contract   string   `json:"contract"`
	Account    string   `json:"account"`
	BaseURL    string   `json:"base_url"`
	QueryPath  string   `json:"query_path"`
	ResultPath string   `json:"result_path"`
	Proxy      string   `json:"proxy,omitempty"`
}

type SandBatchLine struct {
	ID      string `json:"i"`
	Seconds int    `json:"s"`
	Quota   int    `json:"q"`
}

type SandBatchAttempt struct {
	PublicID  string                      `json:"id"`
	RequestID string                      `json:"request_id"`
	User      int                         `json:"user"`
	Token     int                         `json:"token"`
	Read      SandBatchRead               `json:"read"`
	Channel   int                         `json:"channel"`
	Digest    string                      `json:"digest"`
	CreateURL string                      `json:"create_url"`
	Group     string                      `json:"group"`
	Model     string                      `json:"model"`
	Price     types.PriceData             `json:"price"`
	Agent     *types.AgentBillingSnapshot `json:"agent,omitempty"`
	Key       string                      `json:"key"`
	Lease     int64                       `json:"-"`
}

var ErrSandBatchOwner = errors.New("batch belongs to a different owner")

func sandBatchClaimScope(attempt SandBatchAttempt, key string) ConfigurableResourceState {
	return ConfigurableResourceState{ProfileID: attempt.Read.Profile, ResourceID: "batch_submit", PreRequestID: fmt.Sprintf("%x", sha256.Sum256([]byte(key))), StateKey: attempt.Read.Account}
}

func readSandBatchClaim(row *ConfigurableResourceState, caller SandBatchAttempt) (*SandBatchAttempt, error) {
	var prior SandBatchAttempt
	if err := common.UnmarshalJsonStr(row.Metadata, &prior); err != nil {
		return nil, err
	}
	if prior.User != caller.User || prior.Token != caller.Token {
		return nil, ErrSandBatchOwner
	}
	prior.Lease = row.LastUsedAt
	return &prior, nil
}

func FindSandBatchClaim(ctx context.Context, caller SandBatchAttempt, key string) (*SandBatchAttempt, error) {
	var row ConfigurableResourceState
	err := sandReceiptRows(DB.WithContext(ctx), sandBatchClaimScope(caller, key)).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return readSandBatchClaim(&row, caller)
}

// Expire the replay lease on an uncertain HTTP outcome. A process death leaves
// a bounded lease; only a provider operation with an idempotency key can resume.
func SetSandBatchLease(id string, previous, next int64) (bool, error) {
	q := DB.Model(&ConfigurableResourceState{}).Where("resource_id = ? AND state_value = ?", "batch_submit", id)
	if previous >= 0 {
		q = q.Where("last_used_at = ?", previous)
	}
	result := q.Update("last_used_at", next)
	return result.RowsAffected == 1, result.Error
}

// Claim the account-scoped idempotency key and persist the quote before dispatch.
// Keep each manifest chunk below MySQL 5.7's TEXT limit even with escaped Unicode.
func ClaimSandBatch(ctx context.Context, attempt SandBatchAttempt, key string, lines []SandBatchLine, issue *TaskSubmissionIssue) (existing *SandBatchAttempt, err error) {
	scope := sandBatchClaimScope(attempt, key)
	err = DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		row, err := lockSandReceipt(tx, scope)
		if err != nil {
			return err
		}
		if row.StateValue != "" {
			existing, err = readSandBatchClaim(row, attempt)
			return err
		}
		value, err := common.Marshal(attempt)
		if err != nil {
			return err
		}
		if err = tx.Model(row).Updates(map[string]any{"state_value": attempt.PublicID, "metadata": string(value), "last_used_at": common.GetTimestamp() + 120}).Error; err != nil {
			return err
		}
		// Transfer the reservation and claim together. A crash before this commit
		// leaves only a standard reclaimable reservation, never an orphaned key.
		issue.Status = TaskSubmissionUnconfirmed
		if err = issue.RecordTx(tx); err != nil {
			return err
		}
		for start := 0; start < len(lines); start += 64 {
			block, err := common.Marshal(lines[start:min(start+64, len(lines))])
			if err != nil {
				return err
			}
			chunk := ConfigurableResourceState{ProfileID: "sand_batch", ResourceID: "batch_manifest", PreRequestID: attempt.PublicID, StateKey: strconv.Itoa(start), Status: ConfigurableResourceStateStatusActive, Metadata: string(block)}
			if err = tx.Create(&chunk).Error; err != nil {
				return err
			}
		}
		return nil
	})
	return
}

func RefundRejectedSandBatch(id, requestID string) error {
	err := DB.Transaction(func(tx *gorm.DB) error {
		var issue TaskSubmissionIssue
		if err := lockTaskSubmission(tx, requestID, &issue); err != nil {
			return err
		}
		if issue.Status != TaskSubmissionUnconfirmed {
			return errors.New("unexpected batch reservation state")
		}
		issue.Status = TaskRefundPending
		issue.NextRetryAt = common.GetTimestamp()
		if err := SaveTaskSubmissionTx(tx, &issue); err != nil {
			return err
		}

		if err := tx.Where("resource_id = ? AND state_value = ?", "batch_submit", id).Delete(&ConfigurableResourceState{}).Error; err != nil {
			return err
		}
		return tx.Where("profile_id = ? AND resource_id = ? AND pre_request_id = ?", "sand_batch", "batch_manifest", id).Delete(&ConfigurableResourceState{}).Error
	})
	if err != nil {
		return err
	}
	return RefundTaskSubmission(context.Background(), requestID)
}

func SandBatchManifest(ctx context.Context, id string) (map[string]SandBatchLine, error) {
	var chunks []ConfigurableResourceState
	if err := DB.WithContext(ctx).Select("metadata").Where("profile_id = ? AND resource_id = ? AND pre_request_id = ?", "sand_batch", "batch_manifest", id).Find(&chunks).Error; err != nil {
		return nil, err
	}
	lines := map[string]SandBatchLine{}
	for _, chunk := range chunks {
		var block []SandBatchLine
		if err := common.UnmarshalJsonStr(chunk.Metadata, &block); err != nil {
			return nil, err
		}
		for _, line := range block {
			lines[line.ID] = line
		}
	}
	if len(lines) == 0 {
		return nil, errors.New("missing batch manifest")
	}
	return lines, nil
}

// Receipt ownership and the initial charge must be committed together.
func insertSandBatchTask(task *Task, create func(*gorm.DB) error) (existing *Task, err error) {
	read := task.PrivateData.SandBatch
	scope := ConfigurableResourceState{ProfileID: read.Profile, ResourceID: "batch_receipt", PreRequestID: fmt.Sprintf("%x", sha256.Sum256([]byte(task.PrivateData.UpstreamTaskID))), StateKey: read.Account}
	err = DB.Transaction(func(tx *gorm.DB) error {
		row, err := lockSandReceipt(tx, scope)
		if err != nil {
			return err
		}
		if row.StateValue != "" {
			var prior Task
			if err = tx.Where("id = ?", row.StateValue).First(&prior).Error; err != nil {
				return err
			}
			existing = &prior
			return nil
		}
		if err = create(tx); err != nil {
			return err
		}
		return tx.Model(row).Update("state_value", strconv.FormatInt(task.ID, 10)).Error
	})
	return
}

func MoveSandBatchRead(task *Task, destination SandBatchRead) error {
	return DB.Transaction(func(tx *gorm.DB) error {
		var current Task
		if err := lockForUpdate(tx).First(&current, task.ID).Error; err != nil {
			return err
		}
		if current.PrivateData.SandBatch == nil || !reflect.DeepEqual(current.PrivateData.SandBatch, task.PrivateData.SandBatch) || current.PrivateData.UpstreamTaskID != task.PrivateData.UpstreamTaskID {
			return errors.New("batch route changed during verification")
		}
		current.PrivateData.SandBatch = &destination
		// Advancing the task revision also invalidates concurrently observed terminal updates.
		return tx.Model(&current).Updates(map[string]any{"private_data": current.PrivateData, "image_base64_version": gorm.Expr("image_base64_version + 1")}).Error
	})
}
