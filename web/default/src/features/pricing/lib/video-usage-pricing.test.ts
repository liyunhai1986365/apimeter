import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import { test } from 'node:test'
import {
  buildVideoUsageExpression,
  parseVideoUsagePricing,
  parseVideoUsagePricingRule,
  VIDEO_RESOLUTIONS,
  type VideoUsagePricing,
} from './video-usage-pricing'

const split: VideoUsagePricing = {
  samePrice: false,
  rates: {
    '480P': { input: 0, output: 0.12 },
    '720P': { input: 0.31, output: 1.234 },
    '1080P': { input: 1e-9, output: 0 },
  },
}

test('generates the exact expressions exercised by the Go settlement regression', () => {
  for (const [model, input, output] of [
    ['happywan', 0.3, 0.3],
    ['happywan-prime', 0.27, 0.45],
  ] as const) {
    const rates = {} as VideoUsagePricing['rates']
    for (const [index, resolution] of VIDEO_RESOLUTIONS.entries()) {
      rates[resolution] = {
        input: (input * 2 ** index) / 6.8,
        output: (output * 2 ** index) / 6.8,
      }
    }
    const fixture = new URL(
      `../../../../tests/fixtures/video-usage-pricing/${model}.expr`,
      import.meta.url
    )
    const expr = buildVideoUsageExpression({
      samePrice: input === output,
      rates,
    })
    assert.equal(expr, readFileSync(fixture, 'utf8').trim())
    assert.equal(parseVideoUsagePricingRule(expr)?.supportsOutputOnly, true)
  }
})

test('preserves independent output and input rates, zero and scientific notation', () => {
  for (const unknownResolution of [undefined, '720P'] as const) {
    const config = { ...split, ...(unknownResolution && { unknownResolution }) }
    const expr = buildVideoUsageExpression(config)
    assert.deepEqual(parseVideoUsagePricing(expr), config)
    assert.deepEqual(
      parseVideoUsagePricing('v1:' + expr.replaceAll('\n', ' ')),
      config
    )
    assert.doesNotMatch(expr, /\blet\b/)
  }
})

test('emits scientific notation for prices outside the backend integer range', () => {
  const config = structuredClone(split)
  config.rates['720P'].input = 1e20
  const expr = buildVideoUsageExpression(config)
  assert.match(expr, /1e\+20/)
  assert.deepEqual(parseVideoUsagePricing(expr), config)
})

test('shared pricing uses the same rate for input and output at each resolution', () => {
  const expr = buildVideoUsageExpression({ ...split, samePrice: true })
  const parsed = parseVideoUsagePricing(expr)
  assert.ok(parsed?.samePrice)
  for (const resolution of VIDEO_RESOLUTIONS) {
    const price = split.rates[resolution].output
    assert.deepEqual(parsed.rates[resolution], { input: price, output: price })
  }
})

test('rejects invalid rates and formulas with extra or altered pricing logic', () => {
  for (const invalid of [-0.01, Infinity, NaN]) {
    const config = structuredClone(split)
    config.rates['720P'].output = invalid
    assert.equal(buildVideoUsageExpression(config), '')
  }
  const expr = buildVideoUsageExpression(split)
  for (const custom of [
    'v2:' + expr,
    expr + ' * 2',
    expr.replace('1.234', '1.235'), // Actual and estimated rates now differ.
    expr.replace(' - float(', ' + float('),
    expr.replace('"usage.SR"', '"usage. SR"'),
    expr.replace(' : 45)', ' : 15)'),
    expr.replace('0.31', '1e400'),
    expr.replace('0.31', '0.31 + 1'),
    expr.replace('"estimate"', '"actual"'),
    'tier("actual", float(response("usage.duration"))) + tier("estimate", 45)',
  ]) {
    assert.notEqual(custom, expr)
    assert.equal(parseVideoUsagePricing(custom), null)
  }
})
// Previously deployed formulas. Keep these independent of the generator.
const productShared = `1000000 * 0.04285714285714286 * (
  upper(string(response("usage.SR") ?? param("parameters.resolution") ?? "1080P")) in ["480", "480P"] ? 1 :
  upper(string(response("usage.SR") ?? param("parameters.resolution") ?? "1080P")) in ["720", "720P"] ? 2 : 4
) * (
  response("usage.duration") != nil
    ? tier("actual", float(response("usage.duration")))
    : response("usage.input_video_duration") != nil && response("usage.output_video_duration") != nil
      ? tier("actual", float(response("usage.input_video_duration")) + float(response("usage.output_video_duration")))
      : tier("estimate", float(param("parameters.duration") ?? -1) > 0 ? float(param("parameters.duration")) : 45)
)`

const productSplit = `1000000 * 0.06428571428571429 * (
  upper(string(response("usage.SR") ?? param("parameters.resolution") ?? "1080P")) in ["480", "480P"] ? 1 :
  upper(string(response("usage.SR") ?? param("parameters.resolution") ?? "1080P")) in ["720", "720P"] ? 2 : 4
) * (
  response("usage.output_video_duration") != nil && (response("usage.input_video_duration") != nil || response("usage.duration") != nil)
    ? tier("actual",
        float(response("usage.output_video_duration")) +
        0.6 * float(response("usage.input_video_duration") ?? max(0, float(response("usage.duration") ?? 0) - float(response("usage.output_video_duration"))))
      )
    : tier("estimate", float(param("parameters.duration") ?? -1) > 0 ? float(param("parameters.duration")) : 45)
)`

const withLetShared = `let yuanPerDollar = 7.0;
let price480 = 0.30;
let requested = float(param("parameters.duration") ?? -1);
let reservedSeconds = requested > 0 ? requested : 45;
let resolution = upper(string(response("usage.SR") ?? param("parameters.resolution") ?? "1080P"));
let factor = resolution in ["480", "480P"] ? 1 : (resolution in ["1080", "1080P"] ? 4 : 2);
let outputSeconds = response("usage.output_video_duration");
let inputSeconds = response("usage.input_video_duration");
let totalSeconds = response("usage.duration");
let scale = factor * 1000000.0 / yuanPerDollar;
let billedSeconds = totalSeconds ?? (inputSeconds != nil && outputSeconds != nil ? float(inputSeconds) + float(outputSeconds) : nil);
billedSeconds != nil
  ? tier("actual", scale * float(billedSeconds) * price480)
  : tier("estimate", scale * reservedSeconds * price480)`

const withLetSplit = `let yuanPerDollar = 7.0;
let inputPrice480 = 0.27;
let outputPrice480 = 0.45;
let requested = float(param("parameters.duration") ?? -1);
let reservedSeconds = requested > 0 ? requested : 45;
let resolution = upper(string(response("usage.SR") ?? param("parameters.resolution") ?? "1080P"));
let factor = resolution in ["480", "480P"] ? 1 : (resolution in ["1080", "1080P"] ? 4 : 2);
let outputSeconds = response("usage.output_video_duration");
let inputSeconds = response("usage.input_video_duration");
let totalSeconds = response("usage.duration");
let scale = factor * 1000000.0 / yuanPerDollar;
outputSeconds != nil && (inputSeconds != nil || totalSeconds != nil)
  ? tier("actual", scale * (float(inputSeconds ?? max(0, float(totalSeconds ?? 0) - float(outputSeconds))) * inputPrice480 + float(outputSeconds) * outputPrice480))
  : tier("estimate", scale * reservedSeconds * outputPrice480)`

test('recognizes both original formula families with their own unknown-SR fallback', () => {
  const cases = [
    {
      expr: withLetShared,
      samePrice: true,
      fallback: '720P',
      input: 0.3 / 7,
      output: 0.3 / 7,
    },
    {
      expr: withLetSplit,
      samePrice: false,
      fallback: '720P',
      input: 0.27 / 7,
      output: 0.45 / 7,
    },
    {
      expr: productShared,
      samePrice: true,
      fallback: undefined,
      input: 0.04285714285714286,
      output: 0.04285714285714286,
    },
    {
      expr: productSplit,
      samePrice: false,
      fallback: undefined,
      input: 0.06428571428571429 * 0.6,
      output: 0.06428571428571429,
    },
  ]
  for (const item of cases) {
    const parsed = parseVideoUsagePricing(item.expr)
    assert.equal(
      parseVideoUsagePricingRule(item.expr)?.supportsOutputOnly,
      false
    )
    assert.ok(parsed)
    assert.equal(parsed.samePrice, item.samePrice)
    assert.equal(parsed.unknownResolution, item.fallback)
    for (const [index, resolution] of VIDEO_RESOLUTIONS.entries()) {
      assert.equal(parsed.rates[resolution].input, item.input * 2 ** index)
      assert.equal(parsed.rates[resolution].output, item.output * 2 ** index)
    }
    assert.deepEqual(
      parseVideoUsagePricing(buildVideoUsageExpression(parsed)),
      parsed
    )
  }
})

test('uses the legacy exchange and prices from the formula and checks every condition', () => {
  const changed = withLetSplit.replace('7.0;', '8.0;').replace('0.27;', '0;')
  assert.deepEqual(parseVideoUsagePricing(changed)?.rates['1080P'], {
    input: 0,
    output: (0.45 / 8) * 4,
  })
  for (const custom of [
    withLetSplit.replace('7.0;', '0;'),
    withLetShared.replace('let factor', 'letfactor'),
    withLetShared.replace('1000000.0', '10'),
    productSplit.replace('max(0,', 'max(1,'),
    productShared.replace('&&', '||'),
    productShared.replace('"720P"] ? 2', '"1080P"] ? 2'),
  ]) {
    assert.equal(parseVideoUsagePricing(custom), null)
  }
})
