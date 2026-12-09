package model

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// Public Sand asset handles remain JSON integers exactly representable by JS.
// The provider's full int64 receipt stays in StateValue as decimal text.
const sandAssetIDOffset int64 = 1 << 52
const sandAssetUpload = "sand_asset_upload"

type SandAssetSnapshot struct {
	Profile       string
	Account       string
	BaseURL       string
	QueryPath     string
	DeletePath    string
	Proxy         string
	Credential    string
	ClientModel   string
	UpstreamModel string
}

func BeginSandAssetUpload(ctx context.Context, channelID, userID, tokenID int, snapshot SandAssetSnapshot) (*ConfigurableResourceState, error) {
	data, err := common.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	row := &ConfigurableResourceState{ChannelID: channelID, ProfileID: snapshot.Profile, ResourceID: sandAssetUpload, PreRequestID: snapshot.Account, UserID: userID, TokenID: tokenID, StateKey: common.GetUUID(), Status: "sending", Metadata: string(data)}
	if err := DB.WithContext(ctx).Create(row).Error; err != nil {
		return nil, err
	}
	if int64(row.Id) >= sandAssetIDOffset {
		return nil, fmt.Errorf("Sand public asset ID range exhausted")
	}
	return row, nil
}

func PublicSandAssetID(row *ConfigurableResourceState) int64 {
	return sandAssetIDOffset + int64(row.Id)
}

// FinishSandAssetUpload uses the same receipt mutex as async tasks. Never
// transfer an existing provider receipt to a different gateway principal.
func FinishSandAssetUpload(row *ConfigurableResourceState, receipt string) (*ConfigurableResourceState, error) {
	owner := row
	err := DB.Transaction(func(tx *gorm.DB) error {
		index, err := lockSandReceipt(tx, ConfigurableResourceState{ProfileID: row.ProfileID, ResourceID: "sand_asset_receipt", PreRequestID: row.PreRequestID, StateKey: receipt})
		if err != nil {
			return err
		}
		if index.StateValue != "" {
			var previous ConfigurableResourceState
			if err := tx.First(&previous, "id = ?", index.StateValue).Error; err != nil {
				return err
			}
			if previous.UserID != row.UserID || previous.TokenID != row.TokenID || previous.Status != ConfigurableResourceStateStatusActive {
				return ErrAssetNotOwned
			}
			owner = &previous
			return tx.Model(row).Updates(map[string]any{"status": "duplicate", "state_value": receipt}).Error
		}
		if err := tx.Model(row).Updates(map[string]any{"status": ConfigurableResourceStateStatusActive, "state_value": receipt}).Error; err != nil {
			return err
		}
		return tx.Model(index).Update("state_value", strconv.Itoa(row.Id)).Error
	})
	return owner, err
}

// A numeric handle belonging to another asset protocol is allowed to fall
// through if there is no Sand upload at this public ID.
func FindSandAsset(ctx context.Context, publicID string) (*ConfigurableResourceState, error) {
	id, err := strconv.ParseInt(publicID, 10, 64)
	if err != nil || id <= sandAssetIDOffset || id >= 2*sandAssetIDOffset || strconv.FormatInt(id, 10) != publicID {
		return nil, nil
	}
	var row ConfigurableResourceState
	err = DB.WithContext(ctx).Where("id = ? AND resource_id = ?", id-sandAssetIDOffset, sandAssetUpload).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	return &row, err
}

func ChangeSandAssetReadAddress(ctx context.Context, row *ConfigurableResourceState, snapshot SandAssetSnapshot) error {
	data, err := common.Marshal(snapshot)
	if err != nil {
		return err
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current ConfigurableResourceState
		if err := lockForUpdate(tx).First(&current, row.Id).Error; err != nil {
			return err
		}
		if current.Status != ConfigurableResourceStateStatusActive || current.Metadata != row.Metadata {
			return errors.New("asset changed during verification")
		}
		return tx.Model(&current).Update("metadata", string(data)).Error
	})
}
