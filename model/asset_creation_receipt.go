package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

var ErrAssetCreationPending = errors.New("asset creation accepted; ownership is pending")

const (
	assetCreateReceipt = "asset-create-receipt-v1"
	assetDispatched    = "asset_dispatched"
	assetReceived      = "asset_received"
	assetRejected      = "asset_conflict"
)

// A dispatch record identifies the owner even if the process exits while the
// provider is accepting the creation. Only a verified receipt can grant access.
func BeginAssetCreation(ctx context.Context, requestID string, owner AssetBinding) (*ConfigurableResourceState, error) {
	data, err := common.Marshal(owner)
	if err != nil {
		return nil, err
	}
	state := &ConfigurableResourceState{
		ChannelID: owner.ChannelID, ProfileID: assetCreateReceipt, ResourceID: owner.Kind,
		PreRequestID: owner.Backend, UserID: owner.UserID, StateKey: requestID,
		StateValue: owner.Scope, Metadata: string(data), Status: assetDispatched,
		CreatedAt: common.GetTimestamp(), UpdatedAt: common.GetTimestamp(),
	}
	return state, DB.WithContext(ctx).Create(state).Error
}

func DiscardAssetCreation(ctx context.Context, id int) error {
	return DB.WithContext(ctx).Where("id = ? AND profile_id = ? AND status = ?", id, assetCreateReceipt, assetDispatched).Delete(&ConfigurableResourceState{}).Error
}

// Persist only authorized handles and their account identity. Original media,
// credentials and the raw provider response are unnecessary for local replay.
func saveAssetCreationReceipt(ctx context.Context, state *ConfigurableResourceState, bindings []AssetBinding) error {
	if len(bindings) == 0 {
		return errors.New("asset creation returned no handles")
	}
	data, err := common.Marshal(bindings)
	if err != nil {
		return err
	}
	db := DB.WithContext(ctx).Model(&ConfigurableResourceState{}).Where("id = ? AND profile_id = ? AND status = ?", state.Id, assetCreateReceipt, assetDispatched).
		Updates(map[string]any{"status": assetReceived, "metadata": string(data), "updated_at": common.GetTimestamp()})
	if db.Error != nil {
		return db.Error
	}
	if db.RowsAffected != 1 {
		return errors.New("asset creation dispatch is no longer pending")
	}
	state.Metadata, state.Status = string(data), assetReceived
	return nil
}

func applyAssetCreation(ctx context.Context, id int, bindings []AssetBinding) error {
	err := SaveAssetBindingsContext(ctx, bindings)
	q := DB.WithContext(ctx).Where("id = ? AND profile_id = ? AND status = ?", id, assetCreateReceipt, assetReceived)
	if errors.Is(err, ErrAssetNotOwned) {
		if markErr := q.Model(&ConfigurableResourceState{}).Updates(map[string]any{"status": assetRejected, "updated_at": common.GetTimestamp()}).Error; markErr != nil {
			return errors.Join(err, markErr)
		}
	}
	if err != nil {
		return err
	}
	return q.Delete(&ConfigurableResourceState{}).Error
}

func FinishAssetCreation(ctx context.Context, state *ConfigurableResourceState, bindings []AssetBinding) error {
	if err := saveAssetCreationReceipt(ctx, state, bindings); err != nil {
		return err
	}
	err := applyAssetCreation(ctx, state.Id, bindings)
	if errors.Is(err, context.DeadlineExceeded) || isAssetBindingWriteConflict(err) {
		return fmt.Errorf("%w: %w", ErrAssetCreationPending, err)
	}
	return err
}

func PendingAssetCreationReceipts() bool {
	var row ConfigurableResourceState
	return DB != nil && DB.Select("id").Where("status = ? AND profile_id = ?", assetReceived, assetCreateReceipt).Limit(1).Find(&row).Error == nil && row.Id != 0
}

func RecoverAssetCreationReceipts(ctx context.Context, limit int) (int, error) {
	var rows []ConfigurableResourceState
	err := DB.WithContext(ctx).Where("status = ? AND profile_id = ?", assetReceived, assetCreateReceipt).Order("fail_count, id").Limit(limit).Find(&rows).Error
	if err != nil {
		return 0, err
	}
	done := 0
	var failures []error
	for _, row := range rows {
		if ctx.Err() != nil {
			return done, ctx.Err()
		}
		var bindings []AssetBinding
		err := common.UnmarshalJsonStr(row.Metadata, &bindings)
		if err == nil {
			err = applyAssetCreation(ctx, row.Id, bindings)
		}
		if err == nil {
			done++
			continue
		}
		failures = append(failures, fmt.Errorf("asset receipt %d: %w", row.Id, err))
		if updateErr := DB.WithContext(ctx).Model(&ConfigurableResourceState{}).Where("id = ? AND status = ?", row.Id, assetReceived).UpdateColumn("fail_count", gorm.Expr("fail_count + 1")).Error; updateErr != nil {
			failures = append(failures, updateErr)
		}
	}
	return done, errors.Join(failures...)
}
