package model

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

type RankingQuotaTotal struct {
	ModelName   string `json:"model_name"`
	TotalTokens int64  `json:"total_tokens"`
}

type RankingQuotaBucket struct {
	ModelName string `json:"model_name"`
	Bucket    int64  `json:"bucket"`
	Tokens    int64  `json:"tokens"`
}

type RankingConsumeLogRow struct {
	CreatedAt        int64  `json:"created_at"`
	ModelName        string `json:"model_name"`
	PromptTokens     int    `json:"prompt_tokens"`
	InputTokens      int    `json:"input_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	Other            []byte // Valid only during the visitor call.
}

// WalkRankingConsumeLogs holds one log connection. The visitor must not query
// the database or retain the driver's Other buffer after returning.
func WalkRankingConsumeLogs(ctx context.Context, startTime, endTime int64, visit func(RankingConsumeLogRow)) error {
	query := LOG_DB.WithContext(ctx).Model(&Log{}).
		Select("created_at", "model_name", "prompt_tokens", "input_tokens", "completion_tokens", "other").
		Where("type = ?", LogTypeConsume).
		Where("(input_tokens > 0 OR prompt_tokens > 0 OR completion_tokens > 0)")
	query = applyRankingQuotaTimeRange(query, startTime, endTime)
	rows, err := query.Rows()
	if err != nil {
		return err
	}
	defer rows.Close()
	var created sql.NullInt64
	var name sql.NullString
	var prompt, input, completion sql.Null[int]
	var other sql.RawBytes
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := rows.Scan(&created, &name, &prompt, &input, &completion, &other); err != nil {
			return err
		}
		visit(RankingConsumeLogRow{
			CreatedAt:        created.Int64,
			ModelName:        name.String,
			PromptTokens:     prompt.V,
			InputTokens:      input.V,
			CompletionTokens: completion.V,
			Other:            other,
		})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return ctx.Err()
}

func GetRankingQuotaTotals(startTime int64, endTime int64) ([]RankingQuotaTotal, error) {
	var rows []RankingQuotaTotal
	query := DB.Table("quota_data").
		Select("model_name, sum(token_used) as total_tokens").
		Where("model_name <> ''").
		Group("model_name").
		Having("sum(token_used) > 0").
		Order("total_tokens DESC")
	query = applyRankingQuotaTimeRange(query, startTime, endTime)
	err := query.Find(&rows).Error
	return rows, err
}

func GetRankingQuotaBuckets(startTime int64, endTime int64, bucketSize int64) ([]RankingQuotaBucket, error) {
	if bucketSize <= 0 {
		bucketSize = 3600
	}
	bucketExpr := rankingBucketExpr(bucketSize)
	var rows []RankingQuotaBucket
	query := DB.Table("quota_data").
		Select(fmt.Sprintf("model_name, %s as bucket, sum(token_used) as tokens", bucketExpr)).
		Where("model_name <> ''").
		Group(fmt.Sprintf("model_name, %s", bucketExpr)).
		Having("sum(token_used) > 0").
		Order("bucket ASC")
	query = applyRankingQuotaTimeRange(query, startTime, endTime)
	err := query.Find(&rows).Error
	return rows, err
}

func rankingBucketExpr(bucketSize int64) string {
	if common.UsingMySQL {
		return fmt.Sprintf("FLOOR(created_at / %d) * %d", bucketSize, bucketSize)
	}
	return fmt.Sprintf("(created_at / %d) * %d", bucketSize, bucketSize)
}

func applyRankingQuotaTimeRange(query *gorm.DB, startTime int64, endTime int64) *gorm.DB {
	if startTime > 0 {
		query = query.Where("created_at >= ?", startTime)
	}
	if endTime > 0 {
		query = query.Where("created_at <= ?", endTime)
	}
	return query
}
