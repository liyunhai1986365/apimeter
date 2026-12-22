package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Recovery work uses the existing system_tasks schema. Its unique task_id
// identifies one gateway request. active_key stays NULL, so unrelated requests
// never contend for the system scheduler's per-type lease.
const (
	SystemTaskTypeSubmissionRecovery = "submission_recovery"
	systemTaskTypeSubmissionPayload  = "submission_payload"
	submissionPayloadSize            = 60 * 1024 // MySQL 5.7 TEXT holds 65,535 bytes
)

// Use explicit timestamps: created_at is the last lease touch, updated_at is
// the next eligible retry (including zero). The original debit time stays in
// the snapshot and survives top-ups and renewals.
type submissionRow struct {
	ID        int64 `gorm:"primaryKey"`
	TaskID    string
	Type      string
	Status    string
	LockedBy  string
	Payload   string
	State     string
	Result    string
	CreatedAt int64 `gorm:"autoCreateTime:false"`
	UpdatedAt int64 `gorm:"autoUpdateTime:false"`
}

func (submissionRow) TableName() string { return "system_tasks" }

func submissionTaskID(requestID string) string {
	sum := sha256.Sum256([]byte("submission\x00" + requestID))
	return hex.EncodeToString(sum[:])
}

func submissionRows(tx *gorm.DB) *gorm.DB {
	return tx.Session(&gorm.Session{}).Model(&SystemTask{}).Where("type = ?", SystemTaskTypeSubmissionRecovery)
}

// Large provider snapshots can exceed a single MySQL TEXT. Extra rows share
// the transaction and are read only when needed. Their keys use the parent
// row's digest so case-insensitive collations cannot combine two requests.
func submissionChunks(data string) []string {
	var chunks []string
	for len(data) > submissionPayloadSize {
		end := submissionPayloadSize
		for !utf8.RuneStart(data[end]) {
			end--
		}
		chunks = append(chunks, data[:end])
		data = data[end:]
	}
	return append(chunks, data)
}

func (issue *TaskSubmissionIssue) row() (submissionRow, []string, error) {
	if issue.RequestID == "" || utf8.RuneCountInString(issue.RequestID) > 128 {
		return submissionRow{}, nil, errors.New("invalid task submission request ID")
	}
	if issue.CreatedAt == 0 {
		issue.CreatedAt = common.GetTimestamp()
	}
	if issue.UpdatedAt == 0 {
		issue.UpdatedAt = issue.CreatedAt
	}
	data, err := common.Marshal(issue)
	if err != nil {
		return submissionRow{}, nil, err
	}
	chunks := submissionChunks(string(data))
	row := submissionRow{TaskID: submissionTaskID(issue.RequestID), Type: SystemTaskTypeSubmissionRecovery,
		LockedBy: issue.RequestID, Status: issue.Status, State: strconv.Itoa(issue.SubscriptionID),
		Payload: chunks[0], Result: strconv.Itoa(len(chunks) - 1), CreatedAt: issue.UpdatedAt, UpdatedAt: issue.NextRetryAt}
	return row, chunks[1:], nil
}

func writeSubmissionChunks(tx *gorm.DB, key string, chunks []string) error {
	if len(chunks) == 0 {
		return nil
	}
	rows := make([]submissionRow, len(chunks))
	for i, chunk := range chunks {
		// The index occupies the timestamp column to keep ordering independent
		// of auto-increment allocation for multi-row inserts.
		digest := sha256.Sum256([]byte(fmt.Sprintf("submission-payload\x00%s/%d", key, i)))
		rows[i] = submissionRow{TaskID: hex.EncodeToString(digest[:]), Type: systemTaskTypeSubmissionPayload,
			LockedBy: key, Payload: chunk, CreatedAt: int64(i)}
	}
	return tx.CreateInBatches(&rows, 16).Error
}

// Claim the identity before reading it. Under InnoDB REPEATABLE READ, two
// SELECT FOR UPDATEs on missing keys can take the same gap lock and deadlock
// on insertion, even when the requests have different IDs. The empty status
// exists only inside the creating transaction.
func claimTaskSubmissionTx(tx *gorm.DB, requestID string) (*TaskSubmissionIssue, error) {
	if requestID == "" || utf8.RuneCountInString(requestID) > 128 {
		return nil, errors.New("invalid task submission request ID")
	}
	row := submissionRow{TaskID: submissionTaskID(requestID), LockedBy: requestID,
		Type: SystemTaskTypeSubmissionRecovery, Payload: "{}", Result: "0"}
	if err := tx.Clauses(clause.OnConflict{Columns: []clause.Column{{Name: "task_id"}}, DoNothing: true}).Create(&row).Error; err != nil {
		return nil, err
	}
	return GetTaskSubmission(lockForUpdate(tx), requestID)
}

// CreateTaskSubmissionTx inserts a new receipt. A duplicate request cannot
// acquire funds a second time. Callers enclose this and balance changes in tx.
func CreateTaskSubmissionTx(tx *gorm.DB, issue *TaskSubmissionIssue) error {
	row, chunks, err := issue.row()
	if err != nil {
		return err
	}
	result := tx.Create(&row)
	if result.Error != nil {
		return result.Error
	}
	issue.ID = row.ID
	issue.overflow = len(chunks)
	return writeSubmissionChunks(tx, row.TaskID, chunks)
}

func ReadTaskSubmissionRow(tx *gorm.DB, row *SystemTask) (*TaskSubmissionIssue, error) {
	if row.Type != SystemTaskTypeSubmissionRecovery || row.TaskID != submissionTaskID(row.LockedBy) {
		return nil, errors.New("invalid task submission receipt")
	}
	count, err := strconv.Atoi(row.Result)
	if err != nil || count < 0 {
		return nil, errors.New("invalid task submission payload count")
	}
	data := row.Payload
	if count > 0 {
		var rest []string
		if err := tx.Session(&gorm.Session{}).Model(&SystemTask{}).Where("type = ? AND locked_by = ?", systemTaskTypeSubmissionPayload, row.TaskID).
			Order("created_at").Pluck("payload", &rest).Error; err != nil {
			return nil, err
		}
		if len(rest) != count {
			return nil, errors.New("incomplete task submission payload")
		}
		data += strings.Join(rest, "")
	}
	var issue TaskSubmissionIssue
	if err := common.UnmarshalJsonStr(data, &issue); err != nil {
		return nil, err
	}
	issue.ID, issue.RequestID, issue.Status = row.ID, row.LockedBy, string(row.Status)
	issue.NextRetryAt, issue.UpdatedAt, issue.overflow = row.UpdatedAt, row.CreatedAt, count
	return &issue, nil
}

func GetTaskSubmission(tx *gorm.DB, requestID string) (*TaskSubmissionIssue, error) {
	var row SystemTask
	if err := submissionRows(tx).Where("task_id = ?", submissionTaskID(requestID)).Take(&row).Error; err != nil {
		return nil, err
	}
	if row.LockedBy != requestID {
		return nil, errors.New("task submission request identity mismatch")
	}
	return ReadTaskSubmissionRow(tx, &row)
}

func removeSubmissionChunks(tx *gorm.DB, key string) error {
	return tx.Where("type = ? AND locked_by = ?", systemTaskTypeSubmissionPayload, key).Delete(&SystemTask{}).Error
}

// SaveTaskSubmissionTx writes an already locked receipt back under the same
// transaction. Small receipts have no secondary rows to read or clean up.
func SaveTaskSubmissionTx(tx *gorm.DB, issue *TaskSubmissionIssue) error {
	row, chunks, err := issue.row()
	if err != nil {
		return err
	}
	if issue.overflow > 0 {
		if err := removeSubmissionChunks(tx, row.TaskID); err != nil {
			return err
		}
	}
	err = submissionRows(tx).Where("id = ? AND task_id = ?", issue.ID, row.TaskID).UpdateColumns(map[string]any{
		"status": row.Status, "state": row.State, "payload": row.Payload, "result": row.Result,
		"created_at": row.CreatedAt, "updated_at": row.UpdatedAt,
	}).Error
	if err != nil {
		return err
	}
	issue.overflow = len(chunks)
	return writeSubmissionChunks(tx, row.TaskID, chunks)
}

func deleteTaskSubmissionTx(tx *gorm.DB, issue *TaskSubmissionIssue) error {
	if issue.overflow > 0 {
		if err := removeSubmissionChunks(tx, submissionTaskID(issue.RequestID)); err != nil {
			return err
		}
	}
	return submissionRows(tx).Where("id = ?", issue.ID).Delete(&SystemTask{}).Error
}

func pendingSubscriptionRecoveries(tx *gorm.DB) *gorm.DB {
	return submissionRows(tx).Where("status IN ? AND state <> '0'", []string{TaskRefundPending, SubscriptionUsagePending, SyncReady, SubscriptionInFlight, SyncReview, RealtimeActive})
}

func pendingRecoverySubscriptionIDs(tx *gorm.DB) *gorm.DB {
	cast := "CAST(state AS BIGINT)"
	if tx.Dialector.Name() == common.DatabaseTypeMySQL {
		cast = "CAST(state AS SIGNED)"
	}
	return pendingSubscriptionRecoveries(tx).Select(cast)
}
