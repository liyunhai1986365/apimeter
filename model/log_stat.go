package model

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// LogStatFilter applies to the entire matching ledger, independently of list
// pagination. OwnerUserID and AllowedWorkspaceIDs come from the access scope.
type LogStatFilter struct {
	LogType                        int
	StartTimestamp, EndTimestamp   int64
	ModelName, Username, TokenName string
	Channel                        int
	Group, Workspace               string
	RequestID, UpstreamRequestID   string
	OwnerUserID                    int
	AllowedWorkspaceIDs            []int
}

func SumUsedQuota(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, channel int, group string, workspace string, allowedWorkspaceIds []int) (stat Stat, err error) {
	return (LogStatFilter{
		LogType: logType, StartTimestamp: startTimestamp, EndTimestamp: endTimestamp,
		ModelName: modelName, Username: username, TokenName: tokenName, Channel: channel,
		Group: group, Workspace: workspace, AllowedWorkspaceIDs: allowedWorkspaceIds,
	}).SumUsedQuota(context.Background())
}

func SumUsedQuotaByUser(userId int, logType int, startTimestamp int64, endTimestamp int64, modelName string, tokenName string, channel int, group string, workspace string, allowedWorkspaceIds []int) (stat Stat, err error) {
	return (LogStatFilter{
		LogType: logType, StartTimestamp: startTimestamp, EndTimestamp: endTimestamp,
		ModelName: modelName, OwnerUserID: userId, TokenName: tokenName, Channel: channel,
		Group: group, Workspace: workspace, AllowedWorkspaceIDs: allowedWorkspaceIds,
	}).SumUsedQuota(context.Background())
}

func SumModelProfitStats(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, channel int, group string, workspaceName ...string) (summary ModelProfitStatsSummary, err error) {
	f := LogStatFilter{
		LogType: logType, StartTimestamp: startTimestamp, EndTimestamp: endTimestamp,
		ModelName: modelName, Username: username, TokenName: tokenName, Channel: channel, Group: group,
	}
	if len(workspaceName) > 0 {
		f.Workspace = workspaceName[0]
	}
	return f.SumModelProfitStats(context.Background())
}

func (f LogStatFilter) query(ctx context.Context) (*gorm.DB, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ids, resolved, err := resolveTokenIDsForFiltersContext(ctx, f.OwnerUserID, f.TokenName, f.Workspace, f.AllowedWorkspaceIDs)
	if err != nil {
		return nil, err
	}
	q := applyTokenIDFilter(LOG_DB.WithContext(ctx).Table("logs"), "", ids, resolved)
	if f.OwnerUserID > 0 {
		q = q.Where("user_id = ?", f.OwnerUserID)
	}
	if f.Username != "" {
		q = q.Where("username = ?", f.Username)
	}
	if f.TokenName != "" {
		q = q.Where("token_name = ?", f.TokenName)
	}
	if f.RequestID != "" {
		q = q.Where("request_id = ?", f.RequestID)
	}
	if f.UpstreamRequestID != "" {
		q = q.Where("upstream_request_id = ?", f.UpstreamRequestID)
	}
	if f.StartTimestamp != 0 {
		q = q.Where("created_at >= ?", f.StartTimestamp)
	}
	if f.EndTimestamp != 0 {
		q = q.Where("created_at <= ?", f.EndTimestamp)
	}
	if f.ModelName != "" {
		pattern, err := sanitizeLikePattern(f.ModelName)
		if err != nil {
			return nil, err
		}
		q = q.Where("model_name LIKE ? ESCAPE '!'", pattern)
	}
	if f.Channel != 0 {
		q = q.Where("channel_id = ?", f.Channel)
	}
	if f.Group != "" {
		q = q.Where(CommonLogGroupCol()+" = ?", f.Group)
	}
	// Make this chain reusable. The 60-second window only belongs to RPM/TPM.
	return q.Session(&gorm.Session{}), nil
}

func logStatQueryError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	common.SysError("failed to query log stats: " + err.Error())
	return errors.New("查询统计数据失败")
}

// Read one row at a time. Never issue another query while this cursor is open:
// the log connection pool can be as small as a single connection.
func scanLogStatRows(ctx context.Context, q *gorm.DB, byModel bool, visit func(int, int, string, string)) error {
	var logType int
	var quota sql.Null[int]
	var other, modelName sql.NullString
	columns := "type, quota, other"
	dest := []any{&logType, &quota, &other}
	if byModel {
		columns += ", model_name"
		dest = append(dest, &modelName)
	}
	rows, err := q.Select(columns).Rows()
	if err != nil {
		return logStatQueryError(ctx, err)
	}
	defer rows.Close()
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := rows.Scan(dest...); err != nil {
			return logStatQueryError(ctx, err)
		}
		visit(logType, quota.V, other.String, modelName.String)
	}
	if err := rows.Err(); err != nil {
		return logStatQueryError(ctx, err)
	}
	return ctx.Err()
}

func (f LogStatFilter) SumUsedQuota(ctx context.Context) (Stat, error) {
	var stat Stat
	types := usageStatLogTypes(f.LogType)
	if len(types) == 0 {
		return stat, nil
	}
	q, err := f.query(ctx)
	if err != nil {
		return Stat{}, err
	}
	if f.LogType == LogTypeUnknown || f.LogType == LogTypeConsume {
		err = q.Select(
			"sum(CASE WHEN other LIKE ? AND other LIKE ? THEN 0 ELSE 1 END) rpm, sum(prompt_tokens) + sum(completion_tokens) tpm",
			`%"task_cost_state"%`, `%"actual_quota"%`,
		).Where("type = ? AND created_at >= ?", LogTypeConsume, time.Now().Add(-60*time.Second).Unix()).Scan(&stat).Error
		if err != nil {
			return Stat{}, logStatQueryError(ctx, err)
		}
	}
	err = scanLogStatRows(ctx, q.Where("type IN ?", types), false, func(logType, quota int, rawOther, _ string) {
		quota, other := platformLogAmount(quota, rawOther)
		_, base, cost, profit, _ := logProfitContribution(logType, quota, other)
		stat.Quota += usageStatSign(logType) * quota
		stat.BaseQuota += base
		stat.CostQuota += cost
		stat.ProfitQuota += profit
	})
	if err != nil {
		return Stat{}, err
	}
	return stat, nil
}

func (f LogStatFilter) SumModelProfitStats(ctx context.Context) (ModelProfitStatsSummary, error) {
	var summary ModelProfitStatsSummary
	types := usageStatLogTypes(f.LogType)
	if len(types) == 0 {
		return summary, nil
	}
	q, err := f.query(ctx)
	if err != nil {
		return summary, err
	}
	itemByModel := make(map[string]*ModelProfitStat)
	err = scanLogStatRows(ctx, q.Where("type IN ?", types), true, func(logType, quota int, rawOther, modelName string) {
		quota, other := platformLogAmount(quota, rawOther)
		revenue, baseQuota, costQuota, profitQuota, requests := logProfitContribution(logType, quota, other)
		if revenue == 0 && baseQuota == 0 && costQuota == 0 && profitQuota == 0 && requests == 0 {
			return
		}
		model := strings.TrimSpace(modelName)
		if model == "" {
			model = "unknown"
		}
		item := itemByModel[model]
		if item == nil {
			item = &ModelProfitStat{ModelName: model}
			itemByModel[model] = item
		}
		item.RequestCount += requests
		item.Quota += revenue
		item.BaseQuota += baseQuota
		item.CostQuota += costQuota
		item.ProfitQuota += profitQuota
		summary.Quota += revenue
		summary.BaseQuota += baseQuota
		summary.CostQuota += costQuota
		summary.ProfitQuota += profitQuota
	})
	if err != nil {
		return ModelProfitStatsSummary{}, err
	}

	summary.Items = make([]ModelProfitStat, 0, len(itemByModel))
	for _, item := range itemByModel {
		summary.Items = append(summary.Items, *item)
	}
	sort.Slice(summary.Items, func(i, j int) bool {
		if summary.Items[i].ProfitQuota == summary.Items[j].ProfitQuota {
			return summary.Items[i].Quota > summary.Items[j].Quota
		}
		return summary.Items[i].ProfitQuota > summary.Items[j].ProfitQuota
	})
	return summary, nil
}
