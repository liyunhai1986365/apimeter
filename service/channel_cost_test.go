package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/require"
)

func TestAppendChannelCostInfoUsesChannelRatioAndBaseQuota(t *testing.T) {
	other := map[string]interface{}{}
	relayInfo := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelRatio: 0.8,
		},
		PriceData: types.PriceData{
			GroupRatioInfo: types.GroupRatioInfo{
				GroupRatio: 1.5,
			},
		},
	}

	appendChannelCostInfo(other, relayInfo, 1500)

	require.Equal(t, 1.5, other["group_ratio"])
	require.Equal(t, 0.8, other["channel_ratio"])
	require.Equal(t, 1000, other["cost_base_quota"])
	require.Equal(t, 800, other["cost_quota"])
	require.Equal(t, 700, other["profit_quota"])
	require.Equal(t, 0.4667, other["profit_rate"])
}

func TestAppendChannelCostInfoDefaultsMissingChannelRatioToOne(t *testing.T) {
	other := map[string]interface{}{}
	relayInfo := &relaycommon.RelayInfo{
		PriceData: types.PriceData{
			GroupRatioInfo: types.GroupRatioInfo{
				GroupRatio: 2,
			},
		},
	}

	appendChannelCostInfo(other, relayInfo, 200)

	require.Equal(t, 1.0, other["channel_ratio"])
	require.Equal(t, 100, other["cost_base_quota"])
	require.Equal(t, 100, other["cost_quota"])
	require.Equal(t, 100, other["profit_quota"])
	require.Equal(t, 0.5, other["profit_rate"])
}

func TestRealtimeRecoveryUsesFrozenRatiosAndLoggingPolicy(t *testing.T) {
	for _, excess := range []int64{0, 701} {
		work := model.TaskSubmissionCharge{Quota: 300 + int(excess), OverageLogOnly: true,
			Log: &model.Log{Other: `{"channel_ratio":0.8,"group_ratio":1.5,"subscription_id":725}`}}
		err := finalizeRecoveredRealtimeSubscription(&work, types.SubscriptionSettlement{Consumed: 300, Uncollected: excess})
		require.NoError(t, err)
		require.Equal(t, 300, work.Quota)
		if excess == 0 {
			require.Nil(t, work.Log)
			continue
		}
		require.NotNil(t, work.Log)
		other, err := common.StrToMap(work.Log.Other)
		require.NoError(t, err)
		require.Equal(t, 160.0, other["cost_quota"])
		require.Equal(t, 140.0, other["profit_quota"])
		require.Equal(t, 0.4667, other["profit_rate"])
		require.Equal(t, 701.0, other["uncollected_quota"])
		require.Equal(t, 725.0, other["subscription_id"])
	}
}
