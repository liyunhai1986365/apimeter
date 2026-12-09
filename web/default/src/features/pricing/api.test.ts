import assert from 'node:assert/strict'
import { describe, test } from 'node:test'
import { useSystemConfigStore } from '@/stores/system-config-store'
import { hydratePricingModels } from './api'
import { buildModelCardPriceDisplay } from './lib/model-card-price'
import { getAvailableGroups } from './lib/model-helpers'
import { buildVideoUsageExpression } from './lib/video-usage-pricing'
import type { PricingData } from './types'

describe('hydratePricingModels', () => {
  test('quotes the same video prices for all groups and their explicit equivalents', (t) => {
    const state = useSystemConfigStore.getState()
    t.after(() => useSystemConfigStore.setState(state, true))
    useSystemConfigStore.setState({
      displayCurrency: 'CNY',
      config: {
        ...state.config,
        currency: { ...state.config.currency, usdExchangeRate: 6.8 },
      },
    })
    const rate = { input: 0.54 / 6.8, output: 0.9 / 6.8 }
    const model = {
      id: 1,
      model_name: 'happywan-prime',
      quota_type: 0,
      model_ratio: 0,
      completion_ratio: 0,
      billing_mode: 'tiered_expr',
      billing_expr: buildVideoUsageExpression({
        samePrice: false,
        rates: { '480P': rate, '720P': rate, '1080P': rate },
      }),
    }
    const data: PricingData = {
      success: true,
      data: [
        { ...model, enable_groups: ['all'] },
        { ...model, enable_groups: ['default', 'vip'] },
      ],
      vendors: [],
      group_ratio: { default: 1, vip: 1, private: 0.1, auto: 0 },
      group_model_ratio: { vip: { 'happywan-prime': 0.5 } },
      usable_group: { default: 'Default', vip: 'VIP', auto: 'Auto' },
      supported_endpoint: {},
      auto_groups: [],
    }
    const models = hydratePricingModels(data)
    for (const pricedModel of models) {
      assert.deepEqual(pricedModel.enable_groups, ['default', 'vip'])
      assert.deepEqual(getAvailableGroups(pricedModel, data.usable_group), [
        'default',
        'vip',
      ])
      for (const hidden of [false, true]) {
        const display = buildModelCardPriceDisplay(pricedModel, {
          hiddenDiscountGroups: new Set(hidden ? ['vip'] : []),
        })
        const output = display.entries.find(
          (entry) => entry.specLabel === '720P' && entry.key === 'output'
        )
        assert.equal(output?.original, '¥0.9')
        assert.equal(output?.current, hidden ? '¥0.9' : '¥0.45')
        assert.equal(display.discountLabel, hidden ? undefined : '-50%')
      }
    }
    assert.deepEqual(data.data[0].enable_groups, ['all'])
  })

  test('merges current-user model group ratios over group fallbacks', () => {
    const data = {
      success: true,
      data: [
        {
          id: 1,
          model_name: 'glm-5.2',
          quota_type: 0,
          model_ratio: 1,
          completion_ratio: 1,
          enable_groups: ['alibaba'],
        },
        {
          id: 2,
          model_name: 'qwen3.7',
          quota_type: 0,
          model_ratio: 1,
          completion_ratio: 1,
          enable_groups: ['alibaba'],
        },
      ],
      vendors: [],
      user_group: 'vip',
      group_ratio: { alibaba: 1, backup: 0.8 },
      group_model_ratio: {
        alibaba: { 'glm-5.2': 0.62, 'qwen3.7': 0.5 },
      },
      usable_group: { alibaba: 'Alibaba' },
      supported_endpoint: {},
      auto_groups: [],
    } satisfies PricingData

    const models = hydratePricingModels(data)

    assert.deepEqual(models[0].group_ratio, {
      alibaba: 0.62,
      backup: 0.8,
    })
    assert.deepEqual(models[1].group_ratio, {
      alibaba: 0.5,
      backup: 0.8,
    })
    assert.deepEqual(data.group_ratio, { alibaba: 1, backup: 0.8 })
  })
})
