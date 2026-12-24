package model

import (
	"context"
	"time"

	"github.com/QuantumNous/new-api/common"
)

const ImageHoldAlertType = "image_hold_alert"

// ClaimImageHoldAlert returns a single aggregate reminder per hour across
// nodes and restarts. A fixed lease key bounds storage regardless of how many
// tasks are held. It never claims a task or locks any funding account.
func ClaimImageHoldAlert(ctx context.Context, now int64) (ImageHoldPage, error) {
	var active int64
	err := DB.WithContext(ctx).Model(&SystemTaskLock{}).
		Where("type = ? AND locked_until >= ?", ImageHoldAlertType, now).Count(&active).Error
	if err != nil || active != 0 {
		return ImageHoldPage{}, err
	}
	page, err := ListImageHolds(ctx, ImageHoldFilter{Page: 1, PageSize: 3})
	if err != nil || (page.Total == 0 && page.UnverifiedTotal == 0) {
		return ImageHoldPage{}, err
	}
	if page.UnverifiedTotal > 0 {
		err := imageHoldQuery(DB.WithContext(ctx), ImageHoldFilter{}).Where("h.status NOT IN ?", verifiedHoldStates).
			Select("t.id,t.task_id,t.user_id,t.channel_id,h.result AS upstream_task_id,h.error AS reason").
			Order("h.id").Limit(3).Scan(&page.UnverifiedItems).Error
		if err != nil {
			return ImageHoldPage{}, err
		}
	}
	if err := ctx.Err(); err != nil {
		return ImageHoldPage{}, err
	}
	// The scheduler treats locked_until as inclusive. Its stale-lease cleanup
	// can remove this row normally because no scheduler job has this ID.
	until := now + int64(time.Hour/time.Second) - 1
	// The scheduler can delete a stale row between a duplicate INSERT and
	// the lock helper's SELECT. Retry once so that restart race does not
	// postpone a due reminder. A competing live lease still wins.
	for range 2 {
		won, _, err := acquireSystemTaskLock(ImageHoldAlertType, ImageHoldAlertType, common.GetUUID(), now, until)
		if err != nil {
			return ImageHoldPage{}, err
		}
		if won {
			return page, nil
		}
	}
	return ImageHoldPage{}, nil
}
