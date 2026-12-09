package types

import (
	"fmt"
	"math"

	"github.com/shopspring/decimal"
)

const OpenAICacheCreation12hMultiplier = 2

// SubscriptionSettlement separates the request charge from changes to the
// current period. A reset may have already released some or all of its hold.
type SubscriptionSettlement struct {
	Replayed    bool // Another settlement already committed for this request.
	Consumed    int64
	Uncollected int64 // Delivered usage that exceeded the subscription limit.
	Applied     int64
	Used        int64
	Total       int64
}

type GroupRatioInfo struct {
	GroupRatio        float64
	GroupSpecialRatio float64
	HasSpecialRatio   bool
	BaseGroupRatio    float64
	AgentGroupRatio   float64
	HasAgentRatio     bool
	Source            GroupRatioSource
}

type GroupRatioSource string

const (
	GroupRatioSourceDefault        GroupRatioSource = "default"
	GroupRatioSourceGroup          GroupRatioSource = "group"
	GroupRatioSourceUserGroup      GroupRatioSource = "user_group"
	GroupRatioSourceGroupModel     GroupRatioSource = "group_model"
	GroupRatioSourceUserGroupModel GroupRatioSource = "user_group_model"
	GroupRatioSourceAgent          GroupRatioSource = "agent"
)

type PriceData struct {
	FreeModel            bool
	ModelPrice           float64
	FixedQuotaPerUnit    *float64
	ModelRatio           float64
	CompletionRatio      float64
	CacheRatio           float64
	CacheCreationRatio   float64
	CacheCreation5mRatio float64
	CacheCreation1hRatio float64
	FreeCacheCreation1h  bool `json:",omitempty"`
	ImageRatio           float64
	AudioRatio           float64
	AudioCompletionRatio float64
	OtherRatios          map[string]float64
	UsePrice             bool
	Quota                int  // 按次计费的最终额度（MJ / Task）
	QuotaToPreConsume    int  // 按量计费的预消耗额度
	PreConsumePerSecond  bool `json:"-"` // The configured video hold is a rate, separate from the expression's total.
	GroupRatioInfo       GroupRatioInfo
}

func (p *PriceData) AddOtherRatio(key string, ratio float64) {
	if !(ratio > 0) || math.IsInf(ratio, 1) {
		return
	}
	if p.OtherRatios == nil {
		p.OtherRatios = make(map[string]float64)
	}
	p.OtherRatios[key] = ratio
}

func (p *PriceData) ReplaceOtherRatios(ratios map[string]float64) bool {
	p.OtherRatios = nil
	for key, ratio := range ratios {
		p.AddOtherRatio(key, ratio)
	}
	return len(p.OtherRatios) > 0
}

func (p *PriceData) HasOtherRatio(key string) bool {
	ratio, ok := p.OtherRatios[key]
	return ok && isValidOtherRatio(ratio)
}

func (p *PriceData) CloneOtherRatios() map[string]float64 {
	if len(p.OtherRatios) == 0 {
		return nil
	}
	ratios := make(map[string]float64, len(p.OtherRatios))
	for key, ratio := range p.OtherRatios {
		if isValidOtherRatio(ratio) {
			ratios[key] = ratio
		}
	}
	if len(ratios) == 0 {
		return nil
	}
	return ratios
}

func (p *PriceData) OtherRatioMultiplier() float64 {
	multiplier := 1.0
	for _, ratio := range p.OtherRatios {
		if isValidOtherRatio(ratio) && ratio != 1.0 {
			multiplier *= ratio
		}
	}
	return multiplier
}

func (p *PriceData) ApplyOtherRatiosToFloat(value float64) float64 {
	return value * p.OtherRatioMultiplier()
}

func (p *PriceData) ApplyOtherRatiosToDecimal(value decimal.Decimal) decimal.Decimal {
	for _, ratio := range p.OtherRatios {
		if isValidOtherRatio(ratio) && ratio != 1.0 {
			value = value.Mul(decimal.NewFromFloat(ratio))
		}
	}
	return value
}

func (p *PriceData) RemoveOtherRatiosFromFloat(value float64) float64 {
	for _, ratio := range p.OtherRatios {
		if isValidOtherRatio(ratio) && ratio != 1.0 {
			value /= ratio
		}
	}
	return value
}

func isValidOtherRatio(ratio float64) bool {
	return ratio > 0 && !math.IsInf(ratio, 1)
}

func (p *PriceData) ToSetting() string {
	return fmt.Sprintf("ModelPrice: %f, ModelRatio: %f, CompletionRatio: %f, CacheRatio: %f, GroupRatio: %f, UsePrice: %t, CacheCreationRatio: %f, CacheCreation5mRatio: %f, CacheCreation1hRatio: %f, QuotaToPreConsume: %d, ImageRatio: %f, AudioRatio: %f, AudioCompletionRatio: %f", p.ModelPrice, p.ModelRatio, p.CompletionRatio, p.CacheRatio, p.GroupRatioInfo.GroupRatio, p.UsePrice, p.CacheCreationRatio, p.CacheCreation5mRatio, p.CacheCreation1hRatio, p.QuotaToPreConsume, p.ImageRatio, p.AudioRatio, p.AudioCompletionRatio)
}
