import assert from 'node:assert/strict'
import { describe, test } from 'node:test'
import { useSystemConfigStore } from '@/stores/system-config-store'
import type { PricingModel } from '../types'
import {
  buildEffectiveModelGroupRatios,
  buildModelCardPriceDisplay,
  isModelPriceFreeForRatio,
} from './model-card-price'
import { buildQuotationRows } from './quotation'
import { buildVideoUsageExpression } from './video-usage-pricing'

const zhDiscountLabels = {
  originalPrice: '原价',
  percentPrice: '{{value}}%价格',
}

function tokenModel(overrides: Partial<PricingModel> = {}): PricingModel {
  return {
    id: 1,
    model_name: 'chat-model',
    quota_type: 0,
    model_ratio: 1,
    completion_ratio: 3,
    enable_groups: ['default', 'vip'],
    group_ratio: {
      default: 1,
      vip: 0.5,
    },
    ...overrides,
  }
}

describe('buildModelCardPriceDisplay', () => {
  test('displays all video rates per second and exports base prices in the site currency', (t) => {
    const state = useSystemConfigStore.getState()
    t.after(() => useSystemConfigStore.setState(state, true))
    useSystemConfigStore.setState({
      displayCurrency: 'CNY',
      config: {
        ...state.config,
        currency: { ...state.config.currency, usdExchangeRate: 6.8 },
      },
    })
    const expr = buildVideoUsageExpression({
      samePrice: false,
      rates: {
        '480P': { input: 0, output: 0.45 / 6.8 },
        '720P': { input: 0.54 / 6.8, output: 0.9 / 6.8 },
        '1080P': { input: 1.08 / 6.8, output: 1.8 / 6.8 },
      },
    })
    const model = tokenModel({
      billing_mode: 'tiered_expr',
      billing_expr: expr,
    })
    const card = buildModelCardPriceDisplay(model, { tokenUnit: 'K' })
    assert.equal(card.kind, 'video')
    assert.equal(card.billingLabelKey, 'Actual video seconds')
    assert.deepEqual(
      card.entries.map((e) => [
        e.specLabel,
        e.key,
        e.original,
        e.current,
        e.unitLabel,
      ]),
      [
        ['480P', 'input', '¥0', '¥0', 'second'],
        ['480P', 'output', '¥0.45', '¥0.225', 'second'],
        ['720P', 'input', '¥0.54', '¥0.27', 'second'],
        ['720P', 'output', '¥0.9', '¥0.45', 'second'],
        ['1080P', 'input', '¥1.08', '¥0.54', 'second'],
        ['1080P', 'output', '¥1.8', '¥0.9', 'second'],
      ]
    )
    assert.deepEqual(
      buildQuotationRows([model]).map((row) => [
        row.scenario,
        row.primaryPrice,
        row.outputPrice,
        row.primaryUnitLabel,
        row.outputUnitLabel,
      ]),
      [
        ['480P', '¥0', '¥0.45', 'second', 'second'],
        ['720P', '¥0.54', '¥0.9', 'second', 'second'],
        ['1080P', '¥1.08', '¥1.8', 'second', 'second'],
      ]
    )
    const customExpr = expr.replaceAll('usage.SR', 'usage.other_resolution')
    const custom = buildModelCardPriceDisplay({
      ...model,
      billing_expr: customExpr,
    })
    assert.equal(custom.kind, 'special')
    assert.equal(custom.rawExpression, customExpr)
  })

  test('shows the magi-2 base price per second and applies the group discount', () => {
    const display = buildModelCardPriceDisplay(
      tokenModel({
        model_name: 'magi-2',
        billing_mode: 'tiered_expr',
        billing_expr: 'tier("base", (param("duration") ?? 5) * 0.1 * 1000000)',
      })
    )
    assert.equal(display.kind, 'dynamic')
    assert.deepEqual(
      display.entries.map(({ original, current, unitLabel }) => [
        original, current, unitLabel,
      ]),
      [['$0.1', '$0.05', 'second']]
    )
  })

  test('shows raw complex formulas without advertising incomplete unit prices', () => {
    for (const billingExpr of [
      'tier("base", response("cost") * 1000000)',
      'tier("base", max(p * 2, 1000) + c * 4)',
      'tier("base", (param("duration") ?? 5) * 0.1 * 1000000 * param("factor"))',
      'tier("base", 45000 + (param("search") == true ? 14000 : 0))',
    ]) {
      const display = buildModelCardPriceDisplay(
        tokenModel({ billing_mode: 'tiered_expr', billing_expr: billingExpr })
      )
      assert.equal(display.kind, 'special')
      assert.equal(display.rawExpression, billingExpr)
      assert.equal(display.isFree, false)
      assert.deepEqual(display.entries, [])
    }
  })

  test('shows explicit free cache prices without adding unconfigured categories', () => {
    const display = buildModelCardPriceDisplay(
      tokenModel({
        billing_mode: 'tiered_expr',
        billing_expr:
          'tier("base", p * 2 + c * 3 + cr * 0 + cc * 0 + cc1h * 0)',
      }),
      { includeCacheWritePrices: true }
    )
    assert.equal(display.kind, 'dynamic')
    assert.equal(display.rawExpression, undefined)
    assert.deepEqual(
      display.entries.map((entry) => [
        entry.key,
        entry.original,
        entry.current,
      ]),
      [
        ['p', '$2', '$1'],
        ['c', '$3', '$1.5'],
        ['cr', '$0', '$0'],
        ['cc', '$0', '$0'],
        ['cc1h', '$0', '$0'],
      ]
    )
  })

  test('prefers current-user model group ratios and preserves free pricing', () => {
    const ratios = buildEffectiveModelGroupRatios(
      tokenModel({
        group_ratio: {
          alibaba: 0.5,
          free: 0,
        },
      }),
      {
        alibaba: 0.7,
        backup: 0.8,
        free: 1,
      }
    )

    assert.deepEqual(ratios, {
      alibaba: 0.5,
      backup: 0.8,
      free: 0,
    })
  })

  test('builds original and lowest prices for token-based model cards', () => {
    const display = buildModelCardPriceDisplay(tokenModel(), {
      tokenUnit: 'M',
      discountLabels: zhDiscountLabels,
    })

    assert.equal(display.kind, 'token')
    assert.equal(display.billingLabelKey, 'Token-based')
    assert.equal(display.unitLabel, '1M')
    assert.equal(display.discountLabel, '-50%')
    assert.deepEqual(
      display.entries.map((entry) => ({
        label: entry.labelKey,
        original: entry.original,
        current: entry.current,
        unit: entry.unitLabel,
      })),
      [
        {
          label: 'Input',
          original: '$2',
          current: '$1',
          unit: '1M',
        },
        {
          label: 'Output',
          original: '$6',
          current: '$3',
          unit: '1M',
        },
      ]
    )
  })

  test('suppresses hidden group discount details from advertised card prices', () => {
    const display = buildModelCardPriceDisplay(tokenModel(), {
      tokenUnit: 'M',
      discountLabels: zhDiscountLabels,
      hiddenDiscountGroups: new Set(['vip']),
    })

    assert.equal(display.discountLabel, undefined)
    assert.equal(display.hasDiscount, false)
    assert.deepEqual(
      display.entries.map((entry) => entry.current),
      ['$2', '$6']
    )
  })

  test('omits cache write prices from token-based model cards', () => {
    const display = buildModelCardPriceDisplay(
      tokenModel({
        create_cache_ratio: 1.25,
      }),
      {
        tokenUnit: 'M',
        discountLabels: zhDiscountLabels,
      }
    )

    assert.deepEqual(
      display.entries.map((entry) => ({
        key: entry.key,
        label: entry.labelKey,
        original: entry.original,
        current: entry.current,
        unit: entry.unitLabel,
      })),
      [
        {
          key: 'input',
          label: 'Input',
          original: '$2',
          current: '$1',
          unit: '1M',
        },
        {
          key: 'output',
          label: 'Output',
          original: '$6',
          current: '$3',
          unit: '1M',
        },
      ]
    )
  })

  test('marks zero-ratio token model cards as free without discount labels', () => {
    const display = buildModelCardPriceDisplay(
      tokenModel({
        model_ratio: 0,
      }),
      {
        tokenUnit: 'M',
        discountLabels: zhDiscountLabels,
      }
    )

    assert.equal(display.isFree, true)
    assert.equal(display.discountLabel, undefined)
    assert.equal(display.hasDiscount, false)
    assert.deepEqual(
      display.entries.map((entry) => entry.current),
      ['$0', '$0']
    )
  })

  test('omits cache write prices from dynamic model cards', () => {
    const display = buildModelCardPriceDisplay(
      tokenModel({
        billing_mode: 'tiered_expr',
        billing_expr: 'tier("base", p * 3 + c * 15 + cc * 3.75 + cc1h * 6)',
      }),
      {
        tokenUnit: 'M',
        discountLabels: zhDiscountLabels,
      }
    )

    assert.deepEqual(
      display.entries.map((entry) => entry.labelKey),
      ['Input', 'Output']
    )
  })

  test('builds original and lowest prices for per-request model cards', () => {
    const display = buildModelCardPriceDisplay(
      tokenModel({
        quota_type: 1,
        model_price: 0.02,
      }),
      {
        tokenUnit: 'M',
        discountLabels: zhDiscountLabels,
      }
    )

    assert.equal(display.kind, 'request')
    assert.equal(display.billingLabelKey, 'Per Request')
    assert.equal(display.discountLabel, '-50%')
    assert.deepEqual(display.entries, [
      {
        key: 'request',
        labelKey: 'Request',
        original: '$0.02',
        current: '$0.01',
        unitLabel: 'request',
        featured: true,
      },
    ])
  })

  test('marks zero-price per-request model cards as free without discount labels', () => {
    const display = buildModelCardPriceDisplay(
      tokenModel({
        quota_type: 1,
        model_price: 0,
      }),
      {
        tokenUnit: 'M',
        discountLabels: zhDiscountLabels,
      }
    )

    assert.equal(display.isFree, true)
    assert.equal(display.discountLabel, undefined)
    assert.equal(display.hasDiscount, false)
    assert.deepEqual(display.entries, [
      {
        key: 'request',
        labelKey: 'Request',
        original: '$0',
        current: '$0',
        unitLabel: 'request',
        featured: true,
      },
    ])
  })

  test('keeps dynamic pricing entries usage-based and group-discount aware', () => {
    const display = buildModelCardPriceDisplay(
      tokenModel({
        billing_mode: 'tiered_expr',
        billing_expr: 'tier("base", p * 1 + c * 2)',
      }),
      {
        tokenUnit: 'M',
        discountLabels: zhDiscountLabels,
      }
    )

    assert.equal(display.kind, 'dynamic')
    assert.equal(display.billingLabelKey, 'Dynamic Pricing')
    assert.equal(display.discountLabel, '-50%')
    assert.deepEqual(
      display.entries.map((entry) => ({
        label: entry.labelKey,
        original: entry.original,
        current: entry.current,
      })),
      [
        {
          label: 'Input',
          original: '$1',
          current: '$0.5',
        },
        {
          label: 'Output',
          original: '$2',
          current: '$1',
        },
      ]
    )
  })

  test('can include every dynamic pricing tier as price specs', () => {
    const display = buildModelCardPriceDisplay(
      tokenModel({
        billing_mode: 'tiered_expr',
        billing_expr:
          'len <= 200000 ? tier("standard", p * 3 + c * 15) : tier("long_context", p * 6 + c * 22.5)',
      }),
      {
        tokenUnit: 'M',
        discountLabels: zhDiscountLabels,
        includeAllDynamicTiers: true,
      }
    )

    assert.equal(display.kind, 'dynamic')
    assert.deepEqual(
      display.entries.map((entry) => ({
        key: entry.key,
        spec: entry.specLabel,
        original: entry.original,
        current: entry.current,
      })),
      [
        {
          key: 'p',
          spec: 'standard',
          original: '$3',
          current: '$1.5',
        },
        {
          key: 'c',
          spec: 'standard',
          original: '$15',
          current: '$7.5',
        },
        {
          key: 'p',
          spec: 'long_context',
          original: '$6',
          current: '$3',
        },
        {
          key: 'c',
          spec: 'long_context',
          original: '$22.5',
          current: '$11.25',
        },
      ]
    )
  })

  test('omits discount badges and original strikethrough when no group discount exists', () => {
    const display = buildModelCardPriceDisplay(
      tokenModel({
        enable_groups: ['default'],
        group_ratio: {
          default: 1,
        },
      }),
      {
        tokenUnit: 'M',
        discountLabels: zhDiscountLabels,
      }
    )

    assert.equal(display.discountLabel, undefined)
    assert.equal(display.hasDiscount, false)
    assert.equal(display.entries[0].original, '$2')
    assert.equal(display.entries[0].current, '$2')
  })
})

describe('isModelPriceFreeForRatio', () => {
  test('treats a zero group ratio as free for token-based model details', () => {
    assert.equal(isModelPriceFreeForRatio(tokenModel(), 0), true)
  })

  test('treats a zero group ratio as free for per-request model details', () => {
    assert.equal(
      isModelPriceFreeForRatio(
        tokenModel({
          quota_type: 1,
          model_price: 0.02,
        }),
        0
      ),
      true
    )
  })
})
