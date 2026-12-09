package model

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"gorm.io/gorm"
)

// All filters, including ownership and the stored model, apply before pagination.
type KlingTaskQuery struct {
	UserID                           int
	ChannelIDs                       []int
	ChannelsByGroup                  map[string][]int
	Groups                           []string
	PinnedChannel                    bool
	AllowedModels                    []string // nil means unrestricted
	Model, Action                    string
	IDs, ExternalIDs                 []string
	Statuses                         []TaskStatus // nil means all
	StartMillis, EndMillis, BeforeID int64
	Offset, Limit                    int
}

type KlingTaskChannel struct {
	Channel
	AccessGroup string
}

// Fetch only routing and billing metadata. A local task lookup does not use
// provider credentials. The abilities subquery returns one row per channel/group.
func (q KlingTaskQuery) Channels(ctx context.Context, pinnedID int) ([]KlingTaskChannel, error) {
	db := DB.WithContext(ctx)
	query := db.Table("channels").Where("channels.type = ? AND channels.status = ?", constant.ChannelTypeConfigurable, common.ChannelStatusEnabled).
		Where("(channels.scope IS NULL OR channels.scope <> ?)", ChannelScopeUserOwned)
	fields := "channels.id, channels.type, channels.status, channels.scope, channels." + commonGroupCol +
		", channels.name, channels.setting, channels.priority, channels.channel_ratio"
	if q.PinnedChannel {
		query = query.Where("channels.id = ?", pinnedID)
	} else {
		available := db.Model(&Ability{}).Distinct("channel_id, "+commonGroupCol+" AS access_group").
			Where(commonGroupCol+" IN ? AND enabled = ?", q.Groups, true)
		if q.Model != "" {
			available = available.Where("model = ?", q.Model)
		}
		query = query.Joins("JOIN (?) AS allowed ON allowed.channel_id = channels.id", available)
		fields += ", allowed.access_group"
	}
	var rows []KlingTaskChannel
	err := query.Select(fields).Order("COALESCE(channels.priority, 0) DESC, channels.id").Scan(&rows).Error
	return rows, err
}

// Columns and paths are internal constants, never client input.
func klingJSONText(db *gorm.DB, column string, path ...string) string {
	key := strings.Join(path, ".")
	switch db.Dialector.Name() {
	case "mysql":
		return fmt.Sprintf("NULLIF(JSON_UNQUOTE(JSON_EXTRACT(%s,'$.%s')), 'null')", column, key)
	case "postgres":
		return fmt.Sprintf("(%s::json #>> '{%s}')", column, strings.Join(path, ","))
	default:
		return fmt.Sprintf("CASE WHEN json_valid(%s) THEN json_extract(%s,'$.%s') END", column, column, key)
	}
}

// Historical turbo polls stored an array of tasks. Match both handles on the
// same element, before pagination, so another item's alias cannot identify this row.
func klingLegacyTurboAlias(db *gorm.DB, ids []string) *gorm.DB {
	ownerID := "COALESCE(NULLIF(" + klingJSONText(db, "private_data", "upstream_task_id") + ", ''), tasks.task_id)"
	switch db.Dialector.Name() {
	case "mysql":
		// MySQL 5.7 has JSON_CONTAINS but no JSON_TABLE. Preserve JSON's distinction
		// between string handles and integer handles, including exact 64-bit IDs.
		names := make([]string, len(ids))
		values := make([]any, len(ids))
		for i, id := range ids {
			names[i] = "SELECT ? AS alias_id"
			values[i] = id
		}
		array := "JSON_EXTRACT(tasks.data,'$.data')"
		asNumber := "CAST(IF(" + ownerID + " REGEXP '^(0|[1-9][0-9]{0,19})$', " + ownerID + ", NULL) AS DECIMAL(20,0))"
		match := func(id string) string {
			return "JSON_CONTAINS(" + array + ", JSON_OBJECT('id', " + id + ", 'external_id', aliases.alias_id))"
		}
		return db.Where("JSON_TYPE("+array+") = 'ARRAY' AND EXISTS (SELECT 1 FROM ("+
			strings.Join(names, " UNION ALL ")+") AS aliases WHERE "+match(ownerID)+" OR ("+asNumber+" IS NOT NULL AND "+match(asNumber)+"))", values...)
	case "postgres":
		array := "tasks.data::jsonb -> 'data'"
		return db.Where("EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof("+array+
			") = 'array' THEN "+array+" ELSE '[]'::jsonb END) AS item WHERE item ->> 'id' = "+ownerID+" AND item ->> 'external_id' IN ?)", ids)
	default:
		return db.Where("EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(tasks.data) THEN tasks.data END, '$.data') AS item "+
			"WHERE item.type = 'object' AND CASE json_type(item.value, '$.id') WHEN 'text' THEN item.value ->> '$.id' "+
			"WHEN 'integer' THEN item.value -> '$.id' END = "+ownerID+" AND item.value ->> '$.external_id' IN ?)", ids)
	}
}

func (q KlingTaskQuery) Find(ctx context.Context) ([]Task, error) {
	if q.UserID <= 0 || len(q.ChannelIDs) == 0 || q.AllowedModels != nil && len(q.AllowedModels) == 0 || q.Statuses != nil && len(q.Statuses) == 0 {
		return nil, nil
	}
	db := DB.WithContext(ctx)
	where := db.Model(&Task{}).Where("user_id = ? AND channel_id IN ? AND action = ? AND platform = ?", q.UserID, q.ChannelIDs, q.Action, strconv.Itoa(constant.ChannelTypeConfigurable))
	name := "COALESCE(NULLIF(" + klingJSONText(db, "properties", "origin_model_name") + ", ''), " + klingJSONText(db, "private_data", "billing_context", "origin_model_name") + ", '')"
	// MySQL installations commonly use a case-insensitive collation. Model
	// limits and provider handles have the same exact semantics on each DB.
	exact := func(field string) string {
		if db.Dialector.Name() == "mysql" {
			return "BINARY (" + field + ")"
		}
		return field
	}
	name = exact(name)
	if !q.PinnedChannel {
		if len(q.ChannelsByGroup) == 0 {
			return nil, nil
		}
		abilities := db.Table("abilities AS a").Select("1").Where("a.channel_id = tasks.channel_id AND a.enabled = ?", true).
			Where("a.model = " + name + " OR " + name + " = ''")
		if len(q.Groups) == 1 {
			abilities = abilities.Where("a."+commonGroupCol+" = ?", q.Groups[0])
		} else {
			// Keep each group paired with the channels currently assigned to it.
			// A stale model ability from a different group cannot grant access.
			authorized := db
			for _, group := range q.Groups {
				if ids := q.ChannelsByGroup[group]; len(ids) > 0 {
					authorized = authorized.Or("a."+commonGroupCol+" = ? AND a.channel_id IN ?", group, ids)
				}
			}
			abilities = abilities.Where(authorized)
		}
		where = where.Where("EXISTS (?)", abilities)
	}
	if q.AllowedModels != nil {
		where = where.Where(name+" IN ?", q.AllowedModels)
	}
	if q.Model != "" {
		where = where.Where(name+" = ?", q.Model)
	}
	if len(q.IDs)+len(q.ExternalIDs) > 0 {
		upstream := exact(klingJSONText(db, "private_data", "upstream_task_id"))
		match := db.Where(exact("task_id")+" IN ? OR "+upstream+" IN ?", q.IDs, q.IDs)
		if len(q.ExternalIDs) > 0 {
			external := "COALESCE(NULLIF(" + klingJSONText(db, "private_data", "kling_external_id") + ", ''), " + klingJSONText(db, "data", "data", "external_id") + ", " + klingJSONText(db, "data", "data", "task_info", "external_task_id") + ")"
			match = match.Or(exact(external)+" IN ?", q.ExternalIDs)
			if q.Action == "kling-turbo" {
				legacy := db.Where("COALESCE(" + klingJSONText(db, "private_data", "kling_external_id") + ", '') = ''").Where(klingLegacyTurboAlias(db, q.ExternalIDs))
				match = match.Or(legacy)
			}
		}
		where = where.Where(match)
	}
	if q.Statuses != nil {
		where = where.Where("status IN ?", q.Statuses)
	}
	if q.StartMillis != 0 || q.EndMillis != 0 {
		// Older rows store Unix seconds. New rows retain the provider's milliseconds.
		numeric := "BIGINT"
		if db.Dialector.Name() == "mysql" {
			numeric = "SIGNED"
		}
		created := "COALESCE(CAST(" + klingJSONText(db, "private_data", "kling_created_ms") + " AS " + numeric + "), created_at * 1000)"
		where = where.Where(created+" BETWEEN ? AND ?", q.StartMillis, q.EndMillis)
	}
	if q.BeforeID != 0 {
		where = where.Where("id < ?", q.BeforeID)
	}
	var tasks []Task
	err := where.Order("id DESC").Offset(q.Offset).Limit(q.Limit).Find(&tasks).Error
	return tasks, err
}
