package model

import (
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"gorm.io/gorm"
)

// Old image submits reserved funds without posting a consume log. Identify
// their releases using the original owner's stored task for this read, without changing stored event metadata.
func classifyLegacyImageReleases(tx *gorm.DB, batch []*Log) error {
	var ids []string
	for i := range batch {
		log := batch[i]
		if log.Type == LogTypeRefund && gjson.Get(log.Other, "task_id").String() != "" && !gjson.Get(log.Other, "reservation_only").Exists() {
			ids = append(ids, gjson.Get(log.Other, "task_id").String())
		}
	}
	if len(ids) == 0 {
		return nil
	}
	main := DB
	if DB == LOG_DB {
		main = tx
	}
	var tasks []Task
	if err := main.Select("task_id", "user_id", "channel_id", "private_data").Where("task_id IN ?", ids).Find(&tasks).Error; err != nil {
		return err
	}
	type owner struct {
		id            string
		user, channel int
	}
	images := map[owner]bool{}
	for _, task := range tasks {
		if task.PrivateData.AsyncImage {
			images[owner{task.TaskID, task.UserId, task.ChannelId}] = true
		}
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
