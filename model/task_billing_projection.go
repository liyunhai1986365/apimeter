package model

import (
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"gorm.io/gorm"
)

func legacyReleaseTaskID(log *Log) string {
	if log.Type != LogTypeRefund {
		return ""
	}
	id := gjson.Get(log.Other, "task_id").String()
	if id == "" || gjson.Get(log.Other, "reservation_only").Exists() {
		return ""
	}
	return id
}

// Old image submits reserved funds without posting a consume log. Identify
// their releases using the original owner's stored task for this read, without changing stored event metadata.
func classifyLegacyImageReleases(tx *gorm.DB, batch []*Log) error {
	var ids []string
	for i := range batch {
		log := batch[i]
		if id := legacyReleaseTaskID(log); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	main := DB.WithContext(tx.Statement.Context)
	if DB == LOG_DB {
		main = tx
	}
	type owner struct {
		id            string
		user, channel int
	}
	images := map[owner]bool{}
	// A task can carry a complete image in private_data. Only the owner key
	// needs to survive the next row.
	q := main.Model(&Task{}).Select("task_id", "user_id", "channel_id", "private_data").Where("task_id IN ?", ids)
	if err := scanBillingRows(q, func(task *Task) {
		if task.PrivateData.AsyncImage {
			images[owner{task.TaskID, task.UserId, task.ChannelId}] = true
		}
	}); err != nil {
		return err
	}
	for i := range batch {
		log := batch[i]
		key := owner{gjson.Get(log.Other, "task_id").String(), log.UserId, log.ChannelId}
		if log.Type != LogTypeRefund || gjson.Get(log.Other, "reservation_only").Exists() || !images[key] {
			continue
		}
		var err error
		log.Other, err = sjson.Set(log.Other, "reservation_only", true)
		if err != nil {
			return err
		}
	}
	return nil
}
